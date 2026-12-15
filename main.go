package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed data/graph.json.gz
var graphGZ []byte

//go:embed web
var embedFS embed.FS

// epoch is the moment this exposure began. It is a constant in the source, not
// the process start time, and that is the whole point: a pod restart, a roll, a
// new replica -- none of them rewind or fork the picture. Everyone watching sees
// the same step at the same instant, because the step is derived from a clock
// nobody controls.
//
// Change this string deliberately, once, and you start a new exposure.
//
// It must be in the PAST. A future epoch is not a no-op, it is a blank screen:
// step is derived from now-epoch, so while the constant runs ahead of the clock
// the walk never advances and every visitor gets an empty canvas -- silently,
// with no error anywhere. run() logs a warning when it sees this, and
// validate.sh asserts the exposure has actually begun, because the failure mode
// of a stale constant is invisible to everything else.
const epochRFC3339 = "2026-12-15T00:00:00Z"

// version is stamped by the linker at build time.
var version = "dev"

type config struct {
	addr     string
	epoch    time.Time
	interval time.Duration
	iters    int
	seed     uint64
}

func loadConfig() config {
	var c config
	flag.StringVar(&c.addr, "addr", envOr("PORT", "8080"), "listen address")
	flag.DurationVar(&c.interval, "interval", envDur("DRIFTLINE_INTERVAL", 4*time.Second), "seconds per step")
	flag.IntVar(&c.iters, "layout-iters", envInt("DRIFTLINE_LAYOUT_ITERS", 260), "force-directed relaxation iterations")
	flag.Uint64Var(&c.seed, "seed", 0x0d12a177, "walk seed")
	if v := os.Getenv("DRIFTLINE_EPOCH"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err == nil {
			c.epoch = t
		} else {
			log.Printf("DRIFTLINE_EPOCH=%q unparseable, using source constant", v)
		}
	} else {
		t, err := time.Parse(time.RFC3339, epochRFC3339)
		if err != nil {
			log.Fatalf("bad epochRFC3339 constant: %v", err)
		}
		c.epoch = t
	}
	flag.Parse()
	return c
}

func main() {
	cfg := loadConfig()

	raw, err := gunzip(graphGZ)
	if err != nil {
		log.Fatalf("decompress embedded graph: %v", err)
	}
	g, err := LoadGraph(raw)
	if err != nil {
		log.Fatalf("load graph: %v", err)
	}
	t0 := time.Now()
	Layout(g.Nodes, g.Edges, cfg.iters)
	log.Printf("graph: %d nodes %d edges, laid out in %s",
		len(g.Nodes), len(g.Edges), time.Since(t0).Round(time.Millisecond))

	// Tension distribution is worth logging: it is the honest measure the whole
	// visual rests on, and if it ever collapses to all-zeros the fraying is a lie.
	var lo, hi float64 = 1, 0
	for _, e := range g.Edges {
		if e.Ten < lo {
			lo = e.Ten
		}
		if e.Ten > hi {
			hi = e.Ten
		}
	}
	if len(g.Edges) > 0 {
		log.Printf("tension range: %.4f .. %.4f", lo, hi)
	}

	srv := newServer(g, cfg)

	httpSrv := &http.Server{
		Addr:              ":" + cfg.addr,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go srv.run(ctx)
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	log.Printf("driftline %s listening on :%s (epoch %s, step %s)",
		version, cfg.addr, cfg.epoch.UTC().Format(time.RFC3339), cfg.interval)
	// A future epoch means step stays 0 forever: an empty canvas with no error
	// anywhere. That is the one failure mode worth being loud about at startup.
	if d := time.Since(cfg.epoch); d < 0 {
		log.Printf("WARNING: epoch is %s in the future; the exposure has not begun "+
			"and every visitor sees an empty canvas until then", -d.Round(time.Minute))
	}
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("listen: %v", err)
	}
}

// server owns the walk. The walk is the only mutable thing here; the graph and
// its pre-compressed serving form are fixed for the life of the process.
type server struct {
	g       *Graph
	graphGZ []byte
	graphJ  []byte
	cfg     config

	mu    sync.RWMutex
	walk  *Walk
	epoch time.Time
}

