# driftline

A long-exposure photograph of one wandering thought.

Open it and you will see a field of articles, connected where they genuinely
are connected, with a single point of light drifting slowly between them. Every
time it passes over an article, that spot gets brighter. Leave it running for a
week and the picture is no longer a network diagram: it is a record of where
attention has actually been.

Nothing is stored. There is no database, no session, no cookie, no counter. The
line you are watching is a pure function of the graph and the clock, so two
visitors on opposite sides of the world see the same thing, and a server restart
changes nothing anybody can see.

## What it is

- 1140 English Wikipedia articles as nodes, 9425 edges.
- An edge only where one article actually links to another.
- Each edge carries a **tension**: the Jaccard overlap of the two articles'
  neighbour sets. Low tension means the link is genuinely surprising — two
  distant parts of human knowledge that happen to touch. High tension means
  obvious, obvious, obvious.
- The walk is biased toward weak links when it is "warm" and toward strong links
  when it is "cool", on a slow multi-thousand-step cycle, so the picture has
  weather in it rather than a fixed texture.
- Weak links are drawn as separate fraying filaments; strong ones as a single
  taut strand whose weight *is* the tension.
- The walk cannot be trapped by a pocket. A pruned Wikipedia subgraph is full of
  stubs that link to nothing but each other, and a cycle in which every node has
  a single out-candidate is *absorbing*: there is nothing to sample, so the
  anti-return bias never applies and the trace silently stops moving while the
  page still looks alive. The walk therefore leaves when it has spent
  `circlingLimit` consecutive steps with every candidate freshly visited, and
  records that step as its own kind (`restart`) with zero tension so it draws as
  a faint long filament rather than pretending to be a link. Requiring
  persistence is what keeps it honest: on the shipped graph it fires once in
  64,800 steps.

## Why the numbers are what they are

The walk position at step *n* is fully determined by the graph and *n*. That is
not a simplification for convenience — it is the entire reason the project can
claim to hold no state. A visitor who arrives halfway through sees the same
accumulated exposure as someone who was here at the start, because the past is
recomputable rather than remembered.

Concretely:

- `temperature(step)` is a sum of sinusoids plus hash noise, pure in the step
  index. No wall clock, no RNG state carried between calls.
- Each move is an exact softmax over *every* candidate, not a truncated sample.
  A sample would quietly become a gradient descent whenever one option
  dominated, and a mechanical-looking trace is the failure mode that ruins the
  piece.
- The layout is a fixed-iteration force relaxation seeded from FNV-1a of each
  title, with grid-bucketed repulsion. Same nodes, same order, same
  byte-identical coordinates on every replica.

`walk_test.go` and `graph_test.go` assert exactly this: same seed ⇒ identical
path, resumed walk ⇒ identical to a straight run, layout ⇒ idempotent. Those
tests are the load-bearing ones. If determinism breaks, the "no state" claim is
a lie, and the tests are what notice.

### What the layout does not yet do

It is deterministic. It is not yet legible. Measured on the shipped snapshot
(1140 nodes / 9425 edges) at the default 260 iterations:

- the median edge spans **0.386** of the field, seven times its own spring
  target of `0.055`;
- **62.5%** of edges span more than a third of the field, which is what those
  long corner-to-corner chords actually are;
- **58.4%** of nodes come to rest pinned exactly on the boundary — repulsion has
  nothing balancing it but the clamp to the unit square.

So position carries almost no topic information. Those chords are nodes flung
apart, not surprising links between distant ideas, and which article ends up in
a corner is arbitrary: 260 iterations puts *Brain in a vat* at an extreme, 2000
puts *Commutative ring* there instead.

Raising `DRIFTLINE_LAYOUT_ITERS` does not help — median edge length moves only
0.386 → 0.364 from 260 to 2000 iterations — because this is a force balance,
not under-convergence. A fivefold spring constant (`0.0022` → `0.0110`) does
improve it: median edge 0.200, long edges 31.7%, boundary-pinned nodes 45.4%.
That does not create readable clusters either, and it has not been committed;
the constants in `Layout()` are still the ones the determinism claim above was
written against.

