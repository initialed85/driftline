#!/usr/bin/env python3
"""Phase B: fetch link sets for the nodes we intend to keep, then build the graph.

The BFS in build_graph.py needed a link set for every *candidate* in order to
discover more nodes, which is thousands of requests. This only needs link sets
for the ~950 articles we actually keep -- a few dozen requests -- and every
response is banked in data/cache/, so it can be interrupted, rate-limited, and
resumed indefinitely without losing work.

Run it as often as you like; it picks up where it stopped. When it has enough
links it writes data/graph.json.gz and the Go server can be rebuilt.
"""
import gzip
import json
import os
import sys
import time

import fetch
import build_graph as bg

HERE = os.path.dirname(os.path.abspath(__file__))
DATA = os.path.join(HERE, "..", "data")
NODES = os.path.join(DATA, "nodes.json")
LINKS = os.path.join(DATA, "links.json")


def load_banked():
    with open(NODES) as f:
        return json.load(f)


def harvest_cache():
    """Re-read the cache for article intros.

    Only intros are harvested. Link sets are deliberately NOT read from the raw
    cache: a raw response cannot say whether it was a complete paginated fetch or
    one truncated page, and the truncated ones are still sitting in data/cache
    from an earlier bug. Link state lives in data/links.json instead, where every
    entry is known-complete by construction.
    """
    intros = {}
    for fn in sorted(os.listdir(fetch.CACHE)):
        with open(os.path.join(fetch.CACHE, fn)) as f:
            try:
                d = json.load(f)
            except Exception:
                continue
        if not d or "query" not in d:
            continue
        for pg in d["query"].get("pages", {}).values():
            # Key by pg["title"], NOT by the dict key: MediaWiki keys the pages
            # object by page ID, so iterating .items() yields numbers like
            # "100340". Those are not article titles, every subsequent lookup
            # for one comes back "missing", and the node set silently becomes a
            # pile of integers with no edges between them.
            t = pg.get("title")
            if not t or "missing" in pg or "extract" not in pg:
                continue
            txt = " ".join((pg.get("extract") or "").split())
            if len(txt) >= bg.MIN_INTRO:
                intros[t] = txt[:bg.MAX_INTRO]
    return intros


LOCK = os.path.join(DATA, "crawl.lock")


def acquire_lock():
    """Refuse to start if another crawler is already writing the link store.

    Two crawlers writing data/links.json do not interleave, they overwrite: each
    saves the whole file from its own in-memory copy, so whichever finishes last
    discards the other's work. That already cost a crawl whose results were then
    silently replaced by a stale process's page-ID-keyed output. Cancellation of a
    background job does not reliably kill the python process either, so "I
    cancelled it" is not the same as "it stopped".

    A lock left behind by a crashed run is ignored: if the recorded pid is gone,
    the lock is stale and is taken over.
    """
    if os.path.exists(LOCK):
        try:
            with open(LOCK) as f:
                pid = int(f.read().strip() or 0)
        except Exception:
            pid = 0
        if pid and pid != os.getpid():
            try:
                os.kill(pid, 0)
                raise SystemExit(
                    "another crawler holds %s (pid %d); refusing to corrupt its "
                    "output. If it is gone, delete the lock file." % (LOCK, pid))
            except ProcessLookupError:
                pass  # stale lock, take it over
    with open(LOCK, "w") as f:
        f.write(str(os.getpid()))


def release_lock():
    try:
        os.remove(LOCK)
    except OSError:
        pass


def load_links():
    """{title: set(links)} accumulated across runs, each entry known-complete."""
    if not os.path.exists(LINKS):
        return {}
    with open(LINKS) as f:
        raw = json.load(f)
    return {t: set(v) for t, v in raw.items()}


def save_links(links):
    tmp = LINKS + ".tmp"
    with open(tmp, "w") as f:
        json.dump({t: sorted(v) for t, v in links.items()}, f)
    os.replace(tmp, LINKS)


