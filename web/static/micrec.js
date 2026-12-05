// The microphone, shared by Tune's Measure wizard and Validate: which microphones there are (this device's, after
// permission, and the gateway computer's, GET /api/capture/devices), the one picked, and recording on this device
// while the gateway plays the sweep on the DEQX's streamer. A mic on the gateway's computer records by itself
// (POST /api/measure/auto, tuneflow.js gatewayTake); a mic here records through record-worklet.js and is analysed by
// POST /api/measure/recording. The pages draw the list with fillMicSelect and say where it records with micWhere.

export const UMIK = /umik/i;
export const CLIP = 0.999; // a sample this close to full scale is clipping
export const STREAMER_MARGIN_S = 20; // Volumio's start and the end report, on top of the sweep itself

/** Browsers allow the microphone only in a secure context. */
export const canRecord = () => window.isSecureContext && !!(navigator.mediaDevices && navigator.mediaDevices.getUserMedia);

/** What a measurement mic is opened with: everything that would change the signal off. */
export const constraints = (deviceId) => ({
  audio: {
    deviceId: deviceId ? { exact: deviceId } : undefined,
    echoCancellation: false, noiseSuppression: false, autoGainControl: false,
    channelCount: { ideal: 1 },
  },
});

export async function listDevices() {
  const all = await navigator.mediaDevices.enumerateDevices();
  return { inputs: all.filter((d) => d.kind === 'audioinput'), outputs: all.filter((d) => d.kind === 'audiooutput') };
}

/** Mono float32 samples as a 32-bit float WAV. */
export function encodeWAV(samples, rate) {
  const buf = new ArrayBuffer(44 + samples.length * 4);
  const v = new DataView(buf);
  const str = (o, s) => { for (let i = 0; i < s.length; i++) v.setUint8(o + i, s.charCodeAt(i)); };
  str(0, 'RIFF'); v.setUint32(4, 36 + samples.length * 4, true); str(8, 'WAVE');
  str(12, 'fmt '); v.setUint32(16, 16, true); v.setUint16(20, 3, true); v.setUint16(22, 1, true);
  v.setUint32(24, rate, true); v.setUint32(28, rate * 4, true); v.setUint16(32, 4, true); v.setUint16(34, 32, true);
  str(36, 'data'); v.setUint32(40, samples.length * 4, true);
  new Float32Array(buf, 44).set(samples);
  return new Uint8Array(buf);
}

export function base64(bytes) {
  let s = '';
  for (let i = 0; i < bytes.length; i += 0x8000) s += String.fromCharCode.apply(null, bytes.subarray(i, i + 0x8000));
  return btoa(s);
}

/**
 * This device's microphone, open: an AudioContext at the device's own rate and the recording worklet, which reports
 * the level (onLevel({peak, rms}), every 50 ms) and, between start() and stop(), hands over the samples.
 */
export class Recorder {
  constructor() {
    this.stream = null;
    this.ctx = null;
    this.node = null;
    this.deviceId = null; // the input it is open on
    this.chunks = null; // while recording
    this.clipped = false; // a sample reached CLIP while recording
    this.onLevel = null;
    this.onClose = null;
    this.pending = null; // stop()'s resolve
  }

  get open() { return !!this.node; }

  /** Opens deviceId (undefined: the browser's choice); returns the track's settings. */
  async openDevice(deviceId, sinkId) {
    this.close();
    this.stream = await navigator.mediaDevices.getUserMedia(constraints(deviceId));
    const track = this.stream.getAudioTracks()[0];
    const settings = (track.getSettings && track.getSettings()) || {};
    this.deviceId = settings.deviceId || deviceId || null;
    try {
      this.ctx = settings.sampleRate ? new AudioContext({ sampleRate: settings.sampleRate }) : new AudioContext();
    } catch {
      this.ctx = new AudioContext();
    }
    await this.ctx.audioWorklet.addModule('record-worklet.js');
    this.node = new AudioWorkletNode(this.ctx, 'odx-recorder', { numberOfInputs: 1, numberOfOutputs: 1, channelCount: 1, channelCountMode: 'explicit' });
    this.node.port.onmessage = (e) => this.message(e.data);
    const silent = this.ctx.createGain();
    silent.gain.value = 0;
    this.ctx.createMediaStreamSource(this.stream).connect(this.node).connect(silent).connect(this.ctx.destination);
    if (this.ctx.state === 'suspended') await this.ctx.resume();
    if (sinkId !== undefined && typeof this.ctx.setSinkId === 'function') await this.ctx.setSinkId(sinkId);
    return settings;
  }

