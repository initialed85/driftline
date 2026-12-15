#!/usr/bin/env python3
"""Build the offline knowledge graph that driftline walks.

Writes data/graph.json.gz: nodes (title + short public-domain intro) and edges
whose tension is measured rather than asserted. An edge's strength is how much
its two endpoints already share neighbours in the real link graph -- Jaccard
overlap of their out-link sets. A link between things that live in different
parts of the graph scores near zero, and the app draws it as a long frayed
filament instead of smoothing it into something that looks intentional.

Everything goes through hack/fetch.py, which caches every response to disk, so
this script is safe to interrupt and restart: a 429 storm costs a pause, not a
rebuild. Work is capped per depth so the whole thing finishes in bounded time
rather than exploring forever.
"""
import json
import os
import sys
import time

import fetch

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "..", "data")
MAX_NODES = 1000
PER_DEPTH_CANDIDATES = 420   # intros examined per depth, in hash order
MAX_FRONTIER = 260
MIN_INTRO = 200
MAX_INTRO = 420

# Seeds are deliberately scattered: the walk should be able to cross from
# metallurgy to music theory to institutional policing without a runway.
SEEDS = [
    "Natural rubber", "Vulcanization", "Charles Goodyear", "Ipomoea alba", "Sulfur",
    "Cross-link", "Polymer", "Golf ball", "Volleyball (ball)", "Mesoamerican ballgame",
    "Rhythm", "Musical analysis", "Sight-reading", "Syncopation", "Jazz",
    "Consciousness", "Qualia", "Introspection", "Free will", "Attention",
    "Working memory", "Synesthesia", "Hyperfocus", "Flow (psychology)", "Motivation",
    "Photographic plate", "Long-exposure photography", "Ansel Adams", "Zone System",
    "Silver halide", "Reciprocity failure",
    "Broadcast signal intrusion", "Max Headroom", "Microwave", "Amateur radio",
    "Doctor Who", "Police box", "Teleprinter", "Baudot code",
    "Derby, Connecticut", "Naugatuck Valley", "Naumkeag",
    "Whitney Museum of American Art", "Abstract expressionism", "Mark Rothko",
    "Color field painting", "Perception",
    "Cell (biology)", "Mitochondrion", "Photosynthesis",
    "Thermodynamics", "Entropy", "Information theory", "Claude Shannon",
    "Signal-to-noise ratio", "Data compression", "Fractal",
    "Chaos theory", "Strange attractor", "Emergence", "Complex system",
    "Self-organization", "Feedback", "Homeostasis",
    "Language", "Semantics", "Metaphor", "Conceptual blending",
    "Idiom", "Polysemy", "Etymology", "Loanword",
    "Cartography", "Map projection", "Longitude", "Chronometer",
    "Celestial navigation", "Sextant",
    "Bicycle", "Motorcycle", "Chain drive", "Gear", "Freewheel",
    "Carpentry", "Timber framing", "Joinery", "Wood grain",
    "Shade cloth", "Companion planting", "Soil",
    "Money", "Barter", "Ledger", "Double-entry bookkeeping",
    "Bank run", "Fractional-reserve banking", "Credit",
    "Coral reef", "Symbiosis", "Mycelium", "Fungal network",
    "Composting", "Decomposition", "Nitrogen cycle",
    "Iceland", "Volcano", "Plate tectonics",
    "Earthquake", "Seismology", "Richter magnitude scale",
    "Lighthouse", "Fog signal", "Fresnel lens",
    "Shipwreck", "Marine archaeology", "Antikythera mechanism",
    "Astrolabe", "History of astronomy",
    "Typography", "Gutenberg Bible", "Movable type", "Letterpress",
    "Bookbinding", "Codex", "Palimpsest", "Illuminated manuscript",
    "Bungendore", "Canberra",
    "Chess", "Chess problem", "Endgame tablebase", "Deep Blue",
    "Game theory", "Nash equilibrium", "Zero-sum game",
    "Bird migration", "Homing pigeon",
    "Magnetoreception", "Geomagnetism", "Aurora",
    "Sleep", "Dream", "Rapid eye movement sleep",
    "Lucid dreaming", "Memory consolidation", "Amnesia",
    "Cognitive load", "Attention economy", "Curiosity",
    "Boredom", "Aesthetic experience", "Sublime (aesthetics)",
]


def fnv(t):
    v = 0xcbf29ce484222325
    for ch in t.encode():
        v ^= ch
        v = (v * 0x100000001b3) & 0xFFFFFFFFFFFFFFFF
    return v


