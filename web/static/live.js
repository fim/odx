// Listen › Live response: play a track from the gateway's music folder through the DEQX's streamer and watch the
// room's transfer function while it plays (POST /api/live, GET /api/live/events). Every profile, bypass or EQ change
// (or the option a comparison plays) gets its own average; any of them can be laid over the live curve
// (GET /api/live/snapshots), and they are stored as measurements when the session ends.

import { $, $$, request, toast, setBlocked } from './ds.js';
import { minus } from './format.js';
import { side as sideOf, aligned, plotSVG, readout, timeline, statusText, focusState, targetOverlay, STATE_COLOURS, PAD } from './plots/live.js';

// The plot is drawn at its real size, so its labels stay legible on a phone.
let W = 960, H = 380;
const TH = 34;

/** Sizes the plot to its box; true if the size changed. */
function fit() {
  const w = Math.round($('.lv-plot').clientWidth) || 960;
  const h = Math.round(Math.min(420, Math.max(240, w * 0.42)));
  if (w === W && h === H) return false;
  W = w; H = h;
  $('#plot').setAttribute('viewBox', `0 0 ${W} ${H}`);
  $('#timeline').setAttribute('viewBox', `0 0 ${W} ${TH}`);
  return true;
}
const SIDE_COLOUR = { L: 'var(--left)', R: 'var(--right)', sum: 'var(--both)', H: '#ECEEF1' };

const ui = {
  view: 'mag', // or 'phase'
  side: 'sum', // with two inputs: L, R or sum (both together: what music measures best, bass above all)
  play: 'both', // what the next session plays: both, L or R
  dir: '',
  track: '',
  // What is measured: 'file', a track of the music folder the gateway plays; 'streamer' (live.html?source=streamer,
  // as the Play page links), whatever a network player is playing to the gateway now.
  source: 'file',
  overlays: new Set(), // state keys laid over the live curve
  pointerX: null,
  verdictKey: '', // the state the verdict is for, when picked ('' follows the one playing)
};
let eqBusy = false; // the EQ switch's write in flight
let session = null; // GET /api/live's session
let snapshots = {}; // key → curves
let snapAt = 0;
let snapKeys = '';
let state = null; // GET /api/state (for a comparison in progress)
let caps = { capture: true, music: true, streamer: true };
let busy = false;
let maxVolume = -30;

// The microphone: one on the gateway's computer (GET /api/capture/devices: {host, devices, device, problem} or
// {error}) records there; one on this device is opened only while a session runs, and streamed to the gateway.
const UMIK = /umik/i;
const MIC_RATE = 48000; // the live measurement's rate: the gateway does not resample
let gwMics = null;
let browserInputs = null; // this device's inputs, known once allowed
let micChoice = null; // {where: 'gateway', name} or {where: 'browser', deviceId, label}
let mic = null; // this device's mic while it streams: {stream, deviceId, ctx, node, ws, id, guard}
// A browser mic's socket closing does not end the session: the gateway waits micGraceSeconds for a page to resume it
// (POST /api/live/mic/resume). lost is the session whose mic this page itself lost, and when; resuming and awayError
// are the resume in progress and what refused the last one.
let lost = null; // {id, at}
let resuming = false;
let awayError = '';
// Which session this browser last streamed a mic to, and from which device: a reloaded page resumes with the same one.
const MIC_KEY = 'odx.live.mic';
function rememberMic(v) {
  try { localStorage.setItem(MIC_KEY, JSON.stringify(v)); } catch { /* storage refused: the resume asks afresh */ }
}
function rememberedMic() {
  try { return JSON.parse(localStorage.getItem(MIC_KEY) || 'null'); } catch { return null; }
}

const esc = (s) => String(s ?? '').replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);
const fmtSize = (b) => (b >= 1e6 ? `${(b / 1e6).toFixed(0)} MB` : `${Math.max(1, Math.round(b / 1e3))} kB`);
const stateColour = (key) => {
  const i = (session?.states || []).findIndex((s) => s.key === key);
  return STATE_COLOURS[(i < 0 ? 0 : i) % STATE_COLOURS.length];
};

// ---- music folder --------------------------------------------------------------------------------------------------

async function openDir(dir) {
  const r = await request('GET', `/api/music?path=${encodeURIComponent(dir)}`);
  const list = $('#music');
  list.textContent = '';
  if (r.error) {
    $('#music-note').hidden = false;
    $('#music-note').textContent = r.error;
    return;
  }
  ui.dir = r.data.dir || '';
  $('#music-note').hidden = true;
  const crumbs = $('#crumbs');
  crumbs.textContent = '';
  const parts = ui.dir ? ui.dir.split('/') : [];
  const top = document.createElement('button');
  top.type = 'button';
  top.textContent = 'Music';
  top.addEventListener('click', () => openDir(''));
  crumbs.append(top);
  parts.forEach((p, i) => {
    const sep = document.createElement('span');
    sep.textContent = '/';
    crumbs.append(sep);
    const b = document.createElement('button');
    b.type = 'button';
    b.textContent = p;
    b.addEventListener('click', () => openDir(parts.slice(0, i + 1).join('/')));
    crumbs.append(b);
  });
  if (!r.data.entries.length) {
    $('#music-note').hidden = false;
    $('#music-note').textContent = 'No audio files here.';
  }
  for (const e of r.data.entries) {
    const li = document.createElement('li');
    const b = document.createElement('button');
    b.type = 'button';
    b.dataset.path = e.path;
    if (e.dir) {
      b.innerHTML = `<span class="dir" aria-hidden="true"></span><span class="name">${esc(e.name)}</span>`;
      b.addEventListener('click', () => openDir(e.path));
    } else {
      b.innerHTML = `<span class="name">${esc(e.name.replace(/\.[^.]+$/, ''))}</span><span class="size">${fmtSize(e.size || 0)}</span>`;
      b.setAttribute('aria-pressed', String(e.path === ui.track));
      b.addEventListener('click', () => { ui.track = e.path; renderStart(); });
    }
    li.append(b);
    list.append(li);
  }
  renderStart();
}