  close() {
    if (this.stream) for (const t of this.stream.getTracks()) t.stop();
    if (this.ctx) this.ctx.close().catch(() => {});
    const was = !!this.node;
    this.stream = this.ctx = this.node = null;
    this.deviceId = null;
    this.chunks = null;
    if (was && this.onClose) this.onClose();
  }

  message(m) {
    if (m.type === 'data') { if (this.chunks) this.chunks.push(m.samples); return; }
    if (m.type === 'stopped') {
      const done = this.pending;
      this.pending = null;
      if (done) {
        const chunks = this.chunks || [];
        const out = new Float32Array(chunks.reduce((a, c) => a + c.length, 0));
        let o = 0;
        for (const c of chunks) { out.set(c, o); o += c.length; }
        done(out);
      }
      return;
    }
    if (m.type !== 'level') return;
    if (m.peak >= CLIP && this.chunks) this.clipped = true;
    if (this.onLevel) this.onLevel(m);
  }

  /** Starts keeping the samples. */
  start() {
    this.chunks = [];
    this.clipped = false;
    this.node.port.postMessage('start');
  }

  /** Stops and returns what was recorded since start(). */
  stop() {
    return new Promise((resolve) => {
      this.pending = resolve;
      this.node.port.postMessage('stop');
    });
  }

  /** Stops recording now (a cancelled take); a stop() already waiting still gets what was recorded. */
  halt() {
    if (this.node) this.node.port.postMessage('stop');
  }

  /** Drops the samples of a take that is over. */
  discard() { this.chunks = null; }
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

/** The sweep a take plays unless the page says otherwise: the gateway's defaults, 5 s. */
export const SWEEP = Object.freeze({ fs: 48000, from: 20, to: 20000, seconds: 5, levelDb: -6, fadeIn: 0.05, fadeOut: 0.02, silence: 0.5, tail: 1 });

/**
 * POST /api/measure/auto's body: the gateway plays the sweep on the streamer and a mic on its computer records it
 * (side L, R or both). fields: the context ({purpose, subject, tag, target}); cal and device as picked.
 */
export function autoMeasureBody({ side, name, levelDb, sweep = SWEEP, cal = '', device = '', fields = {} }) {
  const body = { side, levelDb, name, ...fields, sweep: { ...sweep } };
  if (cal) body.cal = cal;
  if (device) body.device = device;
  return body;
}

/** The measurements a failed or stopped POST /api/measure/auto kept, from its error ("… (kept: ID, ID)"). */
export const keptOf = (error) => ((String(error).match(/\(kept: ([^)]+)\)/) || [])[1] || '').split(', ').filter(Boolean);

/**
 * Records one sweep with rec while the gateway plays it on the DEQX's streamer, until that playback ends. The
 * playback is held (POST /api/play {hold: true}): once played the gateway keeps the unit on the streamer until it is
 * released, so the input and volume go back only after the recording stopped. run is the caller's handle: run.play
 * is the playback while it is held (the caller stops it if the take ends early) and run.cancelled stops the wait.
 * Returns {samples, rate, play} (the playback's id, for the recording's context), null when cancelled; throws when the
 * playback failed or the recording clipped. deps: {api, request, stage(text), playing(side)}.
 */
