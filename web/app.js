/* driftline: the exposure.
 *
 * The picture is an accumulation buffer. Every step deposits one stroke into a
 * fixed square offscreen canvas and nothing is ever removed, so what you are
 * looking at is a record of elapsed time -- the same trick as leaving a shutter
 * open. Resizing the window does not replay anything: the ink lives in the
 * square buffer and the visible canvas just blits it into the letterboxed rect,
 * so a resize is free and the geometry never distorts.
 *
 * Line texture is the honest part. Two articles that share many neighbours get
 * one clean taut strand. Two that share almost nothing get separate filaments
 * that wander between them, because a weak connection is not a straight line
 * and pretending otherwise would be the one lie this piece exists to avoid.
 */

const INK = 1600;                       // side of the accumulation buffer, in ink px
const TENSION_FRAY = 0.16;              // below this a link renders as separate filaments
const BLOOM_ALPHA = 0.05;               // constant per visit: N visits accumulate N blooms
const BLOOM_R = 2.6;

const canvas = document.getElementById('field');
const ctx = canvas.getContext('2d', { alpha: false });

// The ink buffer. Created once; only ever added to.
const ink = document.createElement('canvas');
ink.width = INK;
ink.height = INK;
const ictx = ink.getContext('2d');
ictx.fillStyle = '#08090c';
ictx.fillRect(0, 0, INK, INK);

let W = 0, H = 0, DPR = 1;
let rect = { x: 0, y: 0, s: 0 };        // letterbox rect of the ink buffer on screen

let graph = null;
let titleIdx = null;                    // title -> node index, for the live tail
let path = [];                          // node indices already inked, oldest first
let nextStep = 0;                       // index into the walk's history we have drawn up to
let totalSteps = 0;
let visits = null;                      // Int32Array over nodes
let state = null;
let pulse = 0;

function resize() {
  DPR = Math.min(window.devicePixelRatio || 1, 2);
  W = window.innerWidth;
  H = window.innerHeight;
  canvas.width = Math.floor(W * DPR);
  canvas.height = Math.floor(H * DPR);
  ctx.setTransform(DPR, 0, 0, DPR, 0, 0);
  const s = Math.min(W, H);
  rect = { x: (W - s) / 2, y: (H - s) / 2, s: s };
}

// node coords are 0..1 from the server, with a margin so edge blooms are not
// sliced off by the buffer boundary.
const MARGIN = 0.045;
function inkXY(node) {
  return [ (MARGIN + node.x * (1 - 2 * MARGIN)) * INK,
           (MARGIN + node.y * (1 - 2 * MARGIN)) * INK ];
}
function screenXY(node) {
  const [ix, iy] = inkXY(node);
  return [ rect.x + (ix / INK) * rect.s, rect.y + (iy / INK) * rect.s ];
}

// --- ink primitives -------------------------------------------------------

function inkSegment(fromIdx, toIdx, ten) {
  const a = graph.nodes[fromIdx], b = graph.nodes[toIdx];
  if (!a || !b) return;
  const [x1, y1] = inkXY(a), [x2, y2] = inkXY(b);
  const dx = x2 - x1, dy = y2 - y1;
  const len = Math.hypot(dx, dy) || 1;
  const nx = -dy / len, ny = dx / len;   // perpendicular

  if (ten >= TENSION_FRAY) {
    // One taut strand, and its opacity is the tension: a link with real shared
    // ground is simply more visible than one without.
    ictx.strokeStyle = 'rgba(146,176,204,' + (0.1 + 0.4 * ten).toFixed(3) + ')';
    ictx.lineWidth = 0.5 + 1.7 * ten;
    ictx.beginPath();
    ictx.moveTo(x1, y1);
    ictx.lineTo(x2, y2);
    ictx.stroke();
    return;
  }

  // Frayed: separate filaments bowing off the direct line, by an amount that
  // grows with how far the hop travelled.
  const spread = Math.min(30, 5 + len * 0.055);
  const strands = len > 260 ? 3 : 2;
  ictx.strokeStyle = 'rgba(214,158,104,0.15)';
  ictx.lineWidth = 0.45;
  for (let s = 0; s < strands; s++) {
    const side = s % 2 ? 1 : -1;
    const off = (s - (strands - 1) / 2) * spread * 0.55;
    const bow = spread * (0.5 + 0.5 * Math.sin(s * 2.1 + len * 0.013));
    const mx = (x1 + x2) / 2 + nx * (off + bow * side);
    const my = (y1 + y2) / 2 + ny * (off + bow * side);
    ictx.beginPath();
    ictx.moveTo(x1, y1);
    ictx.quadraticCurveTo(mx, my, x2, y2);
    ictx.stroke();
  }
}

