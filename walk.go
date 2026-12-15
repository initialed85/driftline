package main

import "math"

// The walk is a pure function. Given a graph, an epoch and a step number, the
// position of the thought at that step can be recomputed by anyone, anywhere,
// with no access to this process. That is the whole point: there is no state to
// lose, no session to break, nothing to leak. A pod restart is invisible to it.
//
// Policy, in one sentence: follow the graph, preferring the weak links over the
// strong ones, with a preference that itself drifts slowly between "stay local"
// and "reach for something unrelated" -- so the trace accumulates dense local
// clusters punctuated by long frayed filaments that cross the whole field.

// Step is where the walk stands after one move.
type Step struct {
	From int     // node index the walk left
	To   int     // node index the walk arrived at
	Ten  float64 // tension of the edge used: shared-neighbour Jaccard, 0..1
	Kind string  // "out" (followed a real link), "in" (used an in-edge), "reset" (dead end)
	Temp float64 // temperature that step: 0 = prefer strong links, 1 = prefer weak ones
	Mood string  // short label for the temperature, for humans reading the log
	Note string  // why this move happened, when it was not an ordinary move
}

// Walk is the deterministic state machine. It is replayable from zero.
type Walk struct {
	g     *Graph
	rng   *rng
	cur   int
	hist  []int // recently visited node indices, oldest first (anti-return bias)
	steps []Step
}

const (
	histWindow = 40   // how far back the anti-return bias looks
	moodPeriod = 4096 // steps per temperature cycle; not a divisor of anything nice on purpose
)

// NewWalk starts the walk at a deterministic position for the seed.
func NewWalk(g *Graph, seed uint64) *Walk {
	w := &Walk{g: g, rng: newRNG(seed)}
	// Deterministic start: the first node is a function of the seed alone, so two
	// independent implementations agree before a single step is taken.
	w.cur = int(w.rng.Uint64() % uint64(len(g.Nodes)))
	return w
}

// Steps reports how many moves have been taken.
func (w *Walk) Steps() int { return len(w.steps) }

// Current reports the node the walk is standing on.
func (w *Walk) Current() int { return w.cur }

// Path returns every step taken so far, oldest first.
func (w *Walk) Path() []Step { return w.steps }

// Tail returns the last n steps, oldest first.
func (w *Walk) Tail(n int) []Step {
	if n > len(w.steps) {
		n = len(w.steps)
	}
	out := make([]Step, n)
	copy(out, w.steps[len(w.steps)-n:])
	return out
}

// Advance takes one more step. Callers drive it; the walk does not keep time.
func (w *Walk) Advance() Step {
	temp := temperature(w.Steps())
	s := w.move(temp)
	w.steps = append(w.steps, s)
	w.touch(s.To)
	w.cur = s.To
	return s
}

// temperature drifts between local and far-reaching preference. Two incommensurate
// periods plus a little hashed noise, so it never visibly repeats but always lands
// on the same value for the same step number.
func temperature(step int) float64 {
	f := float64(step)
	a := math.Sin(2*math.Pi*f/float64(moodPeriod)) * 0.5
	b := math.Sin(2*math.Pi*f/float64(moodPeriod*7+13)) * 0.5
	h := hashFloat(uint64(step)*0x9e3779b97f4a7c15 + 0x5bf03635)
	v := 0.5 + 0.34*a + 0.16*b + 0.08*(h-0.5)
	return clamp01(v)
}

func mood(t float64) string {
	switch {
	case t < 0.25:
		return "settling"
	case t < 0.45:
		return "following"
	case t < 0.6:
		return "wandering"
	case t < 0.8:
		return "reaching"
	default:
		return "straining"
	}
}

// move picks the next node. Candidates are scored against the temperature: at
// low temperature strong (high tension) edges win, at high temperature weak
// edges win, and recently visited nodes are always penalised so the walk keeps
// moving instead of oscillating between two hubs.
//
// Sampling is an exact softmax over every candidate. A tournament or truncated
// sample would be cheaper per step, but it would silently turn the walk into a
// gradient descent whenever one option dominated -- which is the failure mode
// that makes a trace look mechanical rather than wandering.
const sharpness = 2.0

