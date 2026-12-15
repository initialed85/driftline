package main

import (
	"encoding/json"
	"fmt"
	"math"
)

// Edge is one link in the kept graph. Ten is measured, not asserted: the Jaccard
// overlap of the two endpoints' real neighbour sets. 1.0 means they are
// interchangeable, 0.0 means nothing in the article was alike.
//
// On the wire an edge is the bare triple [from, to, ten], not this struct. That
// is what the snapshot file stores and what the frontend indexes, and it is
// roughly a third of the size of repeating the key names once per edge in a
// multi-megabyte payload. Edge exists because the walk needs named fields; use
// wireEdges() whenever serialising for a client.
type Edge struct {
	From int     `json:"from"`
	To   int     `json:"to"`
	Ten  float64 `json:"ten"`
}

// wireEdges flattens edges to [from, to, ten] triples.
func wireEdges(edges []Edge) [][]float64 {
	out := make([][]float64, len(edges))
	for i, e := range edges {
		out[i] = []float64{float64(e.From), float64(e.To), e.Ten}
	}
	return out
}

// Node is one article kept in the graph.
type Node struct {
	Title string  `json:"title"`
	Intro string  `json:"intro"`
	Depth int     `json:"depth"`
	InDeg int     `json:"in_degree"`
	X     float64 `json:"x"` // layout position, 0..1
	Y     float64 `json:"y"`
}

// Graph is the loaded, indexed, laid-out knowledge field.
type Graph struct {
	Nodes     []Node   `json:"nodes"`
	Edges     []Edge   `json:"edges"`
	Out       [][]Edge `json:"-"` // out-edges by node index
	In        [][]Edge `json:"-"` // in-edges by node index
	Generated string   `json:"generated"`
	Source    string   `json:"source"`
}

type rawGraph struct {
	Generated string `json:"generated"`
	Source    string `json:"source"`
	Nodes     []struct {
		T  string `json:"t"`
		I  string `json:"i"`
		D  int    `json:"d"`
		In int    `json:"in"`
	} `json:"nodes"`
	Edges [][]float64 `json:"edges"` // [fromIdx, toIdx, jaccard]
}

// LoadGraph decodes the shipped snapshot and indexes it.
func LoadGraph(data []byte) (*Graph, error) {
	var r rawGraph
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("decode graph: %w", err)
	}
	g := &Graph{
		Generated: r.Generated,
		Source:    r.Source,
		Nodes:     make([]Node, len(r.Nodes)),
		Out:       make([][]Edge, len(r.Nodes)),
		In:        make([][]Edge, len(r.Nodes)),
	}
	for i, n := range r.Nodes {
		g.Nodes[i] = Node{Title: n.T, Intro: n.I, Depth: n.D, InDeg: n.In}
	}
	for _, e := range r.Edges {
		if len(e) < 3 {
			continue
		}
		f, t := int(e[0]), int(e[1])
		if f < 0 || f >= len(g.Nodes) || t < 0 || t >= len(g.Nodes) {
			continue
		}
		if f == t {
			continue
		}
		ed := Edge{From: f, To: t, Ten: e[2]}
		g.Edges = append(g.Edges, ed)
		g.Out[f] = append(g.Out[f], ed)
		g.In[t] = append(g.In[t], ed)
	}
	return g, nil
}

// Degree counts every edge touching a node, in or out.
func (g *Graph) Degree(n int) int { return len(g.Out[n]) + len(g.In[n]) }

// Tension returns the shared-neighbour score of the link between two nodes, or
// -1 when there is no kept link between them at all.
func (g *Graph) Tension(a, b int) float64 {
	for _, e := range g.Out[a] {
		if e.To == b {
			return e.Ten
		}
	}
	for _, e := range g.In[a] {
		if e.From == b {
			return e.Ten
		}
	}
	return -1
}