// ---- start / stop --------------------------------------------------------------------------------------------------

function startBlocker() {
  if (busy) return { reason: 'Starting…' };
  if (ui.source === 'streamer') {
    if (state && state.activity) return { reason: `The gateway is busy: ${state.activity.title || state.activity.kind}.`, fix: { label: 'Stop it', writes: 'stream', onClick: () => request('POST', '/api/play/stop', {}) } };
    if (state && !state.streamer) return { reason: 'Nothing is playing to the gateway. Start the music from Roon, AirPlay, Spotify or a UPnP controller first.' };
    if (!micChoice) return { reason: 'Pick the microphone that records.', fix: canRecord() ? { label: 'Use a mic on this device', onClick: allowMic } : undefined };
    if (micChoice.where === 'gateway' && !caps.capture) return { reason: `${gatewayHost()} cannot record: ${caps.captureProblem || 'no ffmpeg'}. Use a mic on this device.` };
    if (micChoice.where === 'browser' && !canRecord()) return { reason: 'Browsers allow the microphone only on a secure page: open this page over https.' };
    if (state && state.blind) return { reason: 'A blind comparison is in progress: end it first.' };
    return null;
  }
  if (!caps.streamer) return { reason: 'The gateway has no streamer configured.' };
  if (state && state.source === 'setup') return { reason: 'Setup mode mutes the streamer.', fix: { label: 'Turn off setup mode', writes: 'measure', onClick: () => request('POST', '/api/setup', { on: false }) } };
  if (state && state.activity) return { reason: `The streamer is busy: ${state.activity.title || state.activity.kind}.`, fix: { label: 'Stop it', writes: 'stream', onClick: () => request('POST', '/api/play/stop', {}) } };
  if (!ui.track) return { reason: 'Pick a track from the music folder.' };
  if (!micChoice) return { reason: 'Pick the microphone that records.', fix: canRecord() ? { label: 'Use a mic on this device', onClick: allowMic } : undefined };
  if (micChoice.where === 'gateway' && !caps.capture) return { reason: `${gatewayHost()} cannot record: ${caps.captureProblem || 'no ffmpeg'}. Use a mic on this device.` };
  if (micChoice.where === 'browser' && !canRecord()) return { reason: 'Browsers allow the microphone only on a secure page: open this page over https.' };
  const v = $('#volume').value.trim();
  if (v !== '' && !(Number(v) <= maxVolume)) return { reason: `The volume ceiling is ${minus(maxVolume)} dB.` };
  if (state && state.blind && !$('#for-compare').checked) return { reason: 'A blind comparison is in progress: measure it, or end it first.' };
  return null;
}

function renderStart() {
  for (const b of $$('#music button[data-path]')) if (b.hasAttribute('aria-pressed')) b.setAttribute('aria-pressed', String(b.dataset.path === ui.track));
  for (const b of $$('[data-play]')) b.setAttribute('aria-checked', String(b.dataset.play === ui.play));
  $('#speakers-note').textContent = ui.play === 'both'
    ? 'Both: stereo as recorded; left and right are told apart where the channels differ. Bass is often the same in both, and is then shown faint per side; "Both" above the graph still reads it.'
    : `${ui.play === 'L' ? 'Left' : 'Right'} only: that speaker plays the track mixed to mono and the other is silent. The cleanest reading of one side.`;
  const cmp = state && state.compare;
  $('#compare-row').hidden = !cmp;
  if (cmp) {
    $('#compare-text').textContent = state.blind ? 'For the blind comparison in progress (options named by label until the reveal)' : 'For the comparison in progress';
    $('#for-compare').disabled = !!state.blind;
    if (state.blind) $('#for-compare').checked = true;
    // The comparison sets the volume: the field is disabled (and not sent), never cleared, so a typed volume is
    // back when the box is unticked.
    $('#volume').disabled = $('#for-compare').checked;
  } else $('#volume').disabled = false;
  if (ui.source === 'streamer') $('#compare-row').hidden = true;
  // The writes a start makes (writes.js): listening to the network player only measures; playing a track is stream
  // too, and a volume for it level.
  const v = $('#volume').value.trim();
  $('#lv-start').dataset.writes = ui.source === 'streamer' ? 'measure' : v !== '' && !$('#volume').disabled ? 'measure stream level' : 'measure stream';
  const block = startBlocker();
  setBlocked($('#lv-start'), $('#start-why'), block && !busy ? block.reason : null, block && block.fix);
  if (busy) $('#lv-start').disabled = true;
}