func (w *Walk) move(temp float64) Step {
	cands := w.candidates(w.cur)
	if len(cands) == 0 {
		// Every node we kept has at least one edge by construction, so this only
		// happens for a node whose links all fell outside the kept set.
		return Step{From: w.cur, To: w.cur, Kind: "reset", Temp: temp, Mood: mood(temp),
			Note: "dead end: no edges in the kept set"}
	}
	if len(cands) == 1 {
		return w.emit(cands[0], temp)
	}

	// Shift by the max before exponentiating so the weights cannot overflow.
	scores := make([]float64, len(cands))
	best := -math.Inf(1)
	for i, c := range cands {
		scores[i] = w.score(c, temp)
		if scores[i] > best {
			best = scores[i]
		}
	}
	tot := 0.0
	wts := make([]float64, len(cands))
	for i := range cands {
		wts[i] = math.Exp((scores[i] - best) * sharpness)
		tot += wts[i]
	}

	r := w.rng.Float64() * tot
	acc := 0.0
	for i, c := range cands {
		acc += wts[i]
		if r <= acc {
			return w.emit(c, temp)
		}
	}
	return w.emit(cands[len(cands)-1], temp)
}

func (w *Walk) emit(c candidate, temp float64) Step {
	return Step{
		From: w.cur,
		To:   c.to,
		Ten:  c.ten,
		Kind: c.kind,
		Temp: temp,
		Mood: mood(temp),
	}
}

// score is how attractive a candidate is at this temperature. Higher is better.
func (w *Walk) score(c candidate, temp float64) float64 {
	s := 0.0
	// Weak links are the interesting ones. The weight of that preference is the
	// temperature, so at temp=0 the walk follows strong edges and at temp=1 it
	// actively hunts for the frayed long-range connections.
	s += temp * (1 - c.ten) * 3.0
	s += (1 - temp) * c.ten * 1.6
	// Never come straight back. Recent nodes fade out over the lookback window.
	if age, ok := w.recentAge(c.to); ok {
		s -= 4.0 * (1 - float64(age)/float64(histWindow))
	}
	// A mild pull toward well-connected nodes: they are hubs for a reason, and
	// without this the walk starves in thin outskirts.
	s += math.Min(math.Log10(float64(w.g.Degree(c.to))+1), 2.5) * 0.22
	return s
}

type candidate struct {
	to   int
	ten  float64
	kind string
}

// candidates returns the edges leaving the current node. Out-edges are real
// Wikipedia links and are preferred; in-edges are used only when a node has no
// out-edges in the kept set, and are labelled honestly as such.
func (w *Walk) candidates(n int) []candidate {
	var out []candidate
	for _, e := range w.g.Out[n] {
		out = append(out, candidate{to: e.To, ten: e.Ten, kind: "out"})
	}
	if len(out) > 0 {
		return out
	}
	var in []candidate
	for _, e := range w.g.In[n] {
		in = append(in, candidate{to: e.From, ten: e.Ten, kind: "in"})
	}
	return in
}

func (w *Walk) touch(n int) {
	w.hist = append(w.hist, n)
	if len(w.hist) > histWindow {
		w.hist = w.hist[1:]
	}
}

// recentAge reports how many steps ago n was last visited, and whether it was
// visited within the lookback window at all. The window is small enough that a
// linear scan beats any bookkeeping here.
func (w *Walk) recentAge(n int) (int, bool) {
	for i := len(w.hist) - 1; i >= 0; i-- {
		if w.hist[i] == n {
			return len(w.hist) - 1 - i, true
		}
	}
	return 0, false
}

// rng is a small deterministic generator. SplitMix64: three lines, good enough
// for a walk, and identical on every platform -- which matters more than quality
// here, because the point is that anyone else can reproduce the same sequence.
type rng struct{ s uint64 }

func newRNG(seed uint64) *rng { return &rng{s: seed} }

func (r *rng) Uint64() uint64 {
	r.s += 0x9e3779b97f4a7c15
	z := r.s
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func (r *rng) Float64() float64 {
	return float64(r.Uint64()>>11) / float64(uint64(1)<<53)
}

// hashFloat maps a uint64 to a float in [0,1) deterministically.
func hashFloat(x uint64) float64 {
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	return float64(x>>11) / float64(uint64(1)<<53)
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