def junk(title):
    low = title.lower()
    return (low.startswith("list of") or low.endswith("(disambiguation)")
            or low.endswith("(song)") or title.endswith(":")
            or low.startswith("template:") or low.startswith("category:"))


def order(titles):
    """Deterministic but not alphabetical: a sorted pass would fill the field
    with whatever the alphabet reaches first."""
    return sorted(titles, key=fnv)


def bfs():
    nodes, depth_of = {}, {s: 0 for s in SEEDS}
    seen = set(SEEDS)
    frontier = [s for s in SEEDS]

    for depth in range(1, 8):
        if len(nodes) >= MAX_NODES or not frontier:
            break
        print("== depth %d: %d frontier, %d kept ==" % (depth, len(frontier), len(nodes)),
              flush=True)

        cand = set()
        for c in fetch.titles_chunked(frontier, 25):
            for t, links in fetch.get_links(c).items():
                for l in links:
                    if l not in seen and not junk(l):
                        seen.add(l)
                        cand.add(l)
        print("   %d candidates" % len(cand), flush=True)
        if not cand:
            break

        room = MAX_NODES - len(nodes)
        keep = []
        for c in fetch.titles_chunked(order(cand)[:PER_DEPTH_CANDIDATES], 20):
            if len(keep) >= room:
                break
            for t, txt in fetch.get_intros(c, MIN_INTRO).items():
                if t in nodes:
                    continue
                keep.append((t, txt[:MAX_INTRO]))
                if len(keep) >= room:
                    break
        print("   %d with usable intros" % len(keep), flush=True)

        for t, txt in keep:
            nodes[t] = txt
            depth_of[t] = depth
        frontier = order([t for t, _ in keep])[:MAX_FRONTIER]
        if not frontier:
            break

    return nodes, depth_of


def main():
    t0 = time.time()
    nodes, depth_of = bfs()
    if len(nodes) < 50:
        sys.exit("only %d nodes collected; aborting before writing" % len(nodes))
    print("== %d nodes ==" % len(nodes), flush=True)

    print("== measuring tension ==", flush=True)
    titles = sorted(nodes)
    linksets = {}
    for i, c in enumerate(fetch.titles_chunked(titles, 25)):
        linksets.update(fetch.get_links(c))
        if i % 8 == 0:
            print("   %d/%d  %.0fs" % (len(linksets), len(titles), time.time() - t0),
                  flush=True)

    in_deg = {t: 0 for t in nodes}
    edges = []
    for a, links in linksets.items():
        if a not in nodes:
            continue
        for b in links:
            if b in nodes and b != a:
                edges.append([a, b])
                in_deg[b] += 1

    for e in edges:
        na = linksets.get(e[0], set())
        nb = linksets.get(e[1], set())
        union = len(na | nb) or 1
        e.append(round(len(na & nb) / union, 4))

    node_list = [{"t": t, "i": nodes[t], "d": depth_of.get(t, 0), "in": in_deg[t]}
                 for t in titles]
    idx = {n["t"]: k for k, n in enumerate(node_list)}
    out_edges = [[idx[a], idx[b], j] for a, b, j in edges]

    out = {
        "generated": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "source": ("en.wikipedia.org -- intro extracts trimmed to %d chars; "
                   "CC BY-SA 3.0" % MAX_INTRO),
        "nodes": node_list,
        "edges": out_edges,
        "seeds": sorted(SEEDS),
    }
    os.makedirs(OUT, exist_ok=True)
    path = os.path.join(OUT, "graph.json.gz")
    raw = json.dumps(out, separators=(",", ":")).encode()
    import gzip
    with gzip.open(path, "wb", compresslevel=9) as f:
        f.write(raw)

    tens = sorted(e[2] for e in out_edges)
    print("== %d nodes, %d edges ==" % (len(node_list), len(out_edges)), flush=True)
    if tens:
        print("   tension min=%.4f p10=%.4f p50=%.4f max=%.4f" % (
            tens[0], tens[len(tens) // 10], tens[len(tens) // 2], tens[-1]), flush=True)
        weak = sum(1 for t in tens if t < 0.05)
        print("   %.1f%% of edges score under 0.05 (the frayed ones)" %
              (100.0 * weak / len(tens)), flush=True)
    print("   %.1f MB raw -> %.2f MB gz" % (len(raw) / 1e6,
          os.path.getsize(path) / 1e6), flush=True)
    print("== done in %.0fs ==" % (time.time() - t0), flush=True)


if __name__ == "__main__":
    main()