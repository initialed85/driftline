package main

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// rawWith builds a snapshot JSON blob. Deliberately hand-written rather than
// round-tripped through Graph: these tests are about what the decoder tolerates,
// not about what the encoder emits.
func rawWith(t *testing.T, nodes []string, edges [][]float64) []byte {
	t.Helper()
	ns := make([]map[string]any, 0, len(nodes))
	for i, n := range nodes {
		ns = append(ns, map[string]any{"t": n, "i": "intro " + n, "d": i, "in": 0})
	}
	b, err := json.Marshal(map[string]any{
		"generated": "2026-12-15T12:00:00Z",
		"source":    "test",
		"nodes":     ns,
		"edges":     edges,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func TestLoadGraphIndexesAdjacency(t *testing.T) {
	g, err := LoadGraph(rawWith(t, []string{"a", "b", "c"},
		[][]float64{{0, 1, 0.5}, {1, 2, 0.1}}))
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	if len(g.Nodes) != 3 || len(g.Edges) != 2 {
		t.Fatalf("got %d nodes %d edges, want 3/2", len(g.Nodes), len(g.Edges))
	}
	// Out- and in-edges must both be indexed, or the walk can only follow one
	// direction and half the graph becomes unreachable.
	if len(g.Out[0]) != 1 || g.Out[0][0].To != 1 {
		t.Errorf("out-edge 0->1 missing")
	}
	if len(g.In[1]) != 1 || g.In[1][0].From != 0 {
		t.Errorf("in-edge 0->1 missing")
	}
	if g.Tension(0, 1) != 0.5 {
		t.Errorf("Tension(0,1)=%v want 0.5", g.Tension(0, 1))
	}
	if g.Tension(2, 0) != -1 {
		t.Errorf("Tension on unlinked pair=%v want -1", g.Tension(2, 0))
	}
}

// A snapshot is machine-written. Malformed rows must be skipped rather than
// crash the process or, worse, be silently indexed as valid.
func TestLoadGraphSkipsMalformedEdges(t *testing.T) {
	g, err := LoadGraph(rawWith(t, []string{"a", "b"},
		[][]float64{
			{0, 0, 1.0},  // self-loop
			{99, 1, 0.5}, // from out of range
			{0, -1, 0.5}, // to out of range
			{0, 1, 0.5},  // valid
			{2},          // truncated
		}))
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	if len(g.Edges) != 1 {
		t.Fatalf("got %d edges, want 1: %v", len(g.Edges), g.Edges)
	}
	if g.Edges[0].From != 0 || g.Edges[0].To != 1 {
		t.Errorf("kept the wrong edge: %+v", g.Edges[0])
	}
}

func TestLoadGraphEmptyIsNotAnError(t *testing.T) {
	// Zero nodes is a build mistake, not a decode error: main.go reports it.
	// What must hold here is that decoding does not fail or panic.
	g, err := LoadGraph(rawWith(t, nil, nil))
	if err != nil {
		t.Fatalf("LoadGraph on empty: %v", err)
	}
	if len(g.Nodes) != 0 {
		t.Errorf("want 0 nodes, got %d", len(g.Nodes))
	}
	Layout(g.Nodes, g.Edges, 260) // must not panic
}

// TestLayoutIsDeterministic is the load-bearing test for the whole design. The
// server keeps no state and every replica computes its own layout, so two
// visitors must see the same picture. Any dependence on map order, goroutine
// scheduling or wall-clock time breaks that.
func TestLayoutIsDeterministic(t *testing.T) {
	nodes := []Node{
		{Title: "alpha", Intro: "x"}, {Title: "bravo", Intro: "y"},
		{Title: "charlie", Intro: "z"}, {Title: "delta", Intro: "w"},
		{Title: "echo", Intro: "v"}, {Title: "foxtrot", Intro: "u"},
	}
	edges := []Edge{
		{From: 0, To: 1, Ten: 0.9}, {From: 1, To: 2, Ten: 0.02},
		{From: 2, To: 3, Ten: 0.5}, {From: 3, To: 0, Ten: 0.7},
		{From: 4, To: 5, Ten: 0.01}, {From: 5, To: 2, Ten: 0.3},
	}

	var first []Node
	first = append(first, nodes...)
	Layout(first, edges, 260)

	for run := 0; run < 8; run++ {
		again := make([]Node, len(nodes))
		copy(again, nodes)
		Layout(again, edges, 260)
		for i := range again {
			if math.Float64bits(again[i].X) != math.Float64bits(first[i].X) ||
				math.Float64bits(again[i].Y) != math.Float64bits(first[i].Y) {
				t.Fatalf("run %d node %q drifted: (%v,%v) vs (%v,%v)",
					run, again[i].Title, again[i].X, again[i].Y, first[i].X, first[i].Y)
			}
		}
	}
}

// Layout must be idempotent given the same input: calling it twice on a copy of
// the same titles cannot produce a different picture. This is what catches a
// layout that depends on mutation of its argument.
func TestLayoutIsIdempotentUnderRepeatedCalls(t *testing.T) {
	nodes := []Node{{Title: "one"}, {Title: "two"}, {Title: "three"}}
	edges := []Edge{{From: 0, To: 1, Ten: 0.4}, {From: 1, To: 2, Ten: 0.6}}

	a := append([]Node(nil), nodes...)
	Layout(a, edges, 260)
	b := append([]Node(nil), nodes...)
	Layout(b, edges, 260)
	Layout(b, edges, 260) // a third time, on already-laid-out data

	for i := range a {
		if a[i].X != b[i].X || a[i].Y != b[i].Y {
			t.Fatalf("node %q moved on re-layout: (%v,%v) vs (%v,%v)",
				a[i].Title, a[i].X, a[i].Y, b[i].X, b[i].Y)
		}
	}
}

func TestLayoutKeepsNodesInsideTheCanvas(t *testing.T) {
	// The frontend letterboxes a fixed square, so anything outside [0,1] is
	// drawn off-screen and simply lost.
	var nodes []Node
	var edges []Edge
	for i := 0; i < 60; i++ {
		nodes = append(nodes, Node{Title: "node-" + string(rune('a'+i%26)) + strconv.Itoa(i)})
		if i > 0 {
			edges = append(edges, Edge{From: i - 1, To: i, Ten: float64(i%7) / 6})
		}
	}
	Layout(nodes, edges, 260)
	for i, n := range nodes {
		if math.IsNaN(n.X) || math.IsNaN(n.Y) {
			t.Fatalf("node %d is NaN: (%v,%v)", i, n.X, n.Y)
		}
		if n.X < 0 || n.X > 1 || n.Y < 0 || n.Y > 1 {
			t.Fatalf("node %q outside the unit square: (%v,%v)", n.Title, n.X, n.Y)
		}
	}
}

// A degenerate graph must not blow up: a snapshot with a single article or with
// nothing but one isolated node is a shape a future build could emit.
func TestLayoutSurvivesDegenerateInput(t *testing.T) {
	Layout(nil, nil, 260)
	Layout([]Node{{Title: "only"}}, nil, 0)
	Layout([]Node{{Title: "only"}}, []Edge{{From: 0, To: 0, Ten: 1}}, 260)
}

func TestTemperatureIsDeterministicAndBounded(t *testing.T) {
	// Temperature is a pure function of the step index -- no clock, no RNG state.
	// That is what lets a visitor joining at any point reconstruct the exposure.
	for step := 0; step < 20000; step++ {
		got := temperature(step)
		if got != temperature(step) {
			t.Fatalf("step %d not reproducible", step)
		}
		if got < 0 || got > 1 {
			t.Fatalf("step %d temperature %v outside [0,1]", step, got)
		}
	}
	if temperature(0) == temperature(1) && temperature(100) == temperature(101) {
		t.Errorf("temperature is constant; the walk would never change temperament")
	}
}

func TestSplitMixIsDeterministic(t *testing.T) {
	// Not a cryptographic RNG on purpose: it has to be reproducible across
	// machines and runs, which is the opposite of what a secure RNG promises.
	for _, seed := range []uint64{0, 1, 0x0d12a177, ^uint64(0)} {
		a, b := newRNG(seed), newRNG(seed)
		for i := 0; i < 50; i++ {
			if a.Uint64() != b.Uint64() {
				t.Fatalf("seed %d diverged at draw %d", seed, i)
			}
		}
	}
	if newRNG(1).Uint64() == newRNG(2).Uint64() {
		t.Errorf("different seeds produced the same first draw")
	}
}

// TestServedGraphEdgesAreTriples pins the wire format of /api/graph end to end,
// through the gzip path a client actually takes.
//
// This exists because the two representations drifted: the snapshot stores edges
// as [from, to, ten] triples but the encoder was handing out Edge structs, so
// the client saw objects. Indexing an object with e[0] yields undefined rather
// than raising, so nothing failed -- every tension lookup quietly returned
// "unknown" and the whole field rendered as uniformly frayed. A silent shape
// change like that needs a test that reads the served bytes, not the struct.
func TestServedGraphEdgesAreTriples(t *testing.T) {
	g := &Graph{
		Nodes: []Node{
			{Title: "Alpha", Intro: "a", Depth: 0, InDeg: 1, X: 0.1, Y: 0.2},
			{Title: "Beta", Intro: "b", Depth: 1, InDeg: 0, X: 0.3, Y: 0.4},
		},
		Edges: []Edge{{From: 0, To: 1, Ten: 0.42}},
	}
	cfg := config{epoch: time.Now(), interval: time.Second, iters: 1, seed: 7}
	srv := newServer(g, cfg)

	// Both serving paths must decode to identical JSON, so the wire format is
	// asserted from decoded bytes rather than from one particular transport.
	checkTriples := func(body []byte) {
		var served struct {
			Nodes []struct {
				Title string  `json:"title"`
				X     float64 `json:"x"`
				Y     float64 `json:"y"`
			} `json:"nodes"`
			Edges [][]float64 `json:"edges"`
		}
		if err := json.Unmarshal(body, &served); err != nil {
			t.Fatalf("edges are not [from,to,ten] triples (they decoded as %T): %v",
				served.Edges, err)
		}
		if len(served.Edges) != 1 {
			t.Fatalf("got %d edges, want 1", len(served.Edges))
		}
		triple := served.Edges[0]
		if len(triple) != 3 {
			t.Fatalf("edge has %d fields, want 3: %v", len(triple), triple)
		}
		if triple[0] != 0 || triple[1] != 1 {
			t.Errorf("edge endpoints are %v, want [0 1 ...]", triple[:2])
		}
		if math.Abs(triple[2]-0.42) > 1e-9 {
			t.Errorf("tension is %v, want 0.42", triple[2])
		}
		// Layout coordinates must survive the round trip, or every replica draws the
		// same graph in a different place.
		if served.Nodes[1].X != 0.3 || served.Nodes[1].Y != 0.4 {
			t.Errorf("node coords lost in transit: %+v", served.Nodes[1])
		}
		if served.Nodes[0].Title != "Alpha" {
			t.Errorf("titles lost in transit: %+v", served.Nodes[0])
		}
	}

	// Path 1: a client that advertised gzip gets the pre-compressed buffer verbatim.
	gzReq := httptest.NewRequest("GET", "/api/graph", nil)
	gzReq.Header.Set("Accept-Encoding", "gzip, deflate")
	gzRec := httptest.NewRecorder()
	srv.handleGraph(gzRec, gzReq)

	if gzRec.Code != 200 {
		t.Fatalf("gzip path status %d, want 200", gzRec.Code)
	}
	if got := gzRec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding is %q, want gzip", got)
	}
	if gzRec.Body.String() != string(srv.graphGZ) {
		t.Error("gzip path did not serve the pre-compressed payload verbatim")
	}
	raw, err := gunzip(gzRec.Body.Bytes())
	if err != nil {
		t.Fatalf("payload is not valid gzip: %v", err)
	}
	checkTriples(raw)

	// Path 2: a client that did not advertise gzip must be handed plain JSON. This
	// is the defect that shipped: Content-Encoding was set unconditionally, so
	// every request without Accept-Encoding -- curl and most scripts included --
	// received raw deflate bytes labelled as application/json.
	req := httptest.NewRequest("GET", "/api/graph", nil)
	rec := httptest.NewRecorder()
	srv.handleGraph(rec, req)

	if rec.Code != 200 {
		t.Fatalf("plain path status %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("unsolicited Content-Encoding %q for a request with no Accept-Encoding", got)
	}
	if rec.Body.String() != string(srv.graphJ) {
		t.Error("plain path did not serve the uncompressed payload verbatim")
	}
	checkTriples(rec.Body.Bytes())

	// Without Vary, a shared cache can hand one form to a client that wanted the other.
	if got := gzRec.Header().Get("Vary"); got != "Accept-Encoding" {
		t.Errorf("Vary is %q, want Accept-Encoding", got)
	}
}