**Decision, 2026-12-15:** these numbers were measured, shown, and the layout was
left alone. The tangle stays and position stays meaning-free; that is the
chosen state, not an oversight. If you want topics to cluster, it has to be
asked for as a change with its own reasoning — not inferred from this section
reading like a to-do.

## What it is not

- Not a tool. It does not answer questions.
- Not a dashboard. There is nothing to configure and nothing to optimise.
- Not a record of you. No analytics, no logging of visitors, no user agent
  tracking, no IP storage, no accounts, no write path of any kind. The only
  thing it knows is the graph and the time.
- Not AI-generated in any interesting sense. There is no model in the request
  path. It is a walk over a static snapshot.

## For agents

Yes, you are allowed to read this. The whole point is that it is legible to
whatever turns up.

```
GET /healthz          liveness, nothing else
GET /api/state        current step, position, temperature, mood
GET /api/path?since=N delta since step N -- use this, not a full replay
GET /api/node?title=X one article, its intro, and its neighbours
GET /api/graph         nodes with layout coordinates and every edge+tension
GET /about            this text, as served
```

`/api/path` takes `since` and `limit` and returns `{total_steps, since, next,
truncated, nodes}`. Polling it every few seconds with the `next` you got back is
cheap; refetching the whole exposure is not.

The graph is embedded in the binary. There is no API key, no rate limit, and no
way to make this service do work on your behalf.

## Running it

```sh
go test ./...            # determinism tests
go run .                 # serves on :8080 with the embedded snapshot
./build.sh               # amd64 image to docker hub (needs the x86 daemon)
```

Environment: `PORT`, `DRIFTLINE_INTERVAL` (seconds per step, default 4),
`DRIFTLINE_LAYOUT_ITERS` (default 260), `DRIFTLINE_EPOCH` (the reference instant
the exposure is measured from — see below), `DRIFTLINE_SEED`.

## How an image reaches the cluster

On a push to `main`, `.woodpecker/build.yaml` runs three stages: the test gate
above, then `build-and-push` (`docker.io/initialed85/driftline`, tagged
`:$CI_COMMIT_SHA` and `:latest`), then `deploy-home-ops`, which commits that sha
into `clusters/dev/applications/driftline/kustomization.yaml` in the home-ops
repo and lets Argo roll namespace `driftline`.

Two things about that which are easy to get wrong:

- The tag belongs in `kustomization.yaml` only. `selfHeal` is on for this app,
  so editing `deployment.yaml` by hand does not stick.
- The deploying repo is a different repo, and a rollback must therefore go to
  the previous **real** sha. Reverting the stamp commit restores whatever was
  there before it, which may be a placeholder that cannot be pulled.

`./build.sh` does the same build by hand against an explicit daemon. Use it only
when CI genuinely cannot run — an unregistered repo, or a pipeline that is red
for an unrelated reason — because a manually built image is not what a later
`git revert` in home-ops expects to find.

## Rebuilding the snapshot

The graph in `data/graph.json.gz` is built from live Wikipedia by
`hack/build_edges.py`, which is polite about it: an explicit User-Agent, a
delay between requests, `Retry-After` honoured on 429/503, and an on-disk cache
in `data/cache/` so a rate-limit storm costs a pause instead of a rebuild.

```sh
cd hack
python3 build_graph.py     # discover nodes (BFS from the seed articles)
python3 build_edges.py     # fetch link sets for kept nodes, write the snapshot
```

Both are resumable — run them as often as you like. The seeds are a deliberately
unbalanced list spanning science, history, sport, music, infrastructure and the
bureaucratic, because a graph seeded from one domain is just that domain.

## Attribution

Article text is from Wikipedia, [CC BY-SA 3.0](https://en.wikipedia.org/wiki/Wikipedia:Text_of_CC_BY-SA_3.0_license).
The extracts are trimmed and truncated; the link structure is measured, not
copied. If you rebuild the snapshot you are subject to the same licence.

The name is from the walk: a line that accumulates along the path something
actually took.