func newServer(g *Graph, cfg config) *server {
	// Compress once. Doing this per request would burn CPU on a multi-megabyte
	// payload that is identical every time, and would make the graph endpoint the
	// slowest thing in the service for no reason.
	// Edges go out as [from, to, ten] triples, matching the snapshot on disk and
	// the indexing the frontend does. Encoding the Edge structs directly would
	// emit objects, which the client cannot index positionally -- and would
	// silently degrade every tension lookup to "unknown" rather than fail loudly.
	type wireGraph struct {
		Nodes     []Node      `json:"nodes"`
		Edges     [][]float64 `json:"edges"`
		Generated string      `json:"generated"`
		Source    string      `json:"source"`
	}
	// Encode once, uncompressed, then compress a copy of those exact bytes. Doing
	// it the other way round (encoding straight into the gzip writer) would mean
	// the two served forms are produced by two separate passes and could drift.
	var raw bytes.Buffer
	enc := json.NewEncoder(&raw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(wireGraph{
		Nodes:     g.Nodes,
		Edges:     wireEdges(g.Edges),
		Generated: g.Generated,
		Source:    g.Source,
	}); err != nil {
		log.Fatalf("encode graph: %v", err)
	}

	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw.Bytes()); err != nil {
		log.Fatalf("gzip graph: %v", err)
	}
	if err := zw.Close(); err != nil {
		log.Fatalf("close gzip writer: %v", err)
	}
	log.Printf("graph payload: %.2f MB raw, %.2f MB gzipped",
		float64(raw.Len())/1e6, float64(buf.Len())/1e6)
	return &server{
		g:       g,
		graphGZ: buf.Bytes(),
		graphJ:  raw.Bytes(),
		cfg:     cfg,
		walk:    NewWalk(g, cfg.seed),
		epoch:   cfg.epoch,
	}
}

// run advances the walk on a ticker. Catching up after a slow tick is capped:
// if the process was frozen for an hour we do not want to spend a minute
// replaying, and the picture is derived from the clock anyway, so skipping
// ahead is lossless in the only sense that matters -- the next step is correct.
func (s *server) run(ctx context.Context) {
	const maxCatchUp = 2000
	t := time.NewTicker(s.cfg.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.mu.Lock()
			want := int(now.Sub(s.epoch) / s.cfg.interval)
			have := s.walk.Steps()
			if want > have {
				n := want - have
				if n > maxCatchUp {
					n = maxCatchUp
				}
				for i := 0; i < n; i++ {
					s.walk.Advance()
				}
			}
			s.mu.Unlock()
		}
	}
}

func (s *server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/path", s.handlePath)
	mux.HandleFunc("/api/node", s.handleNode)
	mux.HandleFunc("/api/graph", s.handleGraph)
	mux.HandleFunc("/about", s.handleAbout)
	// The two assets are named explicitly rather than served from a directory:
	// there are exactly two of them and a catch-all would also start answering
	// for paths that should 404.
	mux.Handle("/app.js", s.staticAsset("web/app.js", "text/javascript; charset=utf-8"))
	mux.Handle("/style.css", s.staticAsset("web/style.css", "text/css; charset=utf-8"))
	mux.HandleFunc("/favicon.ico", s.handleFavicon)
	return mux
}

func (s *server) staticAsset(name, ctype string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := embedFS.ReadFile(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Write(data)
	}
}

// handleFavicon answers with an empty 204 so browsers stop asking, rather than
// logging a 404 for every visit.
func (s *server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{"ok": true, "version": version, "steps": s.walk.Steps()})
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := embedFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "missing index", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(data)
}

func (s *server) handleAbout(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/about" {
		http.NotFound(w, r)
		return
	}
	data, err := embedFS.ReadFile("web/about.txt")
	if err != nil {
		http.Error(w, "missing about", 500)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(data)
}

