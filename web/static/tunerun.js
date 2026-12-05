// Tune's run view, shared by Auto and Manual: the room from above (the two speakers, the chair, the head and, for a
// seat session, the mic positions around it) with the side that is playing lit and the other dimmed, a line saying
// what plays now, and a log of what happened. It draws tuneflow.js's progress events and the Manual takes' own.

const svgNS = 'http://www.w3.org/2000/svg';
export function svgEl(name, attrs = {}, text) {
  const e = document.createElementNS(svgNS, name);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  if (text !== undefined) e.textContent = text;
  return e;
}

// Where the mic goes for each seat position, relative to the centre of the head: x right, y back, z up, cm.
export const POSITIONS = [
  { label: 'Centre, ear height', x: 0, y: 0, z: 0 },
  { label: '30 cm left', x: -30, y: 0, z: 0 },
  { label: '30 cm right', x: 30, y: 0, z: 0 },
  { label: '30 cm forward', x: 0, y: -30, z: 0 },
  { label: '30 cm back', x: 0, y: 30, z: 0 },
  { label: '15 cm higher', x: 0, y: 0, z: 15 },
  { label: '15 cm lower', x: 0, y: 0, z: -15 },
  { label: '20 cm left and 20 cm forward', x: -20, y: -20, z: 0 },
  { label: '20 cm right and 20 cm back', x: 20, y: 20, z: 0 },
];

/**
 * Draws the room into svg (viewBox 0 0 320 300). steps: the seat positions as [{state}] (none: no positions, one mic
 * at the head); cur: the current position's index; playing: 'L', 'R' or ''.
 */
export function drawRoom(svg, { steps = [], cur = -1, playing = '', micAt = '' } = {}) {
  svg.textContent = '';
  svg.dataset.playing = playing;
  const cx = 130, cy = 175, k = 2;
  const g = svgEl('g', { class: 'room' });
  for (const [x, name, cls] of [[60, 'L', 'l'], [200, 'R', 'r']]) {
    const state = !playing ? '' : playing === name ? ' playing' : ' idle';
    g.append(svgEl('line', { class: `axis ${cls}${state}`, x1: x, y1: 34, x2: cx, y2: cy }));
    if (playing === name) {
      // Three arcs leaving the speaker towards the seat; they pulse unless motion is reduced (measure.css).
      const ang = Math.atan2(cy - 34, cx - x);
      for (let i = 1; i <= 3; i++) {
        const r = 14 + i * 12, a0 = ang - 0.35, a1 = ang + 0.35;
        const p = (a) => `${(x + r * Math.cos(a)).toFixed(1)},${(22 + r * Math.sin(a)).toFixed(1)}`;
        g.append(svgEl('path', { class: `wave ${cls} w${i}`, d: `M${p(a0)} A${r},${r} 0 0 1 ${p(a1)}` }));
      }
    }
    g.append(svgEl('rect', { class: `speaker ${cls}${state}`, x: x - 18, y: 10, width: 36, height: 24, rx: 4 }));
    g.append(svgEl('text', { class: `speaker-name ${cls}${state}`, x, y: 27, 'text-anchor': 'middle' }, name));
  }
  g.append(svgEl('rect', { class: 'seat', x: cx - 40, y: cy - 46, width: 80, height: 64, rx: 10 }));
  g.append(svgEl('rect', { class: 'seat', x: cx - 46, y: cy + 18, width: 92, height: 18, rx: 6 }));
  g.append(svgEl('circle', { class: 'head', cx, cy, r: 13 }));
  svg.append(g);
  if (micAt === 'L' || micAt === 'R') {
    // A speaker measured at 1 m: the mic on its axis in front of it, a dashed metre back to the baffle.
    const x = micAt === 'L' ? 60 : 200;
    g.append(svgEl('line', { class: 'metre', x1: x, y1: 36, x2: x, y2: 76 }));
    g.append(svgEl('text', { class: 'strip-name', x: x + 8, y: 60 }, '1 m'));
    svg.append(svgEl('circle', { class: `mic at ${micAt === 'L' ? 'l' : 'r'}`, cx: x, cy: 82, r: 6, 'data-at': micAt }));
    return;
  }
  if (!steps.length) {
    svg.append(svgEl('circle', { class: 'mic', cx, cy, r: 5, 'data-at': 'seat' }));
    return;
  }
  const sx = 286;
  g.append(svgEl('line', { class: 'axis', x1: sx, y1: cy - 52, x2: sx, y2: cy + 52 }));
  g.append(svgEl('line', { class: 'axis', x1: sx - 8, y1: cy, x2: sx + 8, y2: cy }));
  g.append(svgEl('text', { class: 'strip-name', x: sx, y: cy + 84, 'text-anchor': 'middle' }, 'height'));
  steps.forEach((s, i) => {
    const p = POSITIONS[i];
    const [x, y] = p.z ? [sx, cy - p.z * k * 1.8] : [cx + p.x * k, cy + p.y * k];
    const state = i === cur ? 'current' : s.state;
    const dot = svgEl('g', { class: `pos ${state}` });
    dot.append(svgEl('title', {}, `${i + 1}: ${p.label}`));
    dot.append(svgEl('circle', { cx: x, cy: y, r: 11 }));
    dot.append(svgEl('text', { x, y: y + 4, 'text-anchor': 'middle' }, String(i + 1)));
    svg.append(dot);
  });
}

