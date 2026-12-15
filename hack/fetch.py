"""Polite, resumable Wikipedia API client with an on-disk cache.

Every successful response is cached to data/cache/<hash>.json, so a run that
gets rate-limited partway through can be restarted and picks up where it left
off instead of burning the whole budget again. Concurrency is deliberately 1:
this pod shares its egress IP with everything else here, and the proxy in front
of Wikipedia answers bursts with 429 + Retry-After regardless of how clever the
backoff is.
"""
import hashlib
import json
import os
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

UA = {"User-Agent": "driftline/1.0 (offline snapshot builder; personal project)",
      "Accept": "application/json"}
API = "https://en.wikipedia.org/w/api.php"
HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, "..", "data", "cache")
MIN_INTERVAL = float(os.environ.get("DL_INTERVAL", "1.6"))
TRIES = int(os.environ.get("DL_TRIES", "14"))


def _key(params):
    blob = urllib.parse.urlencode(sorted(params.items()))
    return hashlib.sha1(blob.encode()).hexdigest()[:24]


def _path(key):
    return os.path.join(CACHE, key + ".json")


def cached(params, tries=TRIES):
    """Fetch api.php?params, from cache if present. Returns dict or None."""
    os.makedirs(CACHE, exist_ok=True)
    p = dict(params)
    p["format"] = "json"
    key = _key(p)
    f = _path(key)
    if os.path.exists(f):
        try:
            with open(f) as fh:
                return json.load(fh)
        except Exception:
            os.remove(f)

    url = API + "?" + urllib.parse.urlencode(p)
    last = None
    for i in range(tries):
        time.sleep(MIN_INTERVAL)
        try:
            req = urllib.request.Request(url, headers=UA)
            with urllib.request.urlopen(req, timeout=60) as fh:
                body = fh.read()
            if not body.strip():
                raise ValueError("empty body")
            d = json.loads(body)
            with open(f, "w") as fh:
                json.dump(d, fh)
            return d
        except urllib.error.HTTPError as e:
            last = "HTTP %s" % e.code
            if e.code in (429, 503, 502, 504):
                try:
                    wait = float(e.headers.get("Retry-After") or 0)
                except (TypeError, ValueError):
                    wait = 0
                # Respect the server, then add jitter so we are not in lockstep.
                time.sleep(max(wait, 3.0) + i * 1.5 + (hash(key) % 7) * 0.1)
                continue
            if e.code >= 500:
                time.sleep(3.0 + i)
                continue
            sys.stderr.write("  non-retryable HTTP %s for %s\n" % (e.code, key))
            return None
        except Exception as e:
            last = "%s: %s" % (type(e).__name__, str(e)[:60])
            time.sleep(2.0 + i)
    sys.stderr.write("  exhausted %d tries: %s\n" % (tries, last))
    return None


def pages_of(d):
    if not d or "query" not in d:
        return {}
    return {pg["title"]: pg for pg in d["query"]["pages"].values()}


def chunks(seq, n):
    for i in range(0, len(seq), n):
        yield seq[i:i + n]


def titles_chunked(titles, size=20):
    """Yield [titles...] in batches of size."""
    return list(chunks(list(titles), size))


# Link sets are fetched in pages of 500 and the continuation cursor is followed
# until exhausted. Getting this wrong is silent and expensive: pllimit is a cap
# on the TOTAL links a response may carry, shared across every title in the
# batch, so a single unpaginated request for 25 articles hands all 500 links to
# the first few titles and returns empty link lists for the rest. The graph then
# looks well-formed but is nearly edgeless, and every truncated pair scores a
# tension of 0 because two empty sets intersect in nothing.
#
# DLV bumps the cache key. Responses cached before continuation was followed are
# truncated garbage under identical parameters, so they must not be served back
# as complete; intros are unaffected and stay cached.
DLV = "2"

# Ceiling on pages per batch. Most articles are complete well inside it; the cap
# exists so a handful of enormous hub articles cannot dominate the crawl.
MAX_LINK_PAGES = 12


def get_links(titles):
    """{title: set(out-links)} using the links prop, paginated to exhaustion.

    Each title gets up to MAX_LINK_PAGES * 500 links, which is complete for all
    but the largest hubs.
    """
    out = {}
    for c in titles_chunked(titles, 10):
        per_title = {t: set() for t in c}
        got_any = set()
        cont = None
        for _ in range(MAX_LINK_PAGES):
            p = {"action": "query", "prop": "links", "titles": "|".join(c),
                 "pllimit": "500", "plnamespace": "0", "redirects": "1",
                 "dlv": DLV}
            if cont:
                p["plcontinue"] = cont
            d = cached(p)
            if not d or "query" not in d:
                break
            for t, pg in pages_of(d).items():
                if t not in per_title:
                    per_title[t] = set()
                for l in pg.get("links", []):
                    per_title[t].add(l["title"])
                got_any.add(t)
            cont = (d.get("continue") or {}).get("plcontinue")
            if not cont:
                break
        for t, s in per_title.items():
            if t in got_any:
                out[t] = s
    return out


def get_intros(titles, min_chars=180):
    """{title: intro text} for titles whose intro is substantive."""
    out = {}
    for c in titles_chunked(titles):
        d = cached({"action": "query", "prop": "extracts", "exintro": "1",
                    "explaintext": "1", "titles": "|".join(c), "redirects": "1"})
        for t, pg in pages_of(d).items():
            txt = " ".join((pg.get("extract") or "").split())
            if len(txt) >= min_chars:
                out[t] = txt
    return out