async function start() {
  if (startBlocker()) return;
  busy = true;
  renderMic();
  renderStart();
  const streamed = ui.source === 'streamer';
  const body = streamed ? { source: 'streamer' } : { path: ui.track, side: ui.play };
  const v = $('#volume').value.trim();
  if (!streamed && v !== '' && !$('#volume').disabled) body.volumeDb = Number(v);
  if ($('#cal').value) body.cal = $('#cal').value;
  if (!streamed && state && state.compare && $('#for-compare').checked) body.compare = state.compare.id;
  const browser = micChoice.where === 'browser';
  if (browser) {
    $('#lv-status').textContent = 'Opening this device\'s microphone…';
    try {
      await openMic(micChoice.deviceId);
    } catch (e) {
      closeMic();
      busy = false;
      const msg = e.name === 'NotAllowedError' ? 'The browser was not allowed to use the microphone. Allow it in the address bar, then try again.' : e.message;
      toast(msg, { key: 'live' });
      render();
      $('#lv-status').textContent = msg;
      return;
    }
    body.mic = 'browser';
    body.device = micChoice.label;
  } else body.device = micChoice.name;
  $('#lv-status').textContent = streamed ? 'Starting the microphone…' : 'Starting the microphone and the music…';
  const r = await request('POST', '/api/live', body);
  busy = false;
  if (r.error) {
    closeMic();
    toast(r.error, { key: 'live' });
    render();
    $('#lv-status').textContent = r.error;
    return;
  }
  if (browser) streamMic(r.data.id, r.data.micToken);
  ui.overlays.clear();
  snapshots = {};
  setSession(r.data);
}

// ---- microphone ----------------------------------------------------------------------------------------------------

const canRecord = () => window.isSecureContext && !!(navigator.mediaDevices && navigator.mediaDevices.getUserMedia);
const gatewayHost = () => (gwMics && gwMics.host) || 'the gateway';
const constraints = (deviceId) => ({
  audio: {
    deviceId: deviceId ? { exact: deviceId } : undefined,
    echoCancellation: false, noiseSuppression: false, autoGainControl: false,
    channelCount: { ideal: 1 },
  },
});

async function loadGatewayMics() {
  const r = await request('GET', '/api/capture/devices');
  gwMics = r.error ? { error: r.error } : r.data;
  // A measurement mic on the gateway's computer is the default until one is picked; a pick that is gone is dropped.
  const names = (gwMics.devices || []).map((d) => d.name);
  if (micChoice && micChoice.where === 'gateway' && !names.includes(micChoice.name)) micChoice = null;
  if (!micChoice && gwMics.device) micChoice = { where: 'gateway', name: gwMics.device.name };
}

/** Asks for this device's microphones (labels exist only after permission) and picks the UMIK, else the default. */
async function allowMic() {
  if (!canRecord()) { toast('Browsers allow the microphone only on a secure page: open this page over https.', { key: 'live' }); return; }
  try {
    const stream = await navigator.mediaDevices.getUserMedia(constraints(undefined));
    const settings = (stream.getAudioTracks()[0]?.getSettings?.()) || {};
    for (const t of stream.getTracks()) t.stop(); // asked for permission and names only: opened again to measure
    const all = await navigator.mediaDevices.enumerateDevices();
    browserInputs = all.filter((d) => d.kind === 'audioinput');
    const pick = browserInputs.find((d) => UMIK.test(d.label)) || browserInputs.find((d) => d.deviceId === settings.deviceId) || browserInputs[0];
    if (pick) micChoice = { where: 'browser', deviceId: pick.deviceId, label: pick.label || 'Microphone' };
  } catch (e) {
    toast(e.name === 'NotAllowedError' ? 'The browser was not allowed to use the microphone. Allow it in the address bar, then try again.' : `Microphone: ${e.message}`, { key: 'live' });
  }
  renderMic();
  renderStart();
}

function pickMic() {
  const v = $('#mic').value;
  if (v === 'br:') { allowMic(); return; }
  if (v.startsWith('br:')) {
    const d = (browserInputs || []).find((x) => x.deviceId === v.slice(3));
    micChoice = { where: 'browser', deviceId: v.slice(3), label: (d && d.label) || 'Microphone' };
  } else if (v.startsWith('gw:')) micChoice = { where: 'gateway', name: v.slice(3) };
  else micChoice = null;
  renderMic();
  renderStart();
}

