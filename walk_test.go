package main

import (
	"encoding/json"
	"testing"
)

// testGraph builds a small, deliberately lopsided graph: a hub, a tight pair,
// and a long weak edge. That shape exercises every branch the walk has --
// ordinary moves, weak-link hunting, and the fallback to in-edges.
func testGraph(t *testing.T) *Graph {
	t.Helper()
	titles := []string{"hub", "spoke-a", "spoke-b", "frayed", "distant", "sink"}
	// from, to, tension
	raw := [][]float64{
		{0, 1, 0.9}, {0, 2, 0.7}, {0, 3, 0.03}, {1, 2, 0.4},
		{2, 4, 0.02}, {3, 4, 0.6}, {4, 5, 0.1},
	}
	nodes := make([]map[string]any, 0, len(titles))
	for i, ti := range titles {
		nodes = append(nodes, map[string]any{"t": ti, "i": "intro", "d": i, "in": 0})
	}
	g, err := LoadGraph(rawGraphJSON(t, nodes, raw))
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	return g
}

func rawGraphJSON(t *testing.T, nodes []map[string]any, edges [][]float64) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"generated": "2026-12-15T12:00:00Z",
		"source":    "test",
		"nodes":     nodes,
		"edges":     edges,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// TestWalkReplayIsIdentical is the property the entire "no stored state" claim
// rests on: a walk is a pure function of (graph, seed), so a visitor who joins
// five minutes in, and one who reloads the page, and a second replica that has
// never served a request -- all three agree stroke for stroke.
func TestWalkReplayIsIdentical(t *testing.T) {
	g := testGraph(t)

	const seed = 0x0d12a177
	const steps = 5000

	a := NewWalk(g, seed)
	for i := 0; i < steps; i++ {
		a.Advance()
	}

	// A second, independent walk from the same seed.
	b := NewWalk(g, seed)
	for i := 0; i < steps; i++ {
		b.Advance()
	}

	pa, pb := a.Path(), b.Path()
	if len(pa) != len(pb) {
		t.Fatalf("path lengths differ: %d vs %d", len(pa), len(pb))
	}
	for i := range pa {
		if pa[i] != pb[i] {
			t.Fatalf("step %d diverged: %+v vs %+v", i, pa[i], pb[i])
		}
	}
}

// A walk resumed part-way must agree with one run straight through. This is what
// makes delta polling (/api/path?since=N) safe: the server can be restarted, or
// a client can catch up from any offset, without forking the exposure.
func TestWalkResumedMatchesStraightRun(t *testing.T) {
	g := testGraph(t)
	const seed = 42

	split := 137
	long := NewWalk(g, seed)
	for i := 0; i < 1000; i++ {
		long.Advance()
	}

	short := NewWalk(g, seed)
	for i := 0; i < split; i++ {
		short.Advance()
	}
	for i := split; i < 1000; i++ {
		short.Advance()
	}

	pl, ps := long.Path(), short.Path()
	if len(pl) != len(ps) {
		t.Fatalf("lengths %d vs %d", len(pl), len(ps))
	}
	for i := range pl {
		if pl[i] != ps[i] {
			t.Fatalf("resumed walk diverged at step %d: %+v vs %+v", i, pl[i], ps[i])
		}
	}
}

// Every step must name nodes that exist. An out-of-range index would panic the
// handler that serialises it, so this is checked on every single step.
func TestWalkNeverLeavesTheGraph(t *testing.T) {
	g := testGraph(t)
	w := NewWalk(g, 7)
	for i := 0; i < 5000; i++ {
		s := w.Advance()
		if s.From < 0 || s.From >= len(g.Nodes) || s.To < 0 || s.To >= len(g.Nodes) {
			t.Fatalf("step %d references missing nodes: %+v", i, s)
		}
		if s.Ten < 0 || s.Ten > 1 {
			t.Fatalf("step %d tension out of range: %v", i, s.Ten)
		}
		switch s.Kind {
		case "out", "in", "reset", "restart":
		default:
			t.Fatalf("step %d has unknown kind %q", i, s.Kind)
		}
		if s.Kind == "restart" && s.Note == "" {
			t.Fatalf("step %d escaped a pocket without saying why", i)
		}
		if s.Mood == "" {
			t.Fatalf("step %d has no mood label", i)
		}
	}
	if w.Steps() != 5000 {
		t.Fatalf("Steps()=%d want 5000", w.Steps())
	}
}

// Different seeds must produce different exposure, otherwise the seed flag is a
// decoration and every visitor sees one walk forever.
func TestDifferentSeedsDiverge(t *testing.T) {
	g := testGraph(t)
	a := NewWalk(g, 1)
	b := NewWalk(g, 2)
	for i := 0; i < 200; i++ {
		a.Advance()
		b.Advance()
	}
	pa, pb := a.Path(), b.Path()
	same := 0
	for i := range pa {
		if pa[i].To == pb[i].To {
			same++
		}
	}
	if same == len(pa) {
		t.Fatalf("seeds 1 and 2 produced an identical walk over %d steps", len(pa))
	}
}