// A bloom is a fixed-alpha dot. Repeated visits therefore stack up as light,
// which is what an exposure actually does -- no log scaling, no special case.
//
// The cost of that is saturation, and it is measured rather than guessed: over
// three days on the shipped graph the visit counts are heavily skewed
// (p10=4, p50=31, p90=160, max=699), so opacity 1-(1-A)^v reaches 0.80 at the
// median node and 429 of 1140 nodes pass 0.90. The periphery stays faint while
// the middle of the field goes uniformly bright. That is the honest behaviour of
// a fixed-alpha accumulation and it is why the piece reads as a slow exposure
// of the well-traversed region rather than as a map of the whole graph.
//
// Retuning A is a deliberate act, not a fix: it is one dial and it moves the
// whole curve, and the canvas has never been observed rendering here (no
// headless browser with a screenshot path), so the numbers above are the
// evidence any future change should be argued from.
function inkBloom(idx) {
  const n = graph.nodes[idx];
  if (!n) return;
  const [x, y] = inkXY(n);
  ictx.fillStyle = 'rgba(220,182,128,' + BLOOM_ALPHA + ')';
  ictx.beginPath();
  ictx.arc(x, y, BLOOM_R, 0, Math.PI * 2);
  ictx.fill();
}

function inkStep(i) {
  const to = path[i];
  if (to === undefined) return;
  if (i > 0) {
    const from = path[i - 1];
    let ten = graph.tension(from, to);
    if (ten < 0) ten = 0.02;   // no kept edge between them: treat as the weakest
    inkSegment(from, to, ten);
  }
  visits[to]++;
  inkBloom(to);
}

function replayAll() {
  ictx.fillStyle = '#08090c';
  ictx.fillRect(0, 0, INK, INK);
  if (visits) visits.fill(0);
  for (let i = 0; i < path.length; i++) inkStep(i);
}

// --- drawing --------------------------------------------------------------

function draw() {
  ctx.fillStyle = '#08090c';
  ctx.fillRect(0, 0, W, H);
  ctx.imageSmoothingEnabled = true;
  ctx.imageSmoothingQuality = 'medium';
  ctx.drawImage(ink, rect.x, rect.y, rect.s, rect.s);

  // The live step: a slow pulse on wherever the walk currently stands.
  if (state && graph) {
    const cur = graph.nodes[state.current.index];
    if (cur) {
      const [x, y] = screenXY(cur);
      const r = 5 + 2.4 * Math.sin(pulse);
      ctx.strokeStyle = 'rgba(233,196,140,0.5)';
      ctx.lineWidth = 0.9;
      ctx.beginPath();
      ctx.arc(x, y, Math.max(1.5, r), 0, Math.PI * 2);
      ctx.stroke();
      // Last few hops, brighter, so the recent path is legible against the past.
      const tail = state.tail || [];
      ctx.strokeStyle = 'rgba(226,186,130,0.30)';
      ctx.lineWidth = 1.1;
      for (let i = Math.max(0, tail.length - 12); i < tail.length; i++) {
        const t = tail[i];
        if (!t.from) continue;
        const a = titleIdx.get(t.from);
        const b = titleIdx.get(t.title);
        if (a === undefined || b === undefined) continue;
        const [x1, y1] = screenXY(graph.nodes[a]);
        const [x2, y2] = screenXY(graph.nodes[b]);
        ctx.beginPath();
        ctx.moveTo(x1, y1);
        ctx.lineTo(x2, y2);
        ctx.stroke();
      }
    }
  }
  pulse += 0.03;
  requestAnimationFrame(draw);
}

// --- interaction ----------------------------------------------------------