/** The Microphone list: this device's inputs (or the way to allow them), then the gateway computer's. */
function renderMic() {
  const sel = $('#mic');
  const want = !micChoice ? '' : micChoice.where === 'gateway' ? `gw:${micChoice.name}` : `br:${micChoice.deviceId}`;
  const key = JSON.stringify([gwMics, browserInputs && browserInputs.map((d) => [d.deviceId, d.label]), !!micChoice, canRecord()]);
  if (sel.dataset.key !== key) {
    sel.dataset.key = key;
    sel.textContent = '';
    if (!micChoice) sel.append(new Option('Pick a microphone', ''));
    const here = document.createElement('optgroup');
    here.label = 'On this device';
    if (browserInputs) for (const d of browserInputs) here.append(new Option(d.label || 'Microphone', `br:${d.deviceId}`));
    else if (canRecord()) here.append(new Option('Allow this device\'s microphones…', 'br:'));
    else here.append(Object.assign(new Option('Needs the secure (https) page', 'none'), { disabled: true }));
    const gw = document.createElement('optgroup');
    gw.label = `On ${gatewayHost()} (the gateway)`;
    for (const d of (gwMics && gwMics.devices) || []) gw.append(new Option(d.name, `gw:${d.name}`));
    if (!gw.children.length) gw.append(Object.assign(new Option(gwMics && gwMics.error ? 'Cannot record there' : 'No inputs', 'none'), { disabled: true }));
    sel.append(here, gw);
  }
  sel.value = want; // also undoes a pick that did not take ("Allow…" refused)
  sel.disabled = busy || !!(session && session.running);
  const t = $('#mic-where');
  if (micChoice && micChoice.where === 'gateway') t.textContent = `Records on ${gatewayHost()}: ${micChoice.name}.`;
  else if (micChoice) t.textContent = `Records in this browser: ${micChoice.label}. It streams to the gateway while the music plays: keep this page open. If it is closed or reloaded, the measurement waits two minutes for the microphone to resume.`;
  else if (!gwMics) t.textContent = 'Looking for microphones…';
  else if (gwMics.error) t.textContent = `${gatewayHost()} cannot record (${gwMics.error}). Use a mic on this device.`;
  else t.textContent = `No measurement mic found on ${gatewayHost()}. Pick one, or use a mic on this device.`;
}

/**
 * Opens this device's mic for a session at the live measurement's 48 kHz: the browser resamples the device to the
 * AudioContext's rate, or refuses to (then this throws, before anything starts on the gateway).
 */
async function openMic(deviceId) {
  closeMic();
  const cannot = () => new Error(`This browser cannot record at 48 kHz, which the live measurement needs. Use the microphone on ${gatewayHost()}, or another browser.`);
  mic = { stream: await navigator.mediaDevices.getUserMedia(constraints(deviceId)), deviceId };
  try {
    mic.ctx = new AudioContext({ sampleRate: MIC_RATE });
  } catch {
    throw cannot();
  }
  if (mic.ctx.sampleRate !== MIC_RATE) throw cannot();
  await mic.ctx.audioWorklet.addModule('record-worklet.js');
  mic.node = new AudioWorkletNode(mic.ctx, 'odx-recorder', { numberOfInputs: 1, numberOfOutputs: 1, channelCount: 1, channelCountMode: 'explicit' });
  let src;
  try {
    src = mic.ctx.createMediaStreamSource(mic.stream);
  } catch {
    throw cannot(); // Firefox will not connect a device running at another rate
  }
  const silent = mic.ctx.createGain();
  silent.gain.value = 0;
  src.connect(mic.node).connect(silent).connect(mic.ctx.destination);
  if (mic.ctx.state === 'suspended') await mic.ctx.resume();
}

/** Streams the open mic to session id's socket (GET /api/live/mic): the worklet's blocks, as they come. */
function streamMic(id, token) {
  const m = mic;
  if (!m) return;
  m.id = id;
  const ws = new WebSocket(`${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}/api/live/mic?token=${encodeURIComponent(token)}`);
  ws.binaryType = 'arraybuffer';
  m.ws = ws;
  rememberMic({ session: id, deviceId: m.deviceId });
  // Leaving the page takes the microphone away from the measurement: the browser asks first. (It still waits for a
  // resume; a phone locking asks nothing, and is what the wait is for.)
  m.guard = (e) => { e.preventDefault(); e.returnValue = ''; };
  window.addEventListener('beforeunload', m.guard);
  // Float32Array is in the platform's byte order: little-endian on every machine a browser runs on.
  m.node.port.onmessage = (e) => { if (e.data.type === 'data' && ws.readyState === WebSocket.OPEN) ws.send(e.data.samples.buffer); };
  ws.onopen = () => m.node.port.postMessage('start');
  ws.onclose = (e) => {
    if (mic !== m) return; // closed by this page
    closeMic();
    // The gateway keeps the session and waits for the microphone; until its next push says so, this page knows.
    if (e.code !== 1000 && session && session.id === id && session.running) lost = { id, at: Date.now() };
    render();
  };
}

function closeMic() {
  const m = mic;
  mic = null;
  if (!m) return;
  if (m.guard) window.removeEventListener('beforeunload', m.guard);
  if (m.ws && m.ws.readyState <= WebSocket.OPEN) m.ws.close(1000);
  if (m.stream) for (const t of m.stream.getTracks()) t.stop();
  if (m.ctx) m.ctx.close().catch(() => {});
}

/**
 * What the status area says about a running session's browser mic when this page is not streaming it: away (the
 * gateway waits for it, and this page can resume it), or on another page (nothing to offer: that page measures).
 * Null while this page streams it, or the session records elsewhere.
 */
function awayState() {
  const s = session;
  if (!s || !s.running || s.mic !== 'browser' || busy) return null;
  if (mic && mic.id === s.id) return null;
  const mine = (lost && lost.id === s.id) || rememberedMic()?.session === s.id;
  const lostHere = lost && lost.id === s.id;
  if (s.micAway || lostHere) {
    const from = s.micAway ? Date.parse(s.micAway) : lost.at;
    const left = Math.max(0, Math.round((from + (s.micGraceSeconds || 120) * 1000 - Date.now()) / 1000));
    const what = lostHere ? 'This device\'s microphone lost its connection to the gateway' : mine ? 'This device\'s microphone is away' : 'The microphone is away';
    return { resume: true, text: awayError || `${what}: the measurement waits ${left} s for it.` };
  }
  return { resume: false, text: mine ? 'The measurement\'s microphone is on another page.' : 'The measurement\'s microphone is on another page or device.' };
}