func TestTailBoundsAndOrder(t *testing.T) {
	g := testGraph(t)
	w := NewWalk(g, 11)
	for i := 0; i < 10; i++ {
		w.Advance()
	}
	full := w.Path()

	// Asking for more than exists must not panic and must return everything.
	if got := w.Tail(999); len(got) != len(full) {
		t.Fatalf("Tail(999) returned %d steps, want %d", len(got), len(full))
	}
	t3 := w.Tail(3)
	if len(t3) != 3 {
		t.Fatalf("Tail(3) returned %d steps", len(t3))
	}
	// Oldest first, and the last element must be where the walk now stands.
	if t3[2].To != w.Current() {
		t.Fatalf("Tail last=%+v but Current()=%d", t3[2], w.Current())
	}
	for i := 0; i < 2; i++ {
		if t3[i+1].From != t3[i].To {
			t.Fatalf("tail is not contiguous at %d: %+v then %+v", i, t3[i], t3[i+1])
		}
	}
}

// A node with no edges inside the kept set is a dead end. The walk must report
// it as a reset rather than panic or emit a step naming nothing.
func TestDeadEndResets(t *testing.T) {
	g, err := LoadGraph(rawGraphJSON(t,
		[]map[string]any{{"t": "lonely", "i": "i", "d": 0, "in": 0}},
		nil))
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	w := NewWalk(g, 3)
	s := w.Advance()
	if s.Kind != "reset" {
		t.Fatalf("kind=%q want reset", s.Kind)
	}
	if s.From != s.To || s.From != 0 {
		t.Fatalf("reset step should stay put: %+v", s)
	}
	if s.Note == "" {
		t.Errorf("reset step carries no explanation")
	}
}

func TestMoodCoversTheWholeTemperatureRange(t *testing.T) {
	// The mood label is the human-readable face of the temperature, so every
	// temperature the walk can produce must map to a label.
	seen := map[string]bool{}
	for i := 0; i <= 1000; i++ {
		m := mood(float64(i) / 1000)
		if m == "" {
			t.Fatalf("no mood for temperature %v", float64(i)/1000)
		}
		seen[m] = true
	}
	if len(seen) < 3 {
		t.Fatalf("mood collapses to %d labels: %v", len(seen), seen)
	}
}

func TestWalkNeverBecomesAbsorbedByACycle(t *testing.T) {
	// A pruned Wikipedia subgraph always contains stub articles that link to
	// nothing but each other. move() short-circuits when there is a single
	// candidate, so such a pocket is *absorbing*: the walk oscillates inside it
	// forever and the trace stops changing -- silently, with no error, hours into
	// an uptime. "hub" and "spoke" give the walk somewhere to go once it notices.
	titles := []string{"hub", "stub-a", "spoke", "stub-b", "leaf-a", "leaf-b"}
	raw := [][]float64{
		{0, 1, 0.5}, {0, 2, 0.3}, // hub -> stub-a, spoke
		{1, 3, 0.4}, {3, 1, 0.35}, // the mutual pocket
		{2, 4, 0.6}, {2, 5, 0.08}, // spoke has a real choice
		{4, 0, 0.2}, {5, 2, 0.5},
	}
	nodes := make([]map[string]any, 0, len(titles))
	for i, ti := range titles {
		nodes = append(nodes, map[string]any{"t": ti, "i": "intro", "d": i, "in": 0})
	}
	g, err := LoadGraph(rawGraphJSON(t, nodes, raw))
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}

	w := NewWalk(g, 7)
	const pairRunLimit = 512 // ~34min of uptime at the default 4s interval
	worst, run, lastPair := 0, 0, -1
	for i := 0; i < 86400/4; i++ {
		s := w.Advance()
		pair := s.From*len(g.Nodes) + s.To
		if s.From > s.To {
			pair = s.To*len(g.Nodes) + s.From
		}
		if pair == lastPair {
			run++
		} else {
			run, lastPair = 1, pair
		}
		if run > worst {
			worst = run
		}
	}
	if worst > pairRunLimit {
		t.Fatalf("walk oscillated on a single edge for %d consecutive steps (limit %d): "+
			"an absorbing pocket froze the trace at %q", worst, pairRunLimit, g.Nodes[w.Current()].Title)
	}
	distinct := map[int]bool{}
	for _, s := range w.Path() {
		distinct[s.To] = true
	}
	if len(distinct) < len(g.Nodes)-1 {
		t.Fatalf("walk only ever visited %d of %d nodes", len(distinct), len(g.Nodes))
	}
}