function nearestNode(mx, my) {
  let best = null, bestD = 15 * 15;
  for (let i = 0; i < graph.nodes.length; i++) {
    const [x, y] = screenXY(graph.nodes[i]);
    const d = (x - mx) ** 2 + (y - my) ** 2;
    if (d < bestD) { bestD = d; best = i; }
  }
  return best;
}

let probeNode = null;
function showProbe(idx) {
  const n = graph.nodes[idx];
  probeNode = idx;
  const v = visits ? visits[idx] : 0;
  document.getElementById('probe-title').textContent = n.title;
  document.getElementById('probe-intro').textContent = n.intro || '';
  document.getElementById('probe-meta').textContent =
    'landed on ' + v + (v === 1 ? ' time' : ' times') + ' during this exposure' +
    ' · in-degree ' + n.in_degree + ' · wikipedia, CC BY-SA 3.0';
  document.getElementById('probe').hidden = false;
}
function hideProbe() {
  probeNode = null;
  document.getElementById('probe').hidden = true;
}

canvas.addEventListener('click', ev => {
  const r = canvas.getBoundingClientRect();
  const idx = nearestNode(ev.clientX - r.left, ev.clientY - r.top);
  if (idx === null) { hideProbe(); return; }
  if (probeNode === idx) hideProbe(); else showProbe(idx);
});
window.addEventListener('keydown', ev => { if (ev.key === 'Escape') hideProbe(); });
window.addEventListener('resize', resize);

// --- data -----------------------------------------------------------------

function fmtAge(sec) {
  if (sec < 90) return Math.floor(sec) + 's';
  if (sec < 5400) return Math.floor(sec / 60) + 'm';
  if (sec < 172800) return (sec / 3600).toFixed(1) + 'h';
  return (sec / 86400).toFixed(1) + 'd';
}

function paintState() {
  if (!state) return;
  document.getElementById('ver').textContent = state.version;
  document.getElementById('step').textContent = state.step.toLocaleString();
  const last = state.tail && state.tail.length ? state.tail[state.tail.length - 1] : null;
  document.getElementById('mood').textContent = last ? last.mood : '–';
  document.getElementById('title').textContent = state.current.title;
  document.getElementById('age').textContent =
    fmtAge((Date.now() - Date.parse(state.epoch)) / 1000);
}

async function boot() {
  resize();

  const [g, st] = await Promise.all([
    fetch('/api/graph').then(r => r.json()),
    fetch('/api/state').then(r => r.json()),
  ]);

  // Index the edges once so tension lookups are O(1); the wire format stays a
  // plain [from, to, ten] triple list.
  const byFrom = new Map();
  for (const e of g.edges) {
    const k = e[0];
    let m = byFrom.get(k);
    if (!m) { m = new Map(); byFrom.set(k, m); }
    m.set(e[1], e[2]);
  }
  g.tension = (a, b) => {
    const m = byFrom.get(a);
    if (m && m.has(b)) return m.get(b);
    const rm = byFrom.get(b);
    if (rm && rm.has(a)) return rm.get(a);
    return -1;
  };
  graph = g;
  titleIdx = new Map();
  for (let i = 0; i < g.nodes.length; i++) titleIdx.set(g.nodes[i].title, i);
  visits = new Int32Array(g.nodes.length);
  state = st;

  // Cold start: pull the whole exposure we are allowed to see.
  const p = await fetch('/api/path?since=0&limit=200000').then(r => r.json());
  path = p.nodes;
  nextStep = p.next;
  totalSteps = p.total_steps;
  replayAll();
  paintState();
  requestAnimationFrame(draw);

  // Steady state: ask only for what is new since the last step we drew.
  setInterval(async () => {
    try {
      const np = await fetch('/api/path?since=' + nextStep).then(r => r.json());
      if (np.nodes.length) {
        const base = path.length;
        path = path.concat(np.nodes);
        for (let i = base; i < path.length; i++) inkStep(i);
        nextStep = np.next;
        totalSteps = np.total_steps;
      }
      state = await fetch('/api/state').then(r => r.json());
      paintState();
    } catch (e) {
      /* a network blip is not a reason to stop looking */
    }
  }, 4000);
}

boot().catch(err => {
  document.getElementById('title').textContent = 'could not start: ' + err.message;
});