// Layout places the nodes deterministically. Two things matter: it must be a
// pure function of the node list (so every replica and every visitor agrees on
// where things are), and it must let clusters emerge from connectivity rather
// than from a list I typed by hand.
//
// This is a small force-directed relaxation with grid-bucketed repulsion, seeded
// from a hash of each title so the same articles always land in the same region
// before relaxation starts. Iterations are fixed, not "until it settles", so the
// output is byte-identical everywhere.
func Layout(nodes []Node, edges []Edge, iterations int) {
	n := len(nodes)
	if n == 0 {
		return
	}
	x := make([]float64, n)
	y := make([]float64, n)
	for i, nd := range nodes {
		h := hashFloat(seedFrom([]byte(nd.Title)))
		h2 := hashFloat(seedFrom([]byte(nd.Title)) ^ 0xa5a5a5a5)
		x[i] = h
		y[i] = h2
	}

	// Adjacency as flat slices for the inner loop.
	type adjPair struct {
		other int
		ten   float64
	}
	adj := make([][]adjPair, n)
	for _, e := range edges {
		adj[e.From] = append(adj[e.From], adjPair{e.To, e.Ten})
		adj[e.To] = append(adj[e.To], adjPair{e.From, e.Ten})
	}

	// Springs want strong links short and weak links allowed to stay long, so a
	// weak link pulls gently and cannot drag a cluster apart.
	const targetDist = 0.055
	const cell = 0.06 // repulsion grid size
	repel := 0.00042

	for it := 0; it < iterations; it++ {
		// Cooling: early iterations move a lot, later ones nudge.
		temp := 0.09 * math.Pow(0.988, float64(it))
		if temp < 0.0006 {
			temp = 0.0006
		}

		dx := make([]float64, n)
		dy := make([]float64, n)

		// Repulsion, restricted to nearby nodes via a uniform grid.
		buckets := make(map[[2]int][]int, n)
		for i := 0; i < n; i++ {
			k := [2]int{int(x[i] / cell), int(y[i] / cell)}
			buckets[k] = append(buckets[k], i)
		}
		for i := 0; i < n; i++ {
			cx, cy := int(x[i]/cell), int(y[i]/cell)
			for ox := -1; ox <= 1; ox++ {
				for oy := -1; oy <= 1; oy++ {
					for _, j := range buckets[[2]int{cx + ox, cy + oy}] {
						if j == i {
							continue
						}
						dxx := x[i] - x[j]
						dyy := y[i] - y[j]
						d2 := dxx*dxx + dyy*dyy
						if d2 < 1e-9 {
							d2 = 1e-9
							dxx = temp
						}
						if d2 > 0.09 { // nothing beyond 3 cells can matter
							continue
						}
						f := repel / d2
						dx[i] += dxx * f
						dy[i] += dyy * f
					}
				}
			}
		}

		// Attraction along edges, weighted by tension: a strong link is a short
		// spring, a weak link barely pulls at all.
		for i := 0; i < n; i++ {
			for _, p := range adj[i] {
				dxx := x[p.other] - x[i]
				dyy := y[p.other] - y[i]
				d := math.Sqrt(dxx*dxx + dyy*dyy)
				if d < 1e-9 {
					d = 1e-9
				}
				want := targetDist * (1.6 - 1.2*p.ten)
				f := (d - want) * 0.0022 * (0.25 + 0.75*p.ten)
				dx[i] += dxx / d * f
				dy[i] += dyy / d * f
			}
		}

		// Apply with a speed limit, then keep everything inside the unit square.
		maxStep := temp * 3
		for i := 0; i < n; i++ {
			m := math.Sqrt(dx[i]*dx[i] + dy[i]*dy[i])
			if m > maxStep && m > 0 {
				dx[i] = dx[i] / m * maxStep
				dy[i] = dy[i] / m * maxStep
			}
			x[i] += dx[i]
			y[i] += dy[i]
			if x[i] < 0.02 {
				x[i] = 0.02
			}
			if x[i] > 0.98 {
				x[i] = 0.98
			}
			if y[i] < 0.02 {
				y[i] = 0.02
			}
			if y[i] > 0.98 {
				y[i] = 0.98
			}
		}
	}

	for i := range nodes {
		nodes[i].X = x[i]
		nodes[i].Y = y[i]
	}
}

// seedFrom is FNV-1a, deterministic across platforms and runs.
func seedFrom(b []byte) uint64 {
	var h uint64 = 0xcbf29ce484222325
	for _, c := range b {
		h ^= uint64(c)
		h *= 0x100000001b3
	}
	return h
}