const sideWord = (s) => (s === 'L' ? 'left' : 'right');

/**
 * The run view's state: the drawing (redrawn with the latest plan and the side playing), the "now" line and the log.
 * els: {svg, now, log}.
 */
export class RunView {
  constructor(els) {
    this.els = els;
    this.plan = { steps: [], cur: -1 };
    this.playing = '';
    this.phases = new Map(); // phase id → its log entry
    this.current = null; // the phase entry sweeps go under
  }

  reset() {
    this.els.log.textContent = '';
    this.phases.clear();
    this.current = null;
    this.setNow('');
    this.setPlaying('');
  }

  /** The seat plan to draw: {steps, cur}. */
  setPlan(plan) {
    // Redrawn only when it changes: the page renders every second, and a redraw would restart the pulse.
    const key = JSON.stringify(plan);
    if (key === this.planKey) return;
    this.planKey = key;
    this.plan = plan;
    this.draw();
  }

  draw() { drawRoom(this.els.svg, { ...this.plan, playing: this.playing }); }

  setPlaying(side) {
    if (side === this.playing) return;
    this.playing = side;
    this.draw();
  }

  setNow(text) { this.els.now.textContent = text; }

  entry(text, state) {
    const li = document.createElement('li');
    li.dataset.state = state;
    li.textContent = text;
    this.els.log.append(li);
    li.scrollIntoView?.({ block: 'nearest' });
    return li;
  }

  /** One progress event (tuneflow.js's shape). */
  handle(ev) {
    switch (ev.kind) {
      case 'phase': {
        if (this.current && this.current.dataset.state === 'run') this.current.dataset.state = 'done';
        this.current = this.entry(ev.text, 'run');
        this.phases.set(ev.id, this.current);
        this.setNow(ev.text);
        break;
      }
      case 'phase-done': case 'phase-fail': {
        const li = this.phases.get(ev.id);
        if (li) { li.dataset.state = ev.kind === 'phase-done' ? 'done' : 'fail'; li.textContent = ev.text; }
        break;
      }
      case 'sweep':
        this.setPlaying(ev.side);
        this.entry(ev.text, 'sweep');
        this.setNow(`Playing the ${sideWord(ev.side)} speaker · ${ev.text}`);
        break;
      case 'idle':
        this.setPlaying('');
        if (this.current && this.current.dataset.state === 'run') this.setNow(this.current.textContent);
        break;
      case 'note':
        this.entry(ev.text, 'note');
        break;
      case 'end':
        if (this.current && this.current.dataset.state === 'run') this.current.dataset.state = ev.ok ? 'done' : 'fail';
        this.setPlaying('');
        this.setNow(''); // the page's status line says how it ended
        if (ev.text) this.entry(ev.text, ev.ok ? 'end' : 'fail');
        break;
      default:
    }
  }
}
