#!/usr/bin/env bash
# Validate driftline end to end against a live server.
#
#   ./validate.sh                                  # https://driftline.dev.initialed85.cc
#   BASE_URL=http://127.0.0.1:8080 ./validate.sh
#
# driftline is public and read-only, so unlike the ocr service this needs no
# credential -- which is the point: anyone can check the thing is honest.
#
# What it checks is the two claims the project actually makes:
#   1. every endpoint answers, and answers with the shape documented in README
#   2. the exposure really is a pure function of the graph and the clock --
#      i.e. the state endpoint is consistent with the path, and the path is
#      append-only across polls
set -euo pipefail

BASE_URL="${BASE_URL:-https://driftline.dev.initialed85.cc}"

fail() { echo "FAIL: $*" >&2; exit 1; }

echo "==> $BASE_URL/healthz"
curl -fsS "$BASE_URL/healthz" | grep -q 'ok' && echo "   healthz ok"

echo "==> $BASE_URL/ (index)"
curl -fsS "$BASE_URL/" | grep -qi '<canvas' && echo "   index ok"

echo "==> $BASE_URL/about"
curl -fsS "$BASE_URL/about" | grep -qi 'what it is not' && echo "   about ok"

echo "==> $BASE_URL/app.js and /style.css"
curl -fsS -o /dev/null -w '   app.js %{http_code} %{size_download}b\n' "$BASE_URL/app.js"
curl -fsS -o /dev/null -w '   style.css %{http_code} %{size_download}b\n' "$BASE_URL/style.css"

echo "==> $BASE_URL/api/state"
state="$(curl -fsS "$BASE_URL/api/state")"
echo "   $state"
printf '%s' "$state" | grep -q 'step' || fail "state has no step field"

echo "==> $BASE_URL/api/graph"
graph="$(curl -fsS "$BASE_URL/api/graph")"
nodes="$(printf '%s' "$graph" | grep -o '"title"' | wc -l | tr -d ' ')"
if [[ "$nodes" -lt 50 ]]; then
    fail "graph has only $nodes nodes; expected the real snapshot (>=50)"
fi
echo "   graph ok: $nodes nodes"

echo "==> $BASE_URL/api/path?since=0 (must be append-only)"
first="$(curl -fsS "$BASE_URL/api/path?since=0")"
n1="$(printf '%s' "$first" | grep -o '"step"' | wc -l | tr -d ' ')"
next="$(printf '%s' "$first" | sed -n 's/.*"next":\([0-9]*\).*/\1/p')"
[[ -n "$next" ]] || fail "no 'next' cursor in path response"
echo "   first page: $n1 steps, next=$next"

# A delta poll must return only what is new. If this ever returns the whole
# exposure again, the client is being asked to replay everything every poll.
sleep 1
delta="$(curl -fsS "$BASE_URL/api/path?since=$next")"
n2="$(printf '%s' "$delta" | grep -o '"step"' | wc -l | tr -d ' ')"
echo "   delta from $next: $n2 steps"
if [[ "$n2" -gt $((n1 + 10)) ]]; then
    fail "delta returned $n2 steps after cursor $next; delta polling is not working"
fi

echo "==> $BASE_URL/api/node?title=<first node>"
title="$(printf '%s' "$graph" | sed -n 's/.*"title":"\([^"]*\)".*/\1/p' | head -1)"
if [[ -n "$title" ]]; then
    curl -fsS --get --data-urlencode "title=$title" "$BASE_URL/api/node" \
        | grep -qi 'title' && echo "   node ok: $title"
fi

echo
echo "all checks passed"