function renderAway() {
  const a = awayState();
  $('#mic-away').hidden = !a;
  if (!a) return;
  $('#mic-away-text').textContent = resuming ? 'Opening this device\'s microphone…' : a.text;
  $('#mic-resume').hidden = !a.resume;
  $('#mic-resume').disabled = resuming;
}

/**
 * Resumes the running session with this device's mic: the same device as before when this browser remembers it (else
 * the UMIK, as when allowing), opened first because the browser lets a page open it only on a click; then a fresh
 * token, and the samples go on into the same recording.
 */
async function resumeMic() {
  if (!session || resuming) return;
  resuming = true;
  awayError = '';
  renderAway();
  try {
    let deviceId = micChoice && micChoice.where === 'browser' ? micChoice.deviceId : rememberedMic()?.deviceId;
    if (!deviceId) {
      await allowMic();
      if (!micChoice || micChoice.where !== 'browser') throw new Error('This device\'s microphone could not be opened.');
      deviceId = micChoice.deviceId;
    }
    await openMic(deviceId);
  } catch (e) {
    closeMic();
    resuming = false;
    awayError = e.name === 'NotAllowedError' ? 'The browser was not allowed to use the microphone. Allow it in the address bar, then try again.' : e.message;
    renderAway();
    return;
  }
  const r = await request('POST', '/api/live/mic/resume', {});
  resuming = false;
  if (r.error) {
    closeMic();
    awayError = r.error;
    toast(r.error, { key: 'live' });
    renderAway();
    return;
  }
  lost = null;
  streamMic(r.data.id, r.data.micToken);
  setSession(r.data);
}

async function stop() {
  $('#lv-stop').disabled = true;
  $('#lv-status').textContent = 'Storing what was measured and putting the unit back…';
  const r = await request('POST', '/api/live/stop', {});
  $('#lv-stop').disabled = false;
  if (r.error) { toast(r.error, { key: 'live' }); return; }
  if (r.data.session) setSession(r.data.session);
  const n = r.data.session?.stored?.length || 0;
  toast(n ? `Stored ${n === 1 ? 'one measurement' : `${n} measurements`}. The unit is back on its input.` : 'Stopped. Nothing had enough music to store.', { key: 'live' });
}

// ---- session -------------------------------------------------------------------------------------------------------

function setSession(s) {
  const was = session;
  session = s;
  if (mic && mic.id && (!s || s.id !== mic.id || !s.running)) closeMic(); // its session ended
  if (!s || !s.running || (was && was.id !== s.id)) { lost = null; awayError = ''; }
  if (s && (!was || was.id !== s.id)) {
    // A new session: both sides start on the left; an ended one shows every state laid over each other.
    ui.side = s.inputs === 2 ? 'sum' : 'H';
    ui.overlays.clear();
    ui.verdictKey = '';
  }
  if (s && !s.running) for (const st of s.states || []) if (!was || was.running || !was.states?.some((x) => x.key === st.key)) ui.overlays.add(st.key);
  if (s && s.running && was && was.current !== s.current && was.current) ui.overlays.add(was.current); // the state just left stays visible
  render();
  maybeLoadSnapshots();
}

async function maybeLoadSnapshots(force = false) {
  if (!session || !ui.overlays.size) return;
  const keys = [...ui.overlays].sort().join('|');
  const fresh = Date.now() - snapAt < (session.running ? 5000 : 3.6e6);
  if (!force && fresh && keys === snapKeys) return;
  snapAt = Date.now();
  snapKeys = keys;
  const r = await request('GET', '/api/live/snapshots');
  if (r.error) return;
  snapshots = {};
  for (const st of r.data.states || []) if (st.curves) snapshots[st.key] = st.curves;
  draw();
}

// ---- drawing -------------------------------------------------------------------------------------------------------

function curveName() { return session && session.inputs === 2 ? ui.side : 'H'; }

function model() {
  const curves = [];
  const want = curveName();
  for (const key of ui.overlays) {
    const c = sideOf(snapshots[key], want);
    if (!c) continue;
    const st = session.states.find((x) => x.key === key);
    curves.push({ ...($('#align').checked ? aligned(c) : c), role: 'state', colour: stateColour(key), name: st ? st.label : key });
  }
  if (session && session.running) {
    const c = sideOf(session.live, want);
    if (c && c.db.some((d) => d > -119)) curves.push({ ...($('#align').checked ? aligned(c) : c), role: 'live', colour: SIDE_COLOUR[want] || SIDE_COLOUR.H, name: 'Now' });
  }
  // The verdict's target and its tolerance band, on both speakers together (or the one that played).
  const target = curves.length ? targetOverlay(focusVerdict(), want, $('#align').checked, curves[0].hz) : null;
  return { curves, phase: ui.view === 'phase', target };
}

/** The verdict of the state the panel is about, or null. */
function focusVerdict() {
  const key = focusState(session, ui.verdictKey);
  const st = key && session.states.find((s) => s.key === key);
  return st ? st.verdict : null;
}