export async function recordFromStreamer(rec, run, { desc, side, levelDb }, { api, request, stage = () => {}, playing = () => {} }) {
  rec.start();
  await sleep(300); // a moment of room noise before the sweep
  if (run.cancelled) return null;
  const word = side === 'L' ? 'left' : 'right';
  playing(side);
  stage(`Starting the ${word} sweep on the streamer…`);
  run.play = await api('POST', '/api/play', { kind: 'sweep', side, levelDb, sweep: desc.params, hold: true });
  if (run.cancelled) return null; // cancelled while the streamer started: the caller stops it
  const id = run.play.id;
  const deadline = performance.now() + (desc.total + STREAMER_MARGIN_S) * 1000; // guards against a lost end report
  for (;;) {
    if (run.cancelled) return null;
    stage(`Playing the ${word} sweep through the streamer and recording. Stay quiet.`);
    await sleep(250);
    const st = await request('GET', '/api/play');
    if (run.cancelled) return null;
    if (st.error) { if (performance.now() > deadline) throw new Error(st.error); continue; }
    const active = st.data.active;
    if (active && active.id === id && active.stage === 'played') break;
    if (!active || active.id !== id) {
      run.play = null; // it ended without us: nothing to release
      const last = st.data.last && st.data.last.id === id ? st.data.last : null;
      if (last && last.stage === 'failed') throw new Error(`The streamer playback failed: ${last.error || 'no reason given'}.`);
      throw new Error('The sweep did not play to the end: it was stopped or replaced on the streamer.');
    }
    if (performance.now() > deadline) throw new Error(`The streamer playback did not end within ${Math.round(desc.total + STREAMER_MARGIN_S)} s.`);
  }
  await sleep(500); // the room's decay after the last sample, still on the streamer
  const samples = await rec.stop();
  run.play = null;
  await request('POST', '/api/play/stop', {}); // release: the input and volume go back
  if (run.cancelled) return null;
  if (rec.clipped) throw new Error('The recording clipped. Lower the Master and record again.');
  return { samples, rate: rec.ctx.sampleRate, play: id };
}

/**
 * Fills the Microphone list: this device's inputs (or the way to allow them), then the gateway computer's. model:
 * {autoMic (GET /api/capture/devices, or {error}), browserInputs (null until allowed), choice ({where: 'gateway',
 * name} | {where: 'browser', deviceId, label} | null), canRecord, host}. Rebuilt only when the model changed.
 */
export function fillMicSelect(sel, { autoMic, browserInputs, choice, canRecord: can, host }) {
  const want = !choice ? '' : choice.where === 'gateway' ? `gw:${choice.name}` : `br:${choice.deviceId}`;
  const key = JSON.stringify([autoMic, browserInputs && browserInputs.map((d) => [d.deviceId, d.label]), want, can]);
  if (sel.dataset.key === key) return;
  sel.dataset.key = key;
  sel.textContent = '';
  if (!want) sel.append(new Option('Pick a microphone', ''));
  const here = document.createElement('optgroup');
  here.label = 'On this device';
  if (browserInputs) for (const d of browserInputs) here.append(new Option(d.label || 'Microphone', `br:${d.deviceId}`));
  else if (can) here.append(new Option('Allow this device\'s microphones…', 'br:'));
  else here.append(Object.assign(new Option('Needs the secure (https) page', 'none'), { disabled: true }));
  const gw = document.createElement('optgroup');
  gw.label = `On ${host} (the gateway)`;
  for (const d of (autoMic && autoMic.devices) || []) gw.append(new Option(d.name, `gw:${d.name}`));
  if (!gw.children.length) gw.append(Object.assign(new Option(autoMic && autoMic.error ? 'Cannot record there' : 'No inputs', 'none'), { disabled: true }));
  sel.append(here, gw);
  sel.value = want;
}