def main():
    t0 = time.time()
    banked = load_banked()
    intros = harvest_cache()
    links = load_links()
    print("cache holds %d intros, %d complete link sets" % (len(intros), len(links)),
          flush=True)

    # Seeds are the backbone: they anchor the domains, so they belong in the graph
    # even though the BFS never fetched their intros.
    need_intros = [s for s in banked["seeds"] if s not in intros]
    if need_intros:
        print("== fetching %d seed intros ==" % len(need_intros), flush=True)
        for c in fetch.titles_chunked(sorted(need_intros), 20):
            for t, txt in fetch.get_intros(c, bg.MIN_INTRO).items():
                intros[t] = txt[:bg.MAX_INTRO]
        print("   now %d intros" % len(intros), flush=True)

    # Drop junk titles that slipped through.
    intros = {t: v for t, v in intros.items() if not bg.junk(t)}
    titles = sorted(intros)
    print("== %d candidate nodes ==" % len(titles), flush=True)

    # Link sets for everything we keep. Cached responses make this resumable.
    # MIN_LINKS lets a run stop early and build from what is already cached:
    # a partial crawl that produces a real graph beats a perfect one that has
    # not finished, and every later run just makes the field bigger.
    min_links = 0
    try:
        min_links = int(os.environ.get("MIN_LINKS", "0") or 0)
    except ValueError:
        print("MIN_LINKS=%r is not a number; ignoring" % os.environ.get("MIN_LINKS"))
    missing = [t for t in titles if t not in links]
    print("== %d link sets still needed ==" % len(missing), flush=True)
    done = 0
    for c in fetch.titles_chunked(missing, 10):
        links.update(fetch.get_links(c))
        done += len(c)
        # Persist every batch: a rate-limited run should keep its work.
        save_links(links)
        have = sum(1 for t in titles if t in links)
        if done % 50 < 10:
            print("   %d/%d linked  (%.0fs)" % (have, len(titles), time.time() - t0),
                  flush=True)
        if min_links and have >= min_links:
            print("== reached MIN_LINKS=%d with %d; building now ==" % (min_links, have),
                  flush=True)
            break

    have_links = [t for t in titles if t in links]
    print("== %d of %d nodes have link sets ==" % (len(have_links), len(titles)), flush=True)
    if len(have_links) < 40:
        sys.exit("not enough links yet (%d); run again later -- cache is preserved"
                 % len(have_links))

    # Nodes with no links at all cannot be part of a walk; drop them honestly
    # rather than leaving unreachable specks in the field.
    keep = set(have_links)
    final = [t for t in titles if t in keep]
    print("== keeping %d nodes ==" % len(final), flush=True)

    in_deg = {t: 0 for t in final}
    edges = []
    for a in final:
        for b in links.get(a, ()):
            if b in keep and b != a:
                edges.append([a, b])
                in_deg[b] += 1

    print("== %d candidate edges; measuring tension ==" % len(edges), flush=True)
    out_edges = []
    for e in edges:
        na, nb = links.get(e[0], set()), links.get(e[1], set())
        union = len(na | nb) or 1
        out_edges.append([e[0], e[1], round(len(na & nb) / union, 4)])

    # Only nodes touched by at least one edge are walkable.
    touched = set()
    for a, b, _ in out_edges:
        touched.add(a)
        touched.add(b)
    final = sorted(t for t in final if t in touched)
    if not final:
        sys.exit("no connected nodes; run again once more links are cached")
    idx = {t: k for k, t in enumerate(final)}
    final_edges = [[idx[a], idx[b], j] for a, b, j in out_edges
                   if a in idx and b in idx]

    # Depth is distance from the seed backbone, measured on the graph we are about
    # to ship. It used to be read back from nodes.json["depth"], but that map is
    # keyed by page ID while every lookup here is by title, so every node silently
    # took the default of 1 -- a field that looks informative and carries none.
    adj = [[] for _ in final]
    for a, b, _ in final_edges:
        adj[a].append(b)
        adj[b].append(a)
    level = {idx[t]: 0 for t in banked.get("seeds", []) if t in idx}
    frontier = list(level)
    while frontier:
        nxt = []
        for u in frontier:
            for v in adj[u]:
                if v not in level:
                    level[v] = level[u] + 1
                    nxt.append(v)
        frontier = nxt

    node_list = [{"t": t, "i": intros[t], "d": level.get(idx[t], -1), "in": in_deg[t]}
                 for t in final]
    out = {
        "generated": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "source": ("en.wikipedia.org -- intro extracts trimmed to %d chars; "
                   "CC BY-SA 3.0" % bg.MAX_INTRO),
        "nodes": node_list,
        "edges": final_edges,
        "seeds": banked.get("seeds", []),
    }
    raw = json.dumps(out, separators=(",", ":")).encode()
    with gzip.open(os.path.join(DATA, "graph.json.gz"), "wb", compresslevel=9) as f:
        f.write(raw)

    tens = sorted(e[2] for e in final_edges)
    print("== %d nodes, %d edges ==" % (len(final), len(final_edges)), flush=True)
    if tens:
        print("   tension min=%.4f p25=%.4f p50=%.4f max=%.4f" % (
            tens[0], tens[len(tens) // 4], tens[len(tens) // 2], tens[-1]), flush=True)
        print("   %.1f%% of edges under 0.05 (frayed)" %
              (100.0 * sum(1 for t in tens if t < 0.05) / len(tens)), flush=True)
    deg = [n["in"] for n in node_list]
    print("   in-degree max=%d, nodes with 0 in-edges=%d" % (max(deg), sum(1 for d in deg if d == 0)),
          flush=True)
    depths = sorted(level.values())
    unreach = sum(1 for t in final if idx[t] not in level)
    print("   depth from seeds: min=%d max=%d, %d node(s) not reachable from a seed"
          % (depths[0], depths[-1], unreach), flush=True)
    print("   %.2f MB raw -> %.2f MB gz" % (len(raw) / 1e6,
          os.path.getsize(os.path.join(DATA, "graph.json.gz")) / 1e6), flush=True)
    print("== done in %.0fs ==" % (time.time() - t0), flush=True)


if __name__ == "__main__":
    acquire_lock()
    try:
        main()
    finally:
        release_lock()