function draw() {
  const m = model();
  const svg = $('#plot');
  if (!m.curves.length) {
    svg.innerHTML = plotSVG({ curves: [], phase: m.phase }, W, H).svg;
    $('#plot-empty').hidden = false;
    $('#plot-empty').textContent = !session ? 'The response appears here a few seconds after the music starts.'
      : session.running ? 'Listening for the music in the recording…' : 'Pick a state on the right to see its response.';
  } else {
    $('#plot-empty').hidden = true;
    svg.innerHTML = plotSVG(m, W, H).svg + (ui.pointerX !== null ? `<line class="cursor" x1="${ui.pointerX}" x2="${ui.pointerX}" y1="${PAD.t}" y2="${H - PAD.b}"/>` : '');
  }
  svg.setAttribute('aria-label', `Transfer function, ${m.phase ? 'phase' : 'level'} against frequency: ${m.curves.map((c) => c.name).join(', ') || 'nothing yet'}`);
  drawReadout(m);
  drawTimeline();
}

function drawReadout(m) {
  const out = $('#lv-readout');
  if (ui.pointerX === null || !m.curves.length) { out.innerHTML = ''; return; }
  const r = readout(m, W, ui.pointerX);
  if (!r) { out.innerHTML = ''; return; }
  const f = r.hz >= 1000 ? `${(r.hz / 1000).toFixed(2)} kHz` : `${Math.round(r.hz)} Hz`;
  out.innerHTML = `<b>${f}</b>` + r.rows.map((x) => `<i style="background:${esc(x.colour)}"></i>${esc(x.text)}${x.trusted ? '' : ' (low coherence)'}`).join('');
}

function drawTimeline() {
  const svg = $('#timeline');
  if (!session) { svg.innerHTML = ''; return; }
  const t = timeline(session.events, session.status?.captured || 0);
  const x = (s) => PAD.l + (s / t.end) * (W - PAD.l - PAD.r);
  const parts = t.segs.map((s) => {
    const on = !s.key || ui.overlays.has(s.key) || s.key === session.current;
    const fill = s.key ? stateColour(s.key) : 'var(--line)';
    return `<rect class="seg-bar${on ? '' : ' off'}" x="${x(s.from).toFixed(1)}" y="6" width="${Math.max(1, x(s.to) - x(s.from) - 1).toFixed(1)}" height="12" rx="3" fill="${fill}"><title>${esc(s.label || 'switching')}</title></rect>`;
  });
  for (const mk of t.marks) parts.push(`<line class="vol" x1="${x(mk.at).toFixed(1)}" x2="${x(mk.at).toFixed(1)}" y1="2" y2="22"><title>${esc(minus(mk.label))}</title></line>`);
  if (session.running) parts.push(`<line class="now" x1="${x(t.end).toFixed(1)}" x2="${x(t.end).toFixed(1)}" y1="2" y2="22"/>`);
  parts.push(`<text x="${PAD.l}" y="32">0 s</text><text x="${W - PAD.r}" y="32" text-anchor="end">${Math.round(t.end)} s</text>`);
  svg.innerHTML = parts.join('');
}

/**
 * The state list, updated in place: rows are keyed by state, so a push from the gateway (every second while a session
 * runs) changes their text and never rebuilds them, and a focused swatch or a click in progress survives it.
 */
function renderStates() {
  const list = $('#states');
  const states = session?.states || [];
  $('#states-empty').hidden = states.length > 0;
  const rows = new Map([...list.children].map((li) => [li.dataset.key, li]));
  states.forEach((st, i) => {
    let li = rows.get(st.key);
    if (!li) li = stateRow(st.key);
    rows.delete(st.key);
    li.dataset.current = String(!!st.current && !!session.running);
    const b = li.querySelector('.overlay');
    b.style.setProperty('--swatch', stateColour(st.key));
    b.setAttribute('aria-pressed', String(ui.overlays.has(st.key)));
    b.setAttribute('aria-label', `Show ${st.label}`);
    li.querySelector('.label').textContent = st.label;
    li.querySelector('.secs').textContent = `${Math.round(st.seconds)} s`;
    const meta = [];
    if (st.current && session.running) meta.push('playing now');
    if (st.measurements?.length) meta.push(st.measurements.map((id) => `<a href="library.html?id=${encodeURIComponent(id)}">${esc(id)}</a>`).join(', '));
    else if (!session.running && st.seconds < (session.minStoreSeconds ?? 10)) meta.push('too short to store');
    const m = li.querySelector('.meta');
    const html = meta.join(' · ');
    if (m.innerHTML !== html) m.innerHTML = html; // links rewritten only when they change
    m.hidden = !meta.length;
    if (list.children[i] !== li) list.insertBefore(li, list.children[i] || null); // only a new or moved row moves
  });
  for (const li of rows.values()) li.remove(); // states gone (a new session)
}

/** One state's row, its swatch toggling the overlay of the state it is keyed by. */
function stateRow(key) {
  const li = document.createElement('li');
  li.dataset.key = key;
  const b = document.createElement('button');
  b.type = 'button';
  b.className = 'overlay';
  b.addEventListener('click', () => {
    if (ui.overlays.has(key)) ui.overlays.delete(key); else ui.overlays.add(key);
    renderStates();
    draw();
    maybeLoadSnapshots();
  });
  const label = document.createElement('span');
  label.className = 'label';
  const secs = document.createElement('span');
  secs.className = 'secs';
  const meta = document.createElement('span');
  meta.className = 'meta';
  li.append(b, label, secs, meta);
  return li;
}