func (s *server) handleState(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	steps := s.walk.Steps()
	cur := s.walk.Current()
	tail := s.walk.Tail(40)
	s.mu.RUnlock()

	type tailStep struct {
		Title string  `json:"title"`
		From  string  `json:"from,omitempty"`
		Ten   float64 `json:"tension"`
		Kind  string  `json:"kind"`
		Mood  string  `json:"mood"`
	}
	tt := make([]tailStep, 0, len(tail))
	for _, st := range tail {
		e := tailStep{Title: s.g.Nodes[st.To].Title, Ten: st.Ten, Kind: st.Kind, Mood: st.Mood}
		if st.From >= 0 && st.From < len(s.g.Nodes) {
			e.From = s.g.Nodes[st.From].Title
		}
		tt = append(tt, e)
	}

	writeJSON(w, map[string]any{
		"version": version,
		"epoch":   s.epoch.UTC().Format(time.RFC3339),
		"step":    steps,
		// temperature and mood are pure functions of the step index, so recomputing
		// them here rather than reading them off the last Step keeps this endpoint
		// honest about the same thing the walk claims: no state is carried. Served
		// unrounded, like every other float in this API.
		"temperature": temperature(steps),
		"mood":        mood(temperature(steps)),
		"interval":    s.cfg.interval.String(),
		"current": map[string]any{
			"index": cur,
			"title": s.g.Nodes[cur].Title,
			"intro": s.g.Nodes[cur].Intro,
		},
		"graph": map[string]any{"nodes": len(s.g.Nodes), "edges": len(s.g.Edges)},
		"tail":  tt,
		"note":  "the step count is derived from wall-clock time since the epoch; there is no stored state",
	})
}

func (s *server) handlePath(w http.ResponseWriter, r *http.Request) {
	// since=N returns everything from step N onward, so a client that has already
	// drawn its exposure only has to fetch the new tail instead of replaying the
	// whole thing. limit caps the response for a cold start.
	limit := 200000
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 500000 {
		limit = 500000
	}
	since := 0
	if v := r.URL.Query().Get("since"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			since = n
		}
	}

	s.mu.RLock()
	path := s.walk.Path()
	start := since
	if start > len(path) {
		start = len(path)
	}
	end := start + limit
	if end > len(path) {
		end = len(path)
	}
	// A flat list of node indices is the entire state. Tension is recoverable
	// from /api/graph and "from" is the previous entry, so this is the smallest
	// thing that can be replayed.
	idx := make([]int, 0, end-start)
	for i := start; i < end; i++ {
		idx = append(idx, path[i].To)
	}
	s.mu.RUnlock()

	writeJSON(w, map[string]any{
		"total_steps": len(path),
		"since":       start,
		"next":        end,
		"truncated":   end < len(path),
		"nodes":       idx,
	})
}

func (s *server) handleNode(w http.ResponseWriter, r *http.Request) {
	title := r.URL.Query().Get("title")
	if title == "" {
		http.Error(w, "title required", http.StatusBadRequest)
		return
	}
	for i, n := range s.g.Nodes {
		if n.Title == title {
			type edge struct {
				Title string  `json:"title"`
				Ten   float64 `json:"tension"`
				Dir   string  `json:"direction"`
			}
			var es []edge
			for _, e := range s.g.Out[i] {
				es = append(es, edge{s.g.Nodes[e.To].Title, e.Ten, "out"})
			}
			for _, e := range s.g.In[i] {
				es = append(es, edge{s.g.Nodes[e.From].Title, e.Ten, "in"})
			}
			writeJSON(w, map[string]any{
				"title": n.Title, "intro": n.Intro, "depth": n.Depth,
				"in_degree": n.InDeg, "degree": s.g.Degree(i),
				"x": n.X, "y": n.Y, "links": es,
			})
			return
		}
	}
	http.Error(w, "no such node", http.StatusNotFound)
}

func (s *server) handleGraph(w http.ResponseWriter, r *http.Request) {
	// Layout positions are part of the answer here: two implementations of the
	// walk agree on steps but would disagree on where things are drawn unless the
	// layout is shared too. The payload is compressed once at startup and served
	// from memory -- it is megabytes of JSON and never changes for a deployment.
	// Only claim gzip for clients that asked for it. Setting Content-Encoding
	// unconditionally hands raw deflate bytes to anything that did not send
	// Accept-Encoding -- which is every curl and most scripts, and those are the
	// agents this API is documented for. Vary keeps caches from cross-wiring the
	// two forms.
	s.mu.RLock()
	gz, jz := s.graphGZ, s.graphJ
	s.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("Vary", "Accept-Encoding")
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(gz)))
		w.Write(gz)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(jz)))
	w.Write(jz)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		log.Printf("encode: %v", err)
	}
}

func gunzip(b []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	var out bytes.Buffer
	if _, err := io.Copy(&out, zr); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
		fmt.Fprintf(os.Stderr, "invalid %s=%q, using %s\n", k, v, def)
	}
	return def
}