/** Where the picked microphone records, in a sentence (the same model as fillMicSelect). */
export function micWhere({ autoMic, choice, host, last = null }) {
  if (choice && choice.where === 'gateway') return `Recording on ${host}: ${choice.name}.`;
  if (choice) return `Recording in this browser: ${choice.label}.`;
  if (!autoMic) return 'Looking for microphones…';
  // The measurement mic is often on the device in hand (a laptop at the seat), not on the gateway's computer.
  const here = last && last.where === 'browser' ? `Your last mic was on this device (${last.label}): “Use this device's mic” opens it again.` : 'Pick one, or use a mic on this device.';
  if (autoMic.error) return `${host} cannot record (${autoMic.error}). ${here}`;
  return `No measurement mic found on ${host}${(autoMic.devices || []).length ? ` (its inputs: ${autoMic.devices.map((d) => d.name).join(', ')})` : ''}. ${here}`;
}

/** The input to open after permission: a UMIK if there is one, else the one the browser opened, else the first. */
export const preferredInput = (inputs, openedId) => inputs.find((d) => UMIK.test(d.label)) || inputs.find((d) => d.deviceId === openedId) || inputs[0];

// ---- the microphone choice, shared by Measure and Validate ----------------------------------------------------------

/**
 * The key the last microphone picked is kept under (localStorage), on any page: {where: 'gateway', name} |
 * {where: 'browser', deviceId, label}. A mic on this device picked in Measure is the one Validate starts with.
 */
export const MIC_KEY = 'odx.mic';

export function rememberedMic() {
  try {
    const v = JSON.parse(localStorage.getItem(MIC_KEY) || 'null');
    return v && (v.where === 'gateway' ? typeof v.name === 'string' : v.where === 'browser' && typeof v.deviceId === 'string') ? v : null;
  } catch { return null; }
}

function remember(choice) {
  try {
    if (choice) localStorage.setItem(MIC_KEY, JSON.stringify(choice));
  } catch { /* no storage: asked again next time */ }
}

/**
 * The microphone the page records with, one model for every page: the gateway computer's inputs (GET
 * /api/capture/devices) and this device's (after the browser's permission), the one picked, and the last one picked
 * on any page (MIC_KEY). Which is chosen at first: the last pick while it is still there (a mic on this device only
 * once the browser has been allowed it: its inputs then have labels), else the gateway's measurement mic, else none.
 * A mic on this device chosen that way is opened on first use (open(), from a click), not on load.
 *
 * deps: {request, recorder, open(deviceId) → settings (default recorder.openDevice), close() (default
 * recorder.close), onChange(), onOpened(settings, outputs|null), fail(text)}.
 */
export class MicPicker {
  constructor(deps) {
    this.d = { open: (id) => deps.recorder.openDevice(id), close: () => deps.recorder.close(), onChange: () => {}, onOpened: () => {}, fail: () => {}, ...deps };
    this.autoMic = null; // GET /api/capture/devices, or {error}
    this.browserInputs = null; // this device's inputs, once allowed
    this.choice = null;
  }

  get host() { return (this.autoMic && this.autoMic.host) || 'the gateway'; }

  /** The gateway's list, and this device's when the browser allows it already; then the choice. */
  async init() {
    await Promise.all([this.refresh({ choose: false }), this.listHere()]);
    this.choose();
    this.d.onChange();
  }

  /** This device's inputs without asking: only when the browser has been allowed (their labels are filled in then). */
  async listHere() {
    if (!canRecord() || this.browserInputs) return;
    try {
      const { inputs } = await listDevices();
      if (inputs.some((d) => d.label)) this.browserInputs = inputs;
    } catch { /* not allowed: asked on "Use this device's mic" */ }
  }

  /** Looks for the gateway's microphones again; a picked one that is gone is dropped. */
  async refresh({ choose = true } = {}) {
    const r = await this.d.request('GET', '/api/capture/devices');
    this.autoMic = r.error ? { error: r.error } : r.data;
    const names = (this.autoMic.devices || []).map((d) => d.name);
    if (this.choice && this.choice.where === 'gateway' && !names.includes(this.choice.name)) this.choice = null;
    if (choose) { this.choose(); this.d.onChange(); }
  }