// ---- verdict -------------------------------------------------------------------------------------------------------

const QUALITY = { good: ['Good', 'ok'], fair: ['Fair', 'warn'], poor: ['Poor', 'bad'], wait: ['Measuring', 'muted'] };
const EFFECT = { ok: ['Did it', 'ok'], partly: ['Partly', 'warn'], off: ['Did not', 'bad'], unread: ['Did not read', 'muted'], measured: ['Measured', 'muted'] };
const BAND = { ok: 'Did it', partly: 'Partly', off: 'Did not', unread: 'Did not read' };
const CURVE_WORD = { sum: 'Both', L: 'Left', R: 'Right', H: 'The speaker' };
const fmtHz = (f) => (f >= 1000 ? `${+(f / 1000).toFixed(f >= 10000 ? 0 : 1)} kHz` : `${Math.round(f)} Hz`);
const signed = (v) => minus(`${v >= 0 ? '+' : ''}${v.toFixed(1)}`);

function badge(el, [text, kind]) {
  el.textContent = text;
  el.className = `badge ${kind}`;
}

/** The verdict panel: the focused state's quality and target check on the curve shown, and the effects between states. */
function renderVerdict() {
  const s = session;
  const key = focusState(s, ui.verdictKey);
  const card = $('#verdict');
  card.hidden = !key;
  if (!key) return;
  const withVerdict = s.states.filter((x) => x.verdict);
  const sel = $('#verdict-state');
  const opts = JSON.stringify(withVerdict.map((x) => [x.key, x.label]));
  if (sel.dataset.opts !== opts) {
    sel.dataset.opts = opts;
    sel.textContent = '';
    for (const x of withVerdict) sel.append(new Option(x.label, x.key));
  }
  sel.value = key;
  $('#verdict-state-row').hidden = withVerdict.length < 2;
  const st = s.states.find((x) => x.key === key);
  const v = st.verdict;
  const name = curveName();
  const minSecs = s.minStoreSeconds ?? 10;

  // Measurement quality.
  const q = v.quality;
  badge($('#vq-grade'), QUALITY[q.grade] || ['?', 'muted']);
  $('#vq-summary').textContent = q.summary;
  $('#vq-music').textContent = q.enough ? `${Math.round(q.seconds)} s of music` : `${Math.round(q.seconds)} s of music, of the ${minSecs} s a verdict needs`;
  const r = q.ranges && q.ranges[name];
  $('#vq-range').textContent = !r || !r.toHz ? `${CURVE_WORD[name]}: nowhere yet` : `${CURVE_WORD[name]}: ${fmtHz(r.fromHz)} to ${fmtHz(r.toHz)}, ${r.trustedPct}% trusted`;
  $('#vq-lock').textContent = s.lock ? s.lock.summary : '';
  $('#vq-notes').textContent = (q.notes || []).join(' ');
  $('#vq-notes').hidden = !(q.notes || []).length;

  // Against the target, on the curve shown.
  const chk = v.checks && v.checks[name];
  if (chk) {
    badge($('#vt-grade'), chk.needsSweep ? ['Needs a sweep', 'muted'] : chk.pass === true ? ['Pass', 'ok'] : chk.pass === false ? ['Fail', 'bad'] : ['Not judged', 'muted']);
    $('#vt-summary').textContent = chk.summary;
    $('#vt-worst-row').hidden = !chk.read;
    $('#vt-worst').textContent = chk.read ? `${signed(chk.worstDb)} dB at ${fmtHz(chk.worstHz)}; RMS ${chk.rmsDb.toFixed(1)} dB` : '';
  } else {
    badge($('#vt-grade'), ['Not judged', 'muted']);
    $('#vt-summary').textContent = 'No check for this curve.';
    $('#vt-worst-row').hidden = true;
  }
  const t = v.target;
  $('#vt-target').innerHTML = t ? `<b>${esc(t.name)}</b>: ${esc(t.why)}` : '';
  $('#vt-sweep').textContent = chk && chk.needsSweep ? 'Validate each side with a sweep' : 'Validate with a sweep';

  // What the EQ does.
  const effects = s.effects || [];
  $('#ve-min').textContent = String(minSecs);
  $('#ve-empty').hidden = effects.length > 0;
  const html = effects.map((e) => {
    const [text, kind] = EFFECT[e.grade] || ['?', 'muted'];
    const rows = (e.bands || []).map((b) => `<tr><td>${fmtHz(b.hz)}</td><td>${signed(b.designedDb)}</td><td>${b.measuredDb == null ? '—' : signed(b.measuredDb)}</td><td data-v="${b.verdict}">${BAND[b.verdict] || b.verdict}</td></tr>`).join('');
    return `<div class="lv-effect"><p class="pair"><span>${esc(e.fromLabel)} → ${esc(e.toLabel)}</span><span class="badge ${kind}">${text}</span></p>`
      + `<p class="lv-answer">${esc(e.summary)}</p>`
      + (rows ? `<table><thead><tr><th>Band</th><th>Designed</th><th>Measured</th><th>Did it?</th></tr></thead><tbody>${rows}</tbody></table>` : '')
      + '</div>';
  }).join('');
  if ($('#ve-list').innerHTML !== html) $('#ve-list').innerHTML = html;
  renderEQSwitch();
}

/** The EQ switch (the unit's own: POST /api/peq/off and /on), offered while the session runs outside a blind test. */
function renderEQSwitch() {
  const b = $('#ve-eq');
  const canOn = state && state.peqOff;
  const canOff = state && !state.peqOff && (state.peq || []).length > 0;
  b.hidden = !(session && session.running && state && !state.blind && (canOn || canOff));
  b.textContent = canOn ? 'Switch the EQ back on' : 'Switch the EQ off';
  b.disabled = eqBusy;
}

async function switchEQ() {
  if (eqBusy || !state) return;
  eqBusy = true;
  renderEQSwitch();
  const r = await request('POST', state.peqOff ? '/api/peq/on' : '/api/peq/off', {});
  eqBusy = false;
  if (r.error) toast(r.error, { key: 'live' });
  await refreshState();
}

function render() {
  const s = session;
  const running = !!(s && s.running);
  $('#lv-status').textContent = statusText(s);
  $('#lv-status').dataset.locked = String(running && !!s.status?.locked);
  $('#lv-stop').hidden = !running;
  $('#start-card').hidden = running;
  $('#side-seg').hidden = !(s && s.inputs === 2);
  for (const b of $$('#side-seg [data-side]')) b.setAttribute('aria-checked', String(b.dataset.side === ui.side));
  for (const b of $$('[data-view]')) b.setAttribute('aria-checked', String(b.dataset.view === ui.view));
  renderStates();
  renderMic();
  renderStart();
  renderAway();
  renderVerdict();
  draw();
}

// ---- wiring --------------------------------------------------------------------------------------------------------

function follow() {
  const es = new EventSource('/api/live/events');
  es.addEventListener('live', (ev) => {
    const d = JSON.parse(ev.data);
    if (d.session) setSession(d.session);
  });
}

async function refreshState() {
  const r = await request('GET', '/api/state');
  if (!r.error) {
    state = r.data;
    maxVolume = state.maxVolumeDb ?? maxVolume;
  }
  renderStart();
  renderEQSwitch();
}

async function loadCals() {
  const r = await request('GET', '/api/mic/cal');
  const cals = r.error ? [] : r.data.cals || [];
  for (const c of cals) $('#cal').append(new Option(`${c.serial || c.name} ${c.angle}°`, c.id));
  const ninety = cals.find((c) => c.angle === 90); // at the seat the mic points at the ceiling
  if (ninety) $('#cal').value = ninety.id;
}

function wire() {
  $('#lv-start').addEventListener('click', start);
  $('#lv-stop').addEventListener('click', stop);
  $('#mic').addEventListener('change', pickMic);
  $('#mic-resume').addEventListener('click', resumeMic);
  setInterval(renderAway, 1000); // the wait's countdown
  for (const b of $$('[data-play]')) b.addEventListener('click', () => { ui.play = b.dataset.play; renderStart(); });
  for (const b of $$('#side-seg [data-side]')) b.addEventListener('click', () => { ui.side = b.dataset.side; render(); });
  for (const b of $$('[data-view]')) b.addEventListener('click', () => { ui.view = b.dataset.view; render(); });
  $('#align').addEventListener('change', draw);
  $('#verdict-state').addEventListener('change', (e) => { ui.verdictKey = e.target.value; renderVerdict(); draw(); });
  $('#ve-eq').addEventListener('click', switchEQ);
  $('#volume').addEventListener('input', renderStart);
  $('#for-compare').addEventListener('change', renderStart);
  const svg = $('#plot');
  const at = (ev) => {
    const r = svg.getBoundingClientRect();
    return ((ev.clientX - r.left) / r.width) * W;
  };
  svg.addEventListener('pointermove', (ev) => { ui.pointerX = at(ev); draw(); });
  svg.addEventListener('pointerleave', () => { ui.pointerX = null; draw(); });
  new ResizeObserver(() => { if (fit()) draw(); }).observe($('.lv-plot'));
  setInterval(() => { if (session?.running) maybeLoadSnapshots(); }, 5000);
  setInterval(refreshState, 5000);
}

async function init() {
  fit();
  wire();
  const [live] = await Promise.all([request('GET', '/api/live'), refreshState(), loadCals(), loadGatewayMics()]);
  if (!live.error) {
    caps = live.data;
    if (live.data.session) setSession(live.data.session);
  }
  const q = new URLSearchParams(location.search);
  const want = q.get('path') || '';
  if (q.get('source') === 'streamer') {
    // The reference is what plays through the gateway: no track to pick, no side, no volume.
    ui.source = 'streamer';
    for (const el of $$('[data-file-only]')) el.hidden = true;
    $('#stream-note').hidden = false;
    $('#start-h').textContent = 'Measure what is playing';
    $('#lv-start').textContent = 'Measure';
    if (!session) $('#lv-status').textContent = 'Start: the room is measured from the music playing to the gateway.';
  } else {
    if (want) ui.track = want;
    await openDir(want.includes('/') ? want.slice(0, want.lastIndexOf('/')) : '');
  }
  if (q.get('side') === 'L' || q.get('side') === 'R') ui.play = q.get('side');
  render();
  follow();
  document.body.dataset.ready = '1';
}

init();