  /** With nothing picked: the last pick that is still there, else the gateway's measurement mic. */
  choose() {
    if (this.choice) return;
    const last = rememberedMic();
    const names = ((this.autoMic && this.autoMic.devices) || []).map((d) => d.name);
    if (last && last.where === 'gateway' && names.includes(last.name)) { this.choice = last; return; }
    if (last && last.where === 'browser' && this.browserInputs) {
      const d = this.browserInputs.find((x) => x.deviceId === last.deviceId) || this.browserInputs.find((x) => x.label && x.label === last.label);
      if (d) { this.choice = { where: 'browser', deviceId: d.deviceId, label: d.label || last.label }; return; }
    }
    if (this.autoMic && this.autoMic.device) this.choice = { where: 'gateway', name: this.autoMic.device.name };
  }

  /** Whether the picked mic on this device is open in the recorder. */
  isOpen() {
    const c = this.choice;
    return !!c && c.where === 'browser' && this.d.recorder.open && this.d.recorder.deviceId === c.deviceId;
  }

  /** Opens the picked mic on this device unless it is open (call it from a click); false when it failed. */
  async open() {
    const c = this.choice;
    if (!c || c.where !== 'browser' || this.isOpen()) return true;
    try {
      const settings = await this.d.open(c.deviceId);
      this.d.onOpened(settings, null);
      return true;
    } catch (e) {
      this.d.fail(`Microphone: ${e.message}`);
      return false;
    } finally {
      this.d.onChange();
    }
  }

  /** Opens this device's microphones (the browser asks once): the UMIK if there is one, else the browser's default. */
  async allow() {
    if (!canRecord()) { this.d.fail('Browsers allow the microphone only on a secure page: open this page over https.'); return; }
    try {
      let settings = await this.d.open(undefined);
      const { inputs, outputs } = await listDevices();
      this.browserInputs = inputs;
      const p = preferredInput(inputs, settings.deviceId);
      if (p && p.deviceId !== settings.deviceId) settings = await this.d.open(p.deviceId);
      this.set({ where: 'browser', deviceId: p ? p.deviceId : settings.deviceId, label: p ? p.label : 'the default microphone' });
      this.d.onOpened(settings, outputs);
    } catch (e) {
      this.d.fail(e.name === 'NotAllowedError' ? 'The browser was not allowed to use the microphone. Allow it in the address bar, then try again.' : `Microphone: ${e.message}`);
    }
    this.d.onChange();
  }

  /** The list's value picked: "br:" asks, "br:<id>" opens that input here, "gw:<name>" names the gateway's. */
  async pick(v) {
    if (v === 'br:') { await this.allow(); return; }
    if (v.startsWith('br:')) {
      const id = v.slice(3);
      const d = (this.browserInputs || []).find((x) => x.deviceId === id);
      try {
        const settings = await this.d.open(id);
        this.set({ where: 'browser', deviceId: id, label: d ? d.label : 'this device\'s microphone' });
        this.d.onOpened(settings, null);
      } catch (e) {
        this.d.fail(`Microphone: ${e.message}`);
      }
    } else if (v.startsWith('gw:')) {
      this.d.close(); // the gateway records: this browser's mic is not needed
      this.set({ where: 'gateway', name: v.slice(3) });
    } else this.choice = null;
    this.d.onChange();
  }

  /** Picks c and keeps it as the last pick. */
  set(c) {
    this.choice = c;
    remember(c);
  }

  /** Draws the list into sel; returns where it records, in a sentence. */
  render(sel) {
    fillMicSelect(sel, { autoMic: this.autoMic, browserInputs: this.browserInputs, choice: this.choice, canRecord: canRecord(), host: this.host });
    return micWhere({ autoMic: this.autoMic, choice: this.choice, host: this.host, last: rememberedMic() });
  }
}
