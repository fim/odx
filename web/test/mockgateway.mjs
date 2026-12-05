// Mock of the odx gateway API for UI tests: serves web/static, a scripted /api/state and /api/events, and records
// every write. Never talks to the unit.
import http from 'node:http';
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { Readable } from 'node:stream';
import { fileURLToPath } from 'node:url';
import { CLASSES, refusal } from '../static/writes.js';

const root = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', 'static');
const types = { '.html': 'text/html', '.css': 'text/css', '.js': 'text/javascript', '.woff2': 'font/woff2', '.svg': 'image/svg+xml' };

// The gateway's write classes by route (internal/gateway/writes.go writeRoutes, the classed ones; writes.test.mjs keeps
// the two the same), and what a body adds (writeBody). A write needing a class the state's `writes` does not list is
// refused 403 before anything else. Playback: a test signal is measure, through a streamer stream, its Master level.
export const WRITE_ROUTES = {
  'POST /api/volume': ['level'], 'POST /api/mute': ['level'], 'POST /api/source': ['level'],
  'POST /api/stream/{cmd}': ['stream'], 'POST /api/streamer/output': ['stream'], 'POST /api/streamer/control': ['stream'],
  'POST /api/streamer/volume-mode': ['stream'], 'POST /api/streamer/frontend': ['stream'], 'POST /api/play': ['stream'], 'POST /api/play/stop': ['stream'],
  'PUT /api/peq': ['tone'], 'POST /api/peq/import': ['tone'], 'POST /api/peq/sets/{name}/apply': ['tone'], 'POST /api/peq/off': ['tone'],
  'POST /api/peq/on': ['tone'], 'POST /api/trim': ['tone'], 'POST /api/delay': ['tone'], 'POST /api/roomeq/apply': ['tone'], 'POST /api/undo': ['tone'],
  'POST /api/profile': ['profile'], 'POST /api/profile/bypass': ['profile'], 'POST /api/profile/rename': ['profile'],
  'POST /api/profile/duplicate': ['profile'], 'POST /api/profile/delete': ['profile'], 'POST /api/profile/import': ['profile'],
  'POST /api/correct/install': ['profile'], 'POST /api/import/fir': ['profile'],
  'POST /api/audition': ['profile'], 'POST /api/audition/select': ['profile'], 'POST /api/audition/keepalive': ['profile'],
  'POST /api/audition/stop': ['profile'],
  'POST /api/setup': ['measure'], 'POST /api/measure/sweep': ['measure', 'level'], 'POST /api/measure/auto': ['measure', 'stream', 'level'],
  'POST /api/measure/stop': ['measure'], 'POST /api/validate/now': ['measure', 'stream', 'level'], 'POST /api/live': ['measure'],
  'POST /api/live/stop': ['measure'], 'POST /api/streamer/test': ['measure', 'stream'],
  'POST /api/restore-point': ['measure'], 'POST /api/restore-point/restore': ['measure'], 'POST /api/compare': ['measure'],
  'POST /api/compare/{id}/select': ['measure'], 'POST /api/compare/{id}/trim': ['measure'],
};
const WRITE_BODY = {
  'POST /api/play': (b) => [...(['sweep', 'noise', 'tone'].includes(b.kind) ? ['measure'] : []), ...(b.levelDb != null || b.volumeDb != null ? ['level'] : [])],
  'POST /api/live': (b) => [...(b.source !== 'streamer' ? ['stream'] : []), ...(b.volumeDb != null ? ['level'] : [])],
};
const WRITE_PATTERNS = Object.entries(WRITE_ROUTES).map(([route, cls]) => {
  const [method, path] = route.split(' ');
  return { route, method, re: new RegExp(`^${path.replace(/\{[a-z]+\}/g, '[^/]+')}$`), cls };
});
/** The route pattern a write matches, or null (Go's mux matches patterns the same way). */
const writeRouteOf = (method, path) => WRITE_PATTERNS.find((p) => p.method === method && p.re.test(path)) || null;
/** The classes a write needs, by its route and (for those that read it) its body. */
export function writeClassesOf(method, path, body = {}) {
  const r = writeRouteOf(method, path);
  if (!r) return [];
  return CLASSES.filter((c) => r.cls.includes(c) || (WRITE_BODY[r.route]?.(body) || []).includes(c));
}

export const baseState = () => ({
  connected: true, maxVolumeDb: -10, setupUrl: 'https://192.0.2.231:5432/',
  writes: [...CLASSES], // the classes of writes the gateway allows (serve --writes): all, for the tests about what a write does
  sources: ['streaming', 'rca', 'optical2', 'xlr', 'usb', 'coax', 'phono', 'optical1', 'aes'],
  profile: 'tweeter_protected_allpass', bypassed: false,
  profiles: [
    { name: 'headphones', hasBypass: false, builtIn: true },
    { name: 'listening room', hasBypass: true, builtIn: false },
    { name: 'tweeter_protected_allpass', hasBypass: false, builtIn: true },
  ],
  delays: [0, 48, 0, 0, 0, 0, 0, 0],
  peq: [{ Fc: 120, dB: -3, Q: 2 }], peqOff: false,
  volumeDb: -32.5, muted: false, source: 'optical1',
  // The author's unit: Optical 1 renamed "minidisc" on the unit, the rest as shipped.
  sourceLabels: labelsFor({}),
  prefsRev: 0,
  trims: Array.from({ length: 8 }, (_, i) => ({ db: i === 1 ? -1.5 : 0, muted: i === 1, inverted: i === 2 })),
});

const DEFAULT_LABELS = { streaming: 'Streaming', usb: 'USB', optical1: 'Optical 1', optical2: 'Optical 2', coax: 'Coax', aes: 'AES', rca: 'RCA', xlr: 'XLR', phono: 'Phono' };
const UNIT_LABELS = { optical1: 'minidisc' };
// roomeq.Presets as GET /api/roomeq/targets serves them.
const pts = (xs) => xs.map(([hz, db]) => ({ hz, db }));
const ROOMEQ_PRESETS = [{"id": "default", "name": "Default room gain", "description": "+4 dB of room gain below 60 Hz, tapering to 0 dB at the top of the range: the target used so far.", "approx": false, "roomGainDb": 4, "kneeHz": 60}, {"id": "flat", "name": "Flat", "description": "0 dB everywhere: no room gain.", "approx": false, "roomGainDb": 0, "kneeHz": 60}, {"id": "harman2013", "name": "Harman (Olive, Welti & McMullin 2013)", "description": "The listeners' preferred in-room response from Harman's 2013 study (AES paper 8994): +6.6 dB of bass below 105 Hz and −2.4 dB of treble above 2.5 kHz, relative to 1 kHz. Built from those published figures as shelves about an octave wide (the transitions' shape is ours); the paper's curve is a figure, not published as data.", "approx": true, "roomGainDb": 0, "points": [{"hz": 20, "db": 6.566}, {"hz": 22.45, "db": 6.551}, {"hz": 25.2, "db": 6.529}, {"hz": 28.28, "db": 6.498}, {"hz": 31.75, "db": 6.454}, {"hz": 35.64, "db": 6.392}, {"hz": 40, "db": 6.304}, {"hz": 44.9, "db": 6.182}, {"hz": 50.4, "db": 6.013}, {"hz": 56.57, "db": 5.786}, {"hz": 63.5, "db": 5.486}, {"hz": 71.27, "db": 5.105}, {"hz": 80, "db": 4.64}, {"hz": 89.8, "db": 4.102}, {"hz": 100.79, "db": 3.513}, {"hz": 113.14, "db": 2.911}, {"hz": 126.99, "db": 2.334}, {"hz": 142.54, "db": 1.815}, {"hz": 160, "db": 1.374}, {"hz": 179.59, "db": 1.018}, {"hz": 201.59, "db": 0.74}, {"hz": 226.27, "db": 0.531}, {"hz": 253.98, "db": 0.377}, {"hz": 285.09, "db": 0.265}, {"hz": 320, "db": 0.184}, {"hz": 359.19, "db": 0.126}, {"hz": 403.17, "db": 0.084}, {"hz": 452.55, "db": 0.053}, {"hz": 507.97, "db": 0.029}, {"hz": 570.18, "db": 0.009}, {"hz": 640, "db": -0.01}, {"hz": 718.38, "db": -0.03}, {"hz": 806.35, "db": -0.054}, {"hz": 905.1, "db": -0.085}, {"hz": 1015.94, "db": -0.126}, {"hz": 1140.35, "db": -0.181}, {"hz": 1280, "db": -0.254}, {"hz": 1436.75, "db": -0.352}, {"hz": 1612.7, "db": -0.478}, {"hz": 1810.19, "db": -0.634}, {"hz": 2031.87, "db": -0.819}, {"hz": 2280.7, "db": -1.026}, {"hz": 2560, "db": -1.245}, {"hz": 2873.5, "db": -1.46}, {"hz": 3225.4, "db": -1.66}, {"hz": 3620.39, "db": -1.833}, {"hz": 4063.75, "db": -1.976}, {"hz": 4561.4, "db": -2.089}, {"hz": 5120, "db": -2.176}, {"hz": 5747.01, "db": -2.24}, {"hz": 6450.8, "db": -2.287}, {"hz": 7240.77, "db": -2.32}, {"hz": 8127.49, "db": -2.344}, {"hz": 9122.8, "db": -2.361}, {"hz": 10240, "db": -2.373}, {"hz": 11494.01, "db": -2.381}, {"hz": 12901.59, "db": -2.387}, {"hz": 14481.55, "db": -2.391}, {"hz": 16254.99, "db": -2.394}, {"hz": 18245.61, "db": -2.396}, {"hz": 20000, "db": -2.397}]}, {"id": "bk1974", "name": "B&K 1974", "description": "Brüel & Kjær's 1974 in-room curve (application note 17-197): flat to about 160 Hz, then a straight slope to about −6 dB at 20 kHz. Built from that published description; the original is a figure, not published as data.", "approx": true, "roomGainDb": 0, "points": [{"hz": 20, "db": 0}, {"hz": 22.45, "db": 0}, {"hz": 25.2, "db": 0}, {"hz": 28.28, "db": 0}, {"hz": 31.75, "db": 0}, {"hz": 35.64, "db": 0}, {"hz": 40, "db": 0}, {"hz": 44.9, "db": 0}, {"hz": 50.4, "db": 0}, {"hz": 56.57, "db": 0}, {"hz": 63.5, "db": 0}, {"hz": 71.27, "db": 0}, {"hz": 80, "db": 0}, {"hz": 89.8, "db": 0}, {"hz": 100.79, "db": 0}, {"hz": 113.14, "db": 0}, {"hz": 126.99, "db": 0}, {"hz": 142.54, "db": 0}, {"hz": 160, "db": 0}, {"hz": 179.59, "db": -0.144}, {"hz": 201.59, "db": -0.287}, {"hz": 226.27, "db": -0.431}, {"hz": 253.98, "db": -0.574}, {"hz": 285.09, "db": -0.718}, {"hz": 320, "db": -0.861}, {"hz": 359.19, "db": -1.005}, {"hz": 403.17, "db": -1.148}, {"hz": 452.55, "db": -1.292}, {"hz": 507.97, "db": -1.436}, {"hz": 570.18, "db": -1.579}, {"hz": 640, "db": -1.723}, {"hz": 718.38, "db": -1.866}, {"hz": 806.35, "db": -2.01}, {"hz": 905.1, "db": -2.153}, {"hz": 1015.94, "db": -2.297}, {"hz": 1140.35, "db": -2.441}, {"hz": 1280, "db": -2.584}, {"hz": 1436.75, "db": -2.728}, {"hz": 1612.7, "db": -2.871}, {"hz": 1810.19, "db": -3.015}, {"hz": 2031.87, "db": -3.158}, {"hz": 2280.7, "db": -3.302}, {"hz": 2560, "db": -3.445}, {"hz": 2873.5, "db": -3.589}, {"hz": 3225.4, "db": -3.733}, {"hz": 3620.39, "db": -3.876}, {"hz": 4063.75, "db": -4.02}, {"hz": 4561.4, "db": -4.163}, {"hz": 5120, "db": -4.307}, {"hz": 5747.01, "db": -4.45}, {"hz": 6450.8, "db": -4.594}, {"hz": 7240.77, "db": -4.737}, {"hz": 8127.49, "db": -4.881}, {"hz": 9122.8, "db": -5.025}, {"hz": 10240, "db": -5.168}, {"hz": 11494.01, "db": -5.312}, {"hz": 12901.59, "db": -5.455}, {"hz": 14481.55, "db": -5.599}, {"hz": 16254.99, "db": -5.742}, {"hz": 18245.61, "db": -5.886}, {"hz": 20000, "db": -6}]}, {"id": "dolby-music", "name": "Dolby Atmos music room", "description": "Dolby's Atmos music room target: +1 dB below about 160 Hz, flat to 1.6 kHz, −1.5 dB per octave to 10 kHz, −3 dB per octave above. Built from those published figures; the shelf's shape is ours.", "approx": true, "roomGainDb": 0, "points": [{"hz": 20, "db": 0.999}, {"hz": 22.45, "db": 0.998}, {"hz": 25.2, "db": 0.997}, {"hz": 28.28, "db": 0.996}, {"hz": 31.75, "db": 0.994}, {"hz": 35.64, "db": 0.992}, {"hz": 40, "db": 0.988}, {"hz": 44.9, "db": 0.983}, {"hz": 50.4, "db": 0.975}, {"hz": 56.57, "db": 0.964}, {"hz": 63.5, "db": 0.949}, {"hz": 71.27, "db": 0.928}, {"hz": 80, "db": 0.9}, {"hz": 89.8, "db": 0.862}, {"hz": 100.79, "db": 0.812}, {"hz": 113.14, "db": 0.75}, {"hz": 126.99, "db": 0.675}, {"hz": 142.54, "db": 0.591}, {"hz": 160, "db": 0.5}, {"hz": 179.59, "db": 0.409}, {"hz": 201.59, "db": 0.325}, {"hz": 226.27, "db": 0.25}, {"hz": 253.98, "db": 0.188}, {"hz": 285.09, "db": 0.138}, {"hz": 320, "db": 0.1}, {"hz": 359.19, "db": 0.072}, {"hz": 403.17, "db": 0.051}, {"hz": 452.55, "db": 0.036}, {"hz": 507.97, "db": 0.025}, {"hz": 570.18, "db": 0.017}, {"hz": 640, "db": 0.012}, {"hz": 718.38, "db": 0.008}, {"hz": 806.35, "db": 0.006}, {"hz": 905.1, "db": 0.004}, {"hz": 1015.94, "db": 0.003}, {"hz": 1140.35, "db": 0.002}, {"hz": 1280, "db": 0.001}, {"hz": 1436.75, "db": 0.001}, {"hz": 1612.7, "db": -0.016}, {"hz": 1810.19, "db": -0.267}, {"hz": 2031.87, "db": -0.517}, {"hz": 2280.7, "db": -0.767}, {"hz": 2560, "db": -1.017}, {"hz": 2873.5, "db": -1.267}, {"hz": 3225.4, "db": -1.517}, {"hz": 3620.39, "db": -1.767}, {"hz": 4063.75, "db": -2.017}, {"hz": 4561.4, "db": -2.267}, {"hz": 5120, "db": -2.517}, {"hz": 5747.01, "db": -2.767}, {"hz": 6450.8, "db": -3.017}, {"hz": 7240.77, "db": -3.267}, {"hz": 8127.49, "db": -3.517}, {"hz": 9122.8, "db": -3.767}, {"hz": 10240, "db": -4.068}, {"hz": 11494.01, "db": -4.568}, {"hz": 12901.59, "db": -5.068}, {"hz": 14481.55, "db": -5.568}, {"hz": 16254.99, "db": -6.068}, {"hz": 18245.61, "db": -6.568}, {"hz": 20000, "db": -6.966}]}];

const PRESET_ALIASES = { 'harman-like': 'harman2013', 'bk1974-like': 'bk1974' };
const presetOf = (id) => ROOMEQ_PRESETS.find((p) => p.id === (PRESET_ALIASES[id] || id));

/** An EQ set's target as the gateway stores it (setTarget.clean): a preset under its id and name, or a custom curve. */
export function cleanTarget(t) {
  if (t.id === 'custom') return t.points && t.points.length ? { ...t, name: t.name || 'Custom curve' } : null;
  const p = presetOf(t.id);
  return p ? { ...t, id: p.id, name: p.name } : null;
}

/** roomeq.InferPreset: the target an older set's name says it was designed to, marked inferred. */
export function inferTarget(name) {
  const n = name.trim().toLowerCase();
  const id = n.includes('harman') ? 'harman2013' : n.includes('b&k') || n.includes('bk1974') || n.includes('bk 1974') ? 'bk1974'
    : n.includes('dolby') ? 'dolby-music' : n.startsWith('target default') ? 'default' : n.startsWith('target flat') ? 'flat' : '';
  return id ? { id, name: presetOf(id).name, inferred: true } : null;
}

/** The snapshot's sourceLabels as the gateway resolves them: local, then the unit's changed name, then the default. */
export function labelsFor(local) {
  const out = {};
  for (const [src, def] of Object.entries(DEFAULT_LABELS)) {
    const unit = UNIT_LABELS[src];
    out[src] = local[src] ? { label: local[src], origin: 'local', ...(unit ? { unit } : {}) } : unit ? { label: unit, origin: 'unit', unit } : { label: def, origin: 'default' };
  }
  return out;
}

const emptyPrefs = () => ({ version: 1, favourites: { profile: [], eqset: [] }, notes: { profile: {}, eqset: {}, compare: {}, measurement: {} }, orphans: [], sourceLabels: {} });

/** GET /api/streamer as the gateway answers it with nothing playing (docs/STREAMER.md). */
export const baseStreamer = () => ({
  enabled: true,
  name: 'odx', // the player's name as controllers show it
  frontends: [
    { id: 'slimproto', name: 'Roon and Lyrion (Squeezebox)', on: true, status: { state: 'ready', detail: 'Visible to Roon as “odx”' } },
    { id: 'upnp', name: 'UPnP renderer', on: true, status: { state: 'ready', detail: 'Announced on the network' } },
    { id: 'airplay', name: 'AirPlay', on: true, status: { state: 'ready' } },
    { id: 'spotify', name: 'Spotify Connect', on: false, status: { state: 'ready' } },
  ],
  session: null,
  roon: { state: 'off' }, // the Roon extension (docs/ROON.md)
  output: {
    selected: 'wireless',
    wired: { available: true, devices: [{ name: 'DEQX USB Audio', id: '73' }, { name: 'Mac mini Speakers', id: '41' }], device: '', error: '' },
    wireless: { available: true, url: 'http://192.0.2.170:7341/api/streamer/live.flac', playing: false, delayMs: 3200, error: '' },
  },
  volume: { mode: 'fixed' },
  deqxInput: { current: 'streaming', wanted: 'streaming', matches: true },
});

/** A session of the hub's, as Roon playing a CD rip would show; `over` replaces fields. */
export const streamerSession = (over = {}) => ({
  source: 'squeezebox', controller: 'Roon', state: 'playing',
  format: { rate: 44100, channels: 2, bits: 16 }, bitPerfect: true,
  meta: { title: 'So What', artist: 'Miles Davis', album: 'Kind of Blue', artUrl: 'http://roon.local:9330/art/1.jpg', durationMs: 562000 },
  positionMs: 61000,
  controls: ['play', 'pause', 'next', 'prev', 'seek', 'stop'],
  ...over,
});

/** The session as the snapshot carries it: trimmed to {source, state, title, artist}; absent with none. */
const trimSession = (s) => (s ? { source: s.source, state: s.state, title: s.meta?.title || '', artist: s.meta?.artist || '' } : undefined);

/**
 * Starts the mock. `initial` overrides fields of the starting snapshot; `opts.streamError` makes /api/stream fail.
 * The returned object records `writes`, takes canned `replies` keyed "METHOD /path", and delays write replies by
 * `delayMs`. `opts.streamer` overrides fields of GET /api/streamer (`streamer`, scripted with `setStreamer`).
 */
export async function startMock(initial = {}, opts = {}) {
  const streamer = { ...baseStreamer(), ...(opts.streamer || {}) };
  let state = { ...baseState(), ...(streamer.session ? { streamer: trimSession(streamer.session) } : {}), ...initial };
  const streams = new Set();
  const levelStreams = new Set();
  const liveStreams = new Set();
  const api = {
    // The gateway's own microphone (GET /api/capture/devices): opts.capture replaces it; {error} answers 503.
    profileEQ: opts.profileEQ || null, // {profile: {peq, peqOff, stash}}: each profile's own EQ, as the unit keeps it
    // The gateway's restore point (POST /api/restore-point…): the pending one, or null. opts.restorePoint === false
    // is a gateway that does not offer it (404). restoreFail: a RegExp; the restore step it matches fails.
    restorePoint: null,
    restoreFail: null,
    tagged: [], // every request that carried a run id (X-Odx-Run), as "METHOD /path run"
    forbidden: [], // every write refused for its class (403), as "METHOD /path"
    notOffered: [], // the restore-point requests a gateway without the endpoint answered 404
    /** The run that holds the point is not heard from any more (its tab died): the pages may offer it. */
    orphanPoint() { if (api.restorePoint) { api.restorePoint.live = false; api.push({}); } },
    /** A point an earlier run left, not heard from any more: {profile, bands, …} over an Auto run's defaults. */
    seedPoint(p) {
      api.restorePoint = { id: 'rp0', at: '2026-11-12T09:05:07.000Z', reason: 'auto', run: 'auto-20261112-090507', bypassed: false, eqOff: false, world: {}, live: false, ...p };
      api.push({});
    },
    /** The snapshot as it stands. */
    get unit() { return state; },
    /** The point is gone behind the run's back (the watchdog put it back, or another page did). */
    dropPoint() { api.restorePoint = null; api.push({}); },
    capture: opts.capture || { host: 'Studio Mac', devices: [{ index: 1, name: 'Umik-1  Gain: 18dB' }], device: { index: 1, name: 'Umik-1  Gain: 18dB' }, want: 'umik' },
    rollOffHz: opts.rollOffHz ?? null, // workstream B: the speakers' roll-off GET /api/validate reads (null: none found)
    autoMs: 30,
    play: { active: null, last: null, timer: null },
    stream: { status: 'play', title: 'So What', artist: 'Miles Davis', album: 'Kind of Blue', trackType: 'flac' }, // GET /api/stream
    playMs: 1500, // how long a streamer playback lasts
    // The music folder by directory ('' is the top).
    music: opts.music || {
      '': [{ name: 'Kind of Blue', path: 'Kind of Blue', dir: true }, { name: 'test tone.wav', path: 'test tone.wav', size: 960044 }],
      'Kind of Blue': [{ name: '01 So What.flac', path: 'Kind of Blue/01 So What.flac', size: 61234567 }, { name: '02 Freddie Freeloader.flac', path: 'Kind of Blue/02 Freddie Freeloader.flac', size: 70123456 }],
    },
    live: opts.live || null,
    // The gateway as a player (GET /api/streamer): front ends, the session, the output, the volume mode, the input.
    streamer,
    // The filter audition (GET /api/audition); opts.audition overrides fields of the idle state (ready: {ok, why}).
    audition: { state: 'off', eqBands: 0, leaseMs: 120000, ready: { ok: true }, ...(opts.audition || {}) },
    /** The audition ends by itself (the music stopped): the state says so and the snapshot drops it. */
    endAudition(reason = 'the music stopped') {
      api.audition = { state: 'off', eqBands: 0, leaseMs: api.audition.leaseMs, ready: { ok: true }, last: { reason, at: new Date().toISOString(), restored: true } };
      api.push({ audition: null });
    },
    /** Merge a patch into the streamer's state; the snapshot's trimmed `streamer` follows the session. */
    setStreamer(patch) {
      Object.assign(api.streamer, patch);
      api.push({ streamer: trimSession(api.streamer.session) });
    },
    snapshotCurves: {},
    /** Replace the live session and send it to every open live stream. */
    pushLive(session) {
      api.live = session;
      for (const s of liveStreams) s.write(`event: live\ndata: ${JSON.stringify({ session })}\n\n`);
    },
    url: '',
    writes: [],
    replies: {},
    delayMs: 0,
    levelsOpen: 0,
    levels: { in: [-20, -120], out: [-6, -6, -12, -12, -120, -120, -120, -120] },
    setup: false,
    running: false,
    stage: '',
    sweepMs: 50,
    measurements: opts.measurements || [],
    // EQ sets as the gateway keeps them; "room" matches the starting bands.
    sets: opts.sets || [{ name: 'room', bands: [{ Fc: 120, dB: -3, Q: 2 }] }, { name: 'flat', bands: [] }],
    stash: null,
    gets: [],
    // Favourites, notes and local input names as GET /api/prefs answers; prefsError makes it fail with that reason.
    prefs: { ...emptyPrefs(), ...(opts.prefs || {}) },
    prefsError: null,
    noteSeq: 0,
    // Microphone calibrations as GET /api/mic/cal lists them.
    cals: opts.cals || [],
    // Measurement groups as the gateway lists them.
    groups: opts.groups || [],
    sweepFail: null,
    seq: (opts.measurements || []).length, // sweep IDs count up and are never reused, as the gateway's are
    // Comparisons, simulated as the gateway runs them (compareView). The blind order is reversed and the ABX Xs follow
    // abxX, so tests know the secret the page must not.
    compares: opts.compares || [],
    abxX: opts.abxX || [0, 1, 1, 0, 1, 0, 0, 1, 1, 0],
    // The comparisons whose curves were asked for (GET /api/compare/{id}/curves), in order.
    curvesAsked: [],
    /** Merge a patch into the state and push it to every open event stream. */
    push(patch) {
      state = { ...state, ...patch };
      state.restorePoint = pointBrief();
      for (const s of streams) s.write(`event: state\ndata: ${JSON.stringify(state)}\n\n`);
    },
    /** A gateway restart that lost its comparisons: they are gone, and the state says none is running. */
    restartLosingCompares() {
      api.compares = [];
      publish();
    },
    /** Send the current levels frame again to every open meter stream. */
    pushLevels() {
      for (const s of levelStreams) s.write(`event: levels\ndata: ${JSON.stringify(api.levels)}\n\n`);
    },
    // The browser's microphone (GET /api/live/mic): the token POST /api/live gave, the open sockets, what came in.
    mic: { token: null, sockets: new Set(), messages: 0, bytes: 0, odd: 0, peak: 0, refused: [] },
    /** The gateway closing the microphone's socket (code 1000: the session ended). */
    closeMic(code = 1000) {
      for (const s of api.mic.sockets) s.end(Buffer.from([0x88, 2, code >> 8, code & 0xff]));
    },
    close() {
      for (const s of api.mic.sockets) s.destroy();
      for (const s of liveStreams) s.destroy();
      for (const s of streams) s.destroy();
      for (const s of levelStreams) s.destroy();
      server.closeAllConnections();
      server.close();
    },
  };
  const json = (res, code, body) => {
    res.writeHead(code, { 'content-type': 'application/json' });
    res.end(JSON.stringify(body));
  };
  // What plays now, as a new measurement's context records it: the profile, and the set the unit's bands match
  // (order-insensitive), else custom, or off for none.
  const bandKey = (bs) => (bs || []).map((x) => `${x.Fc}|${x.dB}|${x.Q}|${x.channel || ''}`).sort().join(';');
  const playedContext = () => {
    const bands = state.peqOff ? [] : state.peq || [];
    const eqSet = !bands.length ? 'off' : (api.sets.find((s) => bandKey(s.bands) === bandKey(bands)) || { name: 'custom' }).name;
    return { profile: state.profile, ...(state.bypassed ? { bypassed: true } : {}), eqSet, bands };
  };
  // ---- the restore point: what a run found on the unit, put back in one request (restorepoint.go) ----
  // The mock keeps EQ per profile name (profileEQ), not per bypass variant; a point records the whole of it.
  const unitEQ = () => ({ profile: state.profile, bypassed: Boolean(state.bypassed), eqOff: Boolean(state.peqOff), bands: (state.peqOff ? api.stash : state.peq) || [] });
  const sameEQ = (a, b) => a.eqOff === b.eqOff && bandKey(a.bands) === bandKey(b.bands);
  const ownEQ = (name) => {
    if (name === state.profile) return { eqOff: Boolean(state.peqOff), bands: (state.peqOff ? api.stash : state.peq) || [] };
    const o = api.profileEQ && api.profileEQ[name];
    return o ? { eqOff: Boolean(o.peqOff), bands: (o.peqOff ? o.stash : o.peq) || [] } : null;
  };
  const pointMatches = (rp) => {
    const u = unitEQ();
    if (u.profile !== rp.profile || u.bypassed !== rp.bypassed || !sameEQ(u, rp)) return false;
    return Object.entries(rp.world).every(([name, was]) => { const now = ownEQ(name); return !now || sameEQ(now, was); });
  };
  const pointBrief = () => {
    const rp = api.restorePoint;
    if (!rp || state.blind) return undefined;
    return { id: rp.id, reason: rp.reason, run: rp.run || undefined, at: rp.at, matches: pointMatches(rp), live: rp.live };
  };
  const pointView = (rp) => {
    const set = rp.bands.length ? api.sets.find((x) => bandKey(x.bands) === bandKey(rp.bands)) : null;
    return { id: rp.id, at: rp.at, reason: rp.reason, run: rp.run || undefined, profile: rp.profile, bypassed: rp.bypassed, eqOff: rp.eqOff, bands: rp.bands, eqSet: set ? set.name : '', matches: pointMatches(rp), live: rp.live };
  };
  const plural = (n) => `${n} EQ band${n === 1 ? '' : 's'}`;
  const variantText = (name, bypassed) => `"${name}"${bypassed ? ' (bypassed)' : ''}`;
  const setEQ = (eq) => {
    if (eq.eqOff) { api.stash = eq.bands; api.push({ peq: [], peqOff: true, peqStale: undefined }); } else { api.stash = null; api.push({ peq: eq.bands, peqOff: false, peqStale: undefined }); }
  };
  /** The whole put-back, as the gateway does it: the picked profile's own EQ, the profile, then its EQ. */
  const restoreThePoint = (rp) => {
    const steps = [];
    const step = (what, fn) => {
      if (api.restoreFail && api.restoreFail.test(what)) { steps.push({ what, ok: false, error: 'unit: no answer' }); return false; }
      fn();
      steps.push({ what, ok: true });
      return true;
    };
    if (state.profile !== rp.profile) {
      const was = rp.world[state.profile];
      if (was && !sameEQ(ownEQ(state.profile), was)) step(`${was.eqOff ? 'the EQ off' : plural(was.bands.length)} on ${variantText(state.profile, state.bypassed)}`, () => setEQ(was));
    }
    let onBase = state.profile === rp.profile && Boolean(state.bypassed) === rp.bypassed;
    if (!onBase) {
      onBase = step(`profile ${variantText(rp.profile, rp.bypassed)}`, () => {
        if (state.profile !== rp.profile) {
          if (api.profileEQ) api.profileEQ[state.profile] = { peq: state.peq, peqOff: state.peqOff, stash: api.stash };
          const own = api.profileEQ && api.profileEQ[rp.profile];
          if (own) api.stash = own.stash;
          api.push({ profile: rp.profile, bypassed: rp.bypassed, ...(own ? { peq: own.peq, peqOff: own.peqOff } : {}), peqStale: undefined });
        } else api.push({ bypassed: rp.bypassed });
      });
    }
    if (onBase && !sameEQ(unitEQ(), rp)) step(`${rp.eqOff ? 'the EQ off' : plural(rp.bands.length)} on ${variantText(rp.profile, rp.bypassed)}`, () => setEQ(rp));
    const restored = steps.every((x) => x.ok);
    if (restored) {
      api.restorePoint = null;
      api.undoSnap = null;
      api.push({ undo: undefined });
      return { restored, pending: false, steps };
    }
    rp.live = false;
    api.push({});
    return { restored, pending: true, steps, restorePoint: pointView(rp) };
  };
  /** As the gateway: a run's own EQ write to another profile whose EQ cannot be read (so not recorded) is refused. */
  const runWriteRefused = (req) => {
    const rp = api.restorePoint;
    if (!rp || !rp.run || req.headers['x-odx-run'] !== rp.run || !state.peqStale || state.profile === rp.profile) return null;
    return { error: `the EQ of "${state.profile}" could not be recorded before this run's write, so it could not be put back afterwards: the unit's EQ could not be read` };
  };
  let pointSeq = 0;
  const restoreRoute = (method, path, b) => {
    const rp = api.restorePoint;
    const blind = { status: 409, body: { error: 'conflict: a blind comparison is in progress; end or abandon it first' } };
    const other = () => ({ status: 409, body: { error: `conflict: restore point ${b.id} is not pending; restore point ${rp.id} is` } });
    if (method === 'GET') return state.blind ? blind : { body: rp ? pointView(rp) : null };
    if (path === '/api/restore-point') {
      if (state.blind) return blind;
      if (!['auto', 'validate', 'speaker'].includes(b.reason)) return { status: 400, body: { error: 'bad request: reason must be one of auto, validate, speaker' } };
      if (rp) {
        if (b.run && rp.run === b.run) { rp.live = true; return { body: pointView(rp) }; }
        return { status: 409, body: { error: `conflict: restore point ${rp.id}${rp.run ? ` of run ${rp.run}` : ''} (${rp.reason}) is pending: put it back (POST /api/restore-point/restore) or release it first` } };
      }
      if (!state.connected) return { status: 409, body: { error: 'conflict: the unit is not connected, so what it has cannot be recorded' } };
      if (state.peqStale) return { status: 409, body: { error: 'conflict: what the unit has cannot be recorded, so it could not be put back afterwards: the unit\'s EQ could not be read' } };
      const world = {};
      for (const pr of state.profiles) { const own = ownEQ(pr.name); if (own && pr.name !== state.profile) world[pr.name] = own; }
      api.restorePoint = { id: `rp${++pointSeq}`, at: new Date().toISOString(), reason: b.reason, run: b.run || '', ...unitEQ(), world, live: true };
      api.push({});
      return { body: pointView(api.restorePoint) };
    }
    if (path === '/api/restore-point/touch') {
      if (!rp || (b.id && b.id !== rp.id)) return { status: 409, body: { error: 'conflict: this run\'s restore point is not pending any more: what the unit had was put back or released meanwhile (the run was not heard from for too long, or it was done from another page)' } };
      rp.live = true;
      api.push({});
      return { body: { id: rp.id, live: true } };
    }
    if (path === '/api/restore-point/release') {
      if (!rp) return { body: { released: false } };
      if (b.id && b.id !== rp.id) return other();
      api.restorePoint = null;
      api.undoSnap = null;
      api.push({ undo: undefined });
      return { body: { released: true } };
    }
    if (path === '/api/restore-point/restore') {
      if (state.blind) return blind;
      if (!rp) return { body: { restored: false, pending: false, steps: [] } };
      if (b.id && b.id !== rp.id) return other();
      return { body: restoreThePoint(rp) };
    }
    return { status: 404, body: { error: 'not found' } };
  };
  // ---- undo: the gateway snapshots the variant and its EQ before each EQ or profile write ----
  let undoSeq = 0;
  const snapUndo = (what) => {
    api.undoSnap = { profile: state.profile, bypassed: state.bypassed, peq: state.peq, peqOff: state.peqOff, stash: api.stash };
    const bands = (state.peqOff ? api.stash : state.peq)?.length || 0;
    api.push({ undo: { id: ++undoSeq, what, at: new Date().toISOString(), profile: state.profile, bypassed: state.bypassed, bands, eqOff: state.peqOff } });
  };
  // ---- comparisons ----
  const active = () => api.compares.find((c) => c.active);
  const publish = () => {
    const c = active();
    if (!c) return api.push({ compare: undefined, blind: false, masked: undefined, profile: api.realProfile || state.profile });
    const blind = c.mode !== 'ab';
    if (!api.realProfile) api.realProfile = state.profile;
    api.push({ compare: { id: c.id, mode: c.mode, current: c.current || undefined, baseDb: c.base }, blind, volumeDb: blind ? c.base : c.base + (c.applied || 0), ...(blind ? { profile: '', peq: [], masked: ['profile', 'bypassed', 'peq', 'peqOff', 'delays', 'trims', 'volumeDb'] } : {}) });
  };
  const compareRoute = (method, p, b) => {
    if (p === '/api/volume') {
      const c = active();
      c.base = b.db !== undefined ? b.db : c.base + b.delta;
      publish();
      return { body: { volumeDb: c.base } };
    }
    const m = p.match(/^\/api\/compare(?:\/([^/]+))?(?:\/(\w+))?$/);
    const id = m[1] && decodeURIComponent(m[1]);
    if (!id) {
      if (method === 'GET') {
        const list = [...api.compares].reverse().map(compareView);
        return { body: { active: active() ? compareView(active()) : null, comparisons: list } };
      }
      // A labelled comparison in progress gives way to the new one; a blind or ABX test is refused.
      if (active() && active().mode !== 'ab') return { status: 409, body: { error: `conflict: the ${active().mode} test ${active().id} is still in progress; end or abandon it first` } };
      const n = b.contenders.length;
      if (n < 2 || n > 4) return { status: 400, body: { error: 'bad request: compare: give 2 to 4 contenders' } };
      if (b.mode === 'abx' && n !== 2) return { status: 400, body: { error: 'bad request: compare: ABX compares exactly two contenders' } };
      if (active()) active().active = false; // only once the new one is valid, as the gateway does
      const loud = b.contenders.map((ct, i) => -20 - (ct.profile === 'maple_a1_room' ? 0 : 0.6) - i * 0.01);
      const quiet = Math.min(...loud);
      const c = {
        id: `c${api.compares.length + 1}`, mode: b.mode || 'ab', active: true, created: '2026-11-10T20:00:00Z', contenders: b.contenders,
        seat: b.seat || { left: 'seatL', right: 'seatR' }, loud, pred: loud.map((l) => -(l - quiet)), trims: b.contenders.map(() => 0), ratings: b.contenders.map(() => 0),
        perm: b.mode === 'blind' ? b.contenders.map((_, i) => n - 1 - i) : b.contenders.map((_, i) => i), base: state.volumeDb, current: '',
        trials: b.mode === 'abx' ? Array.from({ length: b.trials || 10 }, (_, i) => ({ x: api.abxX[i % api.abxX.length], answer: -1 })) : null,
      };
      api.compares.push(c);
      publish();
      return { body: compareView(c) };
    }
    if (id === 'preview' && method === 'POST') {
      if (active() && active().mode !== 'ab') return { status: 409, body: { error: `conflict: the ${active().mode} test ${active().id} is in progress; end or abandon it first` } };
      const loud = b.contenders.map((ct, i) => -20 - (ct.profile === 'maple_a1_room' ? 0 : 0.6) - i * 0.01);
      const quiet = Math.min(...loud);
      const offsetDb = loud.map((l) => -(l - quiet));
      const curves = compareCurves(b.contenders.map((ct, i) => ({ label: 'ABCD'[i], contender: ct, offsetDb: offsetDb[i] })));
      return { body: { loudnessDb: loud, offsetDb, seat: b.seat || { left: 'seatL', right: 'seatR' }, curves } };
    }
    const c = api.compares.find((x) => x.id === id);
    if (!c) return { status: 404, body: { error: `not found: no comparison "${id}"` } };
    if (method === 'GET' && !m[2]) return { body: compareView(c) };
    if (method === 'GET' && m[2] === 'curves') {
      api.curvesAsked.push(id);
      if (c.mode !== 'ab' && c.active) return { status: 409, body: { error: `conflict: the ${c.mode} test ${id} is in progress, and its curves would tell which is which; they are shown once it ends` } };
      const slots = compareLabels(c).flatMap((label, slot) => (c.mode === 'abx' && slot === 2 ? [] : [{ label, i: c.perm[slot] }]));
      return { body: compareCurves(slots.map(({ label, i }) => ({ label, contender: c.contenders[i], offsetDb: c.pred[i] + c.trims[i] }))) };
    }
    if (method === 'DELETE') {
      api.compares = api.compares.filter((x) => x !== c);
      publish();
      return { body: { abandoned: id } };
    }
    // The listener's preference (an option, "none", or "" to take it back): a labelled comparison takes it after its
    // end too, a blind one only before the reveal, ABX never.
    if (m[2] === 'prefer' && method === 'POST') {
      if (c.mode === 'abx') return { status: 400, body: { error: 'bad request: compare: an ABX test is scored by its answers, not a preference' } };
      if (!c.active && c.mode !== 'ab') return { status: 409, body: { error: `conflict: comparison ${id} has ended: a ${c.mode} test's preference is given before the reveal` } };
      const l = String(b.label || '').trim();
      if (!l) delete c.prefer;
      else if (l.toLowerCase() === 'none') c.prefer = -1;
      else {
        const s = compareLabels(c).indexOf(l.toUpperCase());
        if (s < 0) return { status: 400, body: { error: `bad request: compare: no "${l}" in this comparison` } };
        c.prefer = c.perm[s];
      }
      return { body: compareView(c) };
    }
    if (!c.active) return { status: 409, body: { error: `conflict: comparison ${id} has ended` } };
    const slot = (label) => compareLabels(c).indexOf(String(label).toUpperCase());
    const trial = () => (c.trials || []).findIndex((t) => t.answer < 0);
    switch (m[2]) {
      case 'select': {
        const s = slot(b.label);
        if (s < 0) return { status: 400, body: { error: `bad request: compare: no "${b.label}" in this comparison` } };
        const i = c.mode === 'abx' && s === 2 ? c.trials[trial()].x : c.perm[s];
        c.current = compareLabels(c)[s];
        c.applied = c.pred[i] + c.trims[i];
        api.playing = c.contenders[i];
        publish();
        const out = { comparison: compareView(c), baseDb: c.base };
        if (c.mode === 'ab') Object.assign(out, { masterDb: c.base + c.applied, offsetDb: c.applied });
        return { body: out };
      }
      case 'trim': c.trims[c.perm[slot(b.label)]] = b.db; return { body: compareView(c) };
      case 'rate': c.ratings[c.perm[slot(b.label)]] = b.rating; return { body: compareView(c) };
      case 'abx':
        c.mode = 'abx';
        c.trials = Array.from({ length: b.trials || 10 }, (_, i) => ({ x: api.abxX[i % api.abxX.length], answer: -1 }));
        publish();
        return { body: compareView(c) };
      case 'answer': {
        c.trials[trial()].answer = b.answer === 'A' ? 0 : 1;
        if (c.current === 'X') c.current = '';
        if (trial() < 0) c.active = false;
        publish();
        return { body: compareView(c) };
      }
      case 'end': c.active = false; publish(); return { body: compareView(c) };
    }
    return { status: 404, body: { error: 'not found' } };
  };
  // ---- Library management, as the gateway answers it ----
  const bumpPrefs = () => api.push({ prefsRev: (state.prefsRev || 0) + 1 });
  const orphanItem = (kind, name, reason) => {
    const p = api.prefs;
    const notes = p.notes[kind]?.[name];
    const fav = (p.favourites[kind] || []).includes(name);
    if (!notes && !fav) return;
    p.orphans.push({ id: `o${p.orphans.length + 1}`, kind, name, favourite: fav, notes: notes || [], removed: new Date().toISOString(), reason });
    if (notes) delete p.notes[kind][name];
    if (p.favourites[kind]) p.favourites[kind] = p.favourites[kind].filter((n) => n !== name);
    bumpPrefs();
  };
  const moveItem = (kind, from, to) => {
    const p = api.prefs;
    if (p.notes[kind]?.[from]) { p.notes[kind][to] = p.notes[kind][from]; delete p.notes[kind][from]; }
    if (p.favourites[kind]?.includes(from)) p.favourites[kind] = p.favourites[kind].map((n) => (n === from ? to : n)).sort();
    bumpPrefs();
  };
  const hasProfile = (name) => state.profiles.some((p) => p.name === name);
  const manageRoute = (method, p, b) => {
    let m;
    if ((m = p.match(/^\/api\/measure\/([^/]+)$/))) {
      const id = decodeURIComponent(m[1]);
      const i = api.measurements.findIndex((x) => x.id === id);
      if (i < 0) return { status: 404, body: { error: `not found: no measurement "${id}"` } };
      if (b.name === undefined && b.archived === undefined) return { status: 400, body: { error: 'bad request: give a name and/or archived' } };
      const next = { ...api.measurements[i] };
      if (b.name !== undefined) {
        const name = String(b.name).trim();
        if (!name) return { status: 400, body: { error: 'bad request: give the measurement a name' } };
        if ([...name].length > 128) return { status: 400, body: { error: 'bad request: the name is longer than 128 characters' } };
        next.name = name;
      }
      if (b.archived !== undefined) { if (b.archived) next.archived = true; else delete next.archived; }
      api.measurements[i] = next;
      const { h, response, gateMs, distortion, ...view } = next;
      return { body: view };
    }
    if ((m = p.match(/^\/api\/measure-groups\/([^/]+)\/rename$/))) {
      const from = decodeURIComponent(m[1]).trim(), to = String(b.to || '').trim();
      const g = api.groups.find((x) => x.name === from);
      if (!g) return { status: 404, body: { error: `not found: no measurement group "${from}"` } };
      if (!to || to.includes('/')) return { status: 400, body: { error: 'bad request: give the group a name (no "/")' } };
      if (to !== from && api.groups.some((x) => x.name === to)) return { status: 409, body: { error: `conflict: there is already a measurement group "${to}"` } };
      g.name = to;
      return { body: g };
    }
    if ((m = p.match(/^\/api\/peq\/sets\/([^/]+)\/rename$/))) {
      const from = decodeURIComponent(m[1]).trim(), to = String(b.to || '').trim();
      const s = api.sets.find((x) => x.name === from);
      if (!s) return { status: 404, body: { error: `not found: no EQ set named "${from}"` } };
      if (!to) return { status: 400, body: { error: 'bad request: give the set a name' } };
      if (to !== from && api.sets.some((x) => x.name === to)) return { status: 409, body: { error: `conflict: there is already an EQ set "${to}"` } };
      s.name = to;
      moveItem('eqset', from, to);
      return { body: s };
    }
    if ((m = p.match(/^\/api\/mic\/cal\/([^/]+)$/)) && method === 'DELETE') {
      const id = decodeURIComponent(m[1]);
      if (!api.cals.some((c) => c.id === id)) return { status: 404, body: { error: `not found: no calibration "${id}"` } };
      api.cals = api.cals.filter((c) => c.id !== id);
      return { body: { deleted: id } };
    }
    if ((m = p.match(/^\/api\/prefs\/orphans(?:\/([^/]+)(\/restore)?)?$/))) {
      const pr = api.prefs;
      if (!m[1]) { pr.orphans = []; bumpPrefs(); return { body: { orphans: [] } }; }
      const id = decodeURIComponent(m[1]);
      const o = pr.orphans.find((x) => x.id === id);
      if (!o) return { status: 404, body: { error: `not found: no orphan "${id}"` } };
      if (m[2]) {
        const name = b.name || o.name;
        const exists = o.kind === 'profile' ? hasProfile(name) : o.kind === 'eqset' ? api.sets.some((s) => s.name === name) : o.kind === 'measurement' ? api.measurements.some((x) => x.id === name) : true;
        if (!exists) return { status: 404, body: { error: `not found: no ${o.kind} "${name}" to restore onto` } };
        pr.notes[o.kind][name] = [...(pr.notes[o.kind][name] || []), ...o.notes];
        if (o.favourite && pr.favourites[o.kind] && !pr.favourites[o.kind].includes(name)) pr.favourites[o.kind].push(name);
      }
      pr.orphans = pr.orphans.filter((x) => x !== o);
      bumpPrefs();
      return { body: pr };
    }
    if (blindNow()) return { status: 409, body: { error: 'conflict: a blind comparison is in progress; end it first' } };
    switch (p) {
      case '/api/profile/rename': {
        if (!hasProfile(b.from)) return { status: 404, body: { error: `not found: no profile "${b.from}"` } };
        if (hasProfile(b.to)) return { status: 409, body: { error: `conflict: a profile "${b.to}" exists` } };
        api.push({ profiles: state.profiles.map((x) => (x.name === b.from ? { ...x, name: b.to } : x)), profile: state.profile === b.from ? b.to : state.profile });
        moveItem('profile', b.from, b.to);
        return { body: state };
      }
      case '/api/profile/duplicate': {
        if (!hasProfile(b.name)) return { status: 404, body: { error: `not found: no profile "${b.name}"` } };
        let n = 2;
        while (hasProfile(`${b.name}_${n}`)) n++;
        api.push({ profiles: [...state.profiles, { ...state.profiles.find((x) => x.name === b.name), name: `${b.name}_${n}`, builtIn: false }] });
        return { body: state };
      }
      case '/api/profile/delete': {
        if (!hasProfile(b.name)) return { status: 404, body: { error: `not found: no profile "${b.name}"` } };
        if (state.profile === b.name) return { status: 409, body: { error: 'conflict: the active profile cannot be deleted' } };
        api.push({ profiles: state.profiles.filter((x) => x.name !== b.name) });
        orphanItem('profile', b.name, 'profile deleted');
        return { body: state };
      }
      case '/api/profile/import': case '/api/correct/install': case '/api/import/fir': {
        const name = b.name || b.profile?.name;
        if (!name) return { status: 400, body: { error: 'bad request: give the profile a name' } };
        if (hasProfile(name)) return { status: 409, body: { error: `conflict: a profile "${name}" exists` } };
        api.push({ profiles: [...state.profiles, { name, hasBypass: true, builtIn: false }] });
        return { body: p === '/api/correct/install' ? { name, profile: name } : state };
      }
    }
    return { status: 404, body: { error: 'not found' } };
  };
  const blindNow = () => Boolean(state.blind);
  const handle = (req, res, gated = false) => {
    const url = new URL(req.url, 'http://x');
    // Like the gateway (sameOriginJSON): every write must be JSON, a bodiless DELETE included.
    if (req.method !== 'GET' && req.method !== 'HEAD' && !/^application\/json\b/.test(req.headers['content-type'] || '')) {
      api.writes.push({ key: `REFUSED ${req.method} ${url.pathname}` });
      return json(res, 415, { error: 'writes must be sent as application/json' });
    }
    // Like the gateway (gateWrites): a write needing a class it does not allow goes no further. A route whose body
    // counts is read first and handed on whole.
    if (!gated && req.method !== 'GET' && req.method !== 'HEAD') {
      const route = writeRouteOf(req.method, url.pathname);
      const refuse = (body) => {
        const missing = writeClassesOf(req.method, url.pathname, body).filter((c) => !(state.writes || []).includes(c));
        if (!missing.length) return false;
        api.forbidden.push(`${req.method} ${url.pathname}`);
        json(res, 403, { error: refusal(missing), class: missing[0], classes: missing });
        return true;
      };
      if (route && WRITE_BODY[route.route]) {
        const chunks = [];
        req.on('data', (d) => chunks.push(d));
        req.on('end', () => {
          const buf = Buffer.concat(chunks);
          let body = {};
          try { body = JSON.parse(buf.toString() || '{}'); } catch { /* the handler refuses it */ }
          if (refuse(body)) return;
          handle(Object.assign(Readable.from(buf.length ? [buf] : []), { method: req.method, url: req.url, headers: req.headers }), res, true);
        });
        return;
      }
      if (refuse({})) return;
    }
    if (req.headers['x-odx-run']) api.tagged.push(`${req.method} ${url.pathname} ${req.headers['x-odx-run']}`);
    if (url.pathname === '/api/restore-point' || url.pathname.startsWith('/api/restore-point/')) {
      if (opts.restorePoint === false) { // an older gateway
        api.notOffered.push(`${req.method} ${url.pathname}`);
        // As Go's mux answers a path it has no route for when "GET /" serves the pages: 405 for a POST, the
        // page itself (here: nothing) for a GET.
        res.writeHead(req.method === 'GET' ? 404 : 405, { 'content-type': 'text/plain' });
        return res.end(req.method === 'GET' ? '404 page not found\n' : 'Method Not Allowed\n');
      }
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = body ? JSON.parse(body) : {};
        const key = `${req.method} ${url.pathname}`;
        if (req.method !== 'GET') api.writes.push({ key, body: b });
        const canned = api.replies[key];
        if (canned) return setTimeout(() => json(res, canned.status, canned.body), api.delayMs);
        const out = restoreRoute(req.method, url.pathname, b);
        setTimeout(() => json(res, out.status || 200, out.body), api.delayMs);
      });
      return;
    }
    if (url.pathname === '/api/state') return json(res, 200, state);
    if (url.pathname === '/api/events') {
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-store' });
      res.write(`event: state\ndata: ${JSON.stringify(state)}\n\n`);
      streams.add(res);
      req.on('close', () => streams.delete(res));
      return;
    }
    if (url.pathname === '/api/levels') {
      api.levelsOpen++;
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-store' });
      res.write(`event: levels\ndata: ${JSON.stringify(api.levels)}\n\n`);
      req.on('close', () => api.levelsOpen--);
      levelStreams.add(res);
      req.on('close', () => levelStreams.delete(res));
      return;
    }
    if (url.pathname === '/api/stream' && req.method === 'GET') {
      if (opts.streamError) return json(res, 502, { error: 'volumio: Get "http://192.0.2.139:3000/api/v1/getState": connection refused' });
      return json(res, 200, api.stream);
    }
    const streamCmd = url.pathname.match(/^\/api\/stream\/(play|pause|stop|toggle|next|prev)$/);
    if (streamCmd && req.method === 'POST') {
      const cmd = streamCmd[1];
      api.writes.push({ key: `POST ${url.pathname}`, body: {} });
      if (cmd === 'toggle') api.stream.status = api.stream.status === 'play' ? 'pause' : 'play';
      else if (cmd !== 'next' && cmd !== 'prev') api.stream.status = cmd;
      return json(res, 200, { sent: cmd });
    }
    if (url.pathname === '/api/status') {
      return json(res, 200, { model: 'Pre-8', osRevision: '1.4.177', fwRevision: '1.18', ip: '192.0.2.231', sampleRateKHz: 192, dacFilter: '40', fanRpm: 1419, diskUsedPct: 46, digitalBoard: { SV5D: 5.07 }, analogueBoard: { S1V2: 1.21 } });
    }
    if (url.pathname === '/api/measure' && req.method === 'GET') {
      return json(res, 200, { setup: api.setup, connected: api.setup, running: api.running, stage: api.stage, maxSweepDb: -20, measurements: api.measurements.map(({ h, response, gateMs, ...m }) => m) });
    }
    const view = url.pathname.match(/^\/api\/measure\/([^/]+)\/(waterfall|spectrogram|detail|response|decay)$/);
    if (view && req.method === 'GET') {
      api.gets.push(url.pathname + url.search);
      const m = api.measurements.find((x) => x.id === decodeURIComponent(view[1]));
      if (!m) return json(res, 404, { error: 'not found' });
      const out = analysisView(view[2], m, url.searchParams, api.sets, state.peq);
      return json(res, out.error ? out.status : 200, out.error ? { error: out.error } : out);
    }
    const one = url.pathname.match(/^\/api\/measure\/([^/]+)(\/wav)?$/);
    if (one && req.method === 'GET') {
      const m = api.measurements.find((x) => x.id === decodeURIComponent(one[1]));
      if (!m) return json(res, 404, { error: 'not found' });
      if (one[2]) {
        res.writeHead(200, { 'content-type': 'audio/wav' });
        return res.end('RIFF....WAVEfmt ');
      }
      api.gets.push(url.pathname + url.search);
      const gate = Number(url.searchParams.get('gate')) || m.gateMs;
      const { h, ...rest } = m;
      return json(res, 200, url.searchParams.get('h') === '0' ? { ...rest, gateMs: gate } : { ...m, gateMs: gate });
    }
    if (url.pathname === '/api/mic/cal' && req.method === 'GET') return json(res, 200, { cals: api.cals });
    if (url.pathname === '/api/mic/cal' && req.method === 'POST') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = JSON.parse(body);
        api.writes.push({ key: 'POST /api/mic/cal', body: b });
        const serial = (b.text.match(/SERNO:\s*(\w+)/) || [])[1];
        const sens = (b.text.match(/Sens Factor\s*=\s*([-.\d]+)/) || [])[1];
        const angle = b.angle ?? (/90/.test(b.fileName || '') ? 90 : 0);
        const id = `${serial || (b.fileName || 'cal').replace(/\.txt$/, '')}-${angle}`;
        const c = { id, name: b.name || b.fileName, fileName: b.fileName, angle, serial, sensFactorDb: sens === undefined ? undefined : Number(sens), points: 3, lowHz: 10, highHz: 20000 };
        api.cals = [...api.cals.filter((x) => x.id !== id), c].sort((x, y) => (x.id < y.id ? -1 : 1));
        json(res, 200, c);
      });
      return;
    }
    if (url.pathname === '/api/sweep' && req.method === 'GET') {
      api.gets.push(url.pathname + url.search);
      const q = url.searchParams;
      const num = (k, d) => (q.has(k) ? Number(q.get(k)) : d);
      const params = { fs: num('fs', 48000), from: num('from', 20), to: num('to', 20000), seconds: num('seconds', 5), fadeIn: 0.05, fadeOut: 0.02, silence: num('silence', 0.5), tail: num('tail', 1), levelDb: num('level', -6), marker: q.get('marker') === 'true' };
      if (params.seconds < 1 || params.seconds > 30 || params.levelDb > 0) return json(res, 400, { error: 'bad request: sweep: length outside 1–30 s' });
      const sweepStart = params.silence + (params.marker ? 0.53 : 0);
      return json(res, 200, { params, duration: params.seconds, sweepStart, total: sweepStart + params.seconds + params.tail, rates: [44100, 48000, 88200, 96000] });
    }
    if (url.pathname === '/api/sweep.wav' && req.method === 'GET') {
      api.gets.push(url.pathname + url.search);
      return res.writeHead(200, { 'content-type': 'audio/wav' }) && res.end(toneWAV(Number(url.searchParams.get('fs')) || 48000, 0.25));
    }
    // ---- the closed loop: the gateway's microphone, automatic measurement, music, live transfer function ----
    if (url.pathname === '/api/capture/devices') {
      return api.capture.error ? json(res, 503, { error: api.capture.error }) : json(res, 200, api.capture);
    }
    if (url.pathname === '/api/music' && req.method === 'GET') {
      const dir = url.searchParams.get('path') || '';
      const l = api.music[dir];
      return l ? json(res, 200, { dir, parent: dir.includes('/') ? dir.slice(0, dir.lastIndexOf('/')) : '', entries: l, ffmpeg: true })
        : json(res, 404, { error: `not found: no such file in the music folder: ${dir}` });
    }
    if (url.pathname === '/api/live' && req.method === 'GET') return json(res, 200, { capture: !api.capture.error, ...(api.capture.error ? { captureProblem: api.capture.error } : {}), music: true, streamer: true, session: api.live });
    if (url.pathname === '/api/live/snapshots') {
      if (!api.live) return json(res, 404, { error: 'not found: no live measurement' });
      return json(res, 200, { id: api.live.id, running: api.live.running, events: api.live.events, states: api.live.states.map((s) => ({ ...s, curves: api.snapshotCurves[s.key] || liveCurves(-6) })) });
    }
    if (url.pathname === '/api/live/events') {
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-store' });
      res.write(`event: live\ndata: ${JSON.stringify({ session: api.live })}\n\n`);
      liveStreams.add(res);
      req.on('close', () => liveStreams.delete(res));
      return;
    }
    // Playback through the streamer: POST /api/play answers once playing (as the gateway does), and the session ends
    // api.playMs later; GET /api/play shows it active until then, then as last.
    if (url.pathname === '/api/play' && req.method === 'GET') {
      api.gets.push(url.pathname);
      return json(res, 200, { streamer: true, capture: true, music: true, maxSweepDb: -20, maxNoiseDb: -25, ...(api.play.active ? { active: api.play.active } : {}), ...(api.play.last ? { last: api.play.last } : {}) });
    }
    if ((url.pathname === '/api/play' || url.pathname === '/api/play/stop') && req.method === 'POST') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = body ? JSON.parse(body) : {};
        const key = `POST ${url.pathname}`;
        api.writes.push({ key, body: b });
        const r = api.replies[key];
        if (r) return json(res, r.status, r.body);
        const end = (stage) => { if (api.play.active) { api.play.last = { ...api.play.active, stage }; api.play.active = null; } clearTimeout(api.play.timer); };
        if (url.pathname === '/api/play/stop') { const was = !!api.play.active; end('ended'); return json(res, 200, { stopped: was }); }
        api.play.active = { id: `p${++api.seq}`, owner: 'play', kind: b.kind, side: b.side, stage: 'playing', hold: !!b.hold, complete: false };
        // A held playback waits in "played" for its release (POST /api/play/stop), as the gateway's does.
        api.play.timer = setTimeout(() => { api.play.active.complete = true; if (b.hold) api.play.active.stage = 'played'; else end('ended'); }, api.playMs);
        return json(res, 200, api.play.active);
      });
      return;
    }
    if (['/api/measure/auto', '/api/live', '/api/live/stop', '/api/live/mic/resume', '/api/validate/now'].includes(url.pathname) && req.method === 'POST') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = body ? JSON.parse(body) : {};
        const key = `POST ${url.pathname}`;
        api.writes.push({ key, body: b });
        const r = api.replies[key];
        if (r) return setTimeout(() => json(res, r.status, r.body), api.delayMs);
        if (url.pathname === '/api/live') {
          const browser = b.mic === 'browser';
          // source "streamer": what a network player plays is measured; there is no path.
          const path = b.path || '';
          const over = { title: b.source === 'streamer' ? 'what is playing' : path.split('/').pop().replace(/\.[^.]+$/, ''), path, side: b.side === 'L' || b.side === 'R' ? b.side : 'LR', inputs: b.side === 'L' || b.side === 'R' ? 1 : 2, device: browser ? `browser: ${b.device}` : b.device };
          // The browser's microphone: the session waits for it, and only this answer carries the token.
          if (browser) Object.assign(over, { mic: 'browser', micGraceSeconds: 120, stage: 'waiting for the browser\'s microphone', status: { locked: false, captured: 0 } });
          api.pushLive(liveSession(over));
          if (!browser) return json(res, 200, api.live);
          api.mic.token = `tok${++api.seq}`;
          return json(res, 200, { ...api.live, micToken: api.mic.token });
        }
        if (url.pathname === '/api/live/mic/resume') {
          // As the gateway: a fresh token only while the running session's browser microphone is away.
          const l = api.live;
          if (!l || !l.running || l.mic !== 'browser') return json(res, 409, { error: 'conflict: no live measurement with the browser\'s microphone is running' });
          if (api.mic.sockets.size) return json(res, 409, { error: 'conflict: a microphone is connected to this live measurement (on another page or device?)' });
          if (!l.micAway) return json(res, 409, { error: 'conflict: the live measurement\'s microphone is not away: it has not connected yet' });
          api.mic.token = `tok${++api.seq}`;
          return json(res, 200, { ...l, micToken: api.mic.token });
        }
        if (url.pathname === '/api/live/stop') {
          if (!api.live || !api.live.running) return json(res, 200, { stopped: false });
          api.mic.token = null;
          api.closeMic(); // the session's end closes the microphone's socket
          api.pushLive({ ...api.live, running: false, stored: ['live1'], states: api.live.states.map((s, i) => ({ ...s, current: false, measurements: [`live${i + 1}`] })) });
          return json(res, 200, { stopped: true, session: api.live });
        }
        const sides = b.side === 'L' ? ['L'] : b.side === 'R' ? ['R'] : ['L', 'R'];
        const ms = sides.map((side) => {
          const name = !b.name ? `auto ${side}` : sides.length > 1 ? `${b.name} ${side}` : b.name;
          const m = { ...sampleMeasurement(), id: `auto${++api.seq}`, name, channel: side === 'L' ? -1 : -2, origin: 'recording', method: 'farina', levelDb: 0, micPeakDbfs: -12.5,
            at: new Date().toISOString(), recording: { sweep: b.sweep, sampleRate: 48000, bits: 24, sweepAt: 1.874, via: 'streamer', device: 'Umik-1  Gain: 18dB', cal: b.cal, distortionWindowMs: 100, noiseDb: api.noisy && api.noisy.test(name) ? -48 : -72 }, context: { purpose: b.purpose || 'design', subject: b.subject, tag: b.tag, source: 'streaming', volumeDb: b.levelDb, chain: 'profile', eq: 'applied', ...playedContext(), ...(b.target ? { target: { ...b.target, ...(presetOf(b.target.id) ? { id: presetOf(b.target.id).id, name: presetOf(b.target.id).name } : {}) } } : {}) } };
          api.measurements.unshift(m);
          const { h, ...view } = m;
          return view;
        });
        setTimeout(() => json(res, 200, { measurements: ms }), api.autoMs);
      });
      return;
    }
    if (url.pathname === '/api/measure/recording' && req.method === 'POST') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = JSON.parse(body);
        api.writes.push({ key: 'POST /api/measure/recording', body: b });
        const r = api.replies['POST /api/measure/recording'];
        if (r) return json(res, r.status, r.body);
        const cal = api.cals.find((c) => c.id === b.cal);
        // Stored with the measurement and served, as the gateway does, only at /api/measure/{id}/distortion.
        const points = [];
        for (let f = 20; f <= 10000; f *= 2 ** (1 / 12)) {
          const h2 = -50 + 10 * Math.exp(-f / 60), h3 = -62 + 8 * Math.exp(-f / 60);
          const pct = (...dbs) => 100 * Math.sqrt(dbs.reduce((a, d) => a + 10 ** (d / 10), 0));
          points.push({ hz: f, fundDb: -30, h: [h2, h3, null, null], noise: [-90, -90, null, null], thdPct: pct(h2, h3), thdNoisePct: pct(-90, -90) });
        }
        const distortion = { fs: 48000, sweep: { startHz: 20, rateS: 0.7 }, topHz: 20000, smoothOct: 1 / 3, orders: [2, 3, 4, 5], harmonics: [], points };
        const m = {
          ...sampleMeasurement(), id: `rec${api.measurements.length + 1}`, name: b.name, channel: b.channel, origin: 'recording', method: 'farina', levelDb: 0, micPeakDbfs: -14.2,
          recording: { sweep: b.sweep, sampleRate: 48000, bits: 32, float: true, sweepAt: 1.234, cal: b.cal || undefined, calName: cal && cal.name, splOffsetDb: cal && cal.sensFactorDb !== undefined ? 107.4 : undefined, distortionWindowMs: 100 },
          distortion, at: new Date().toISOString(), context: { purpose: b.purpose || "design", tag: b.tag, profile: state.profile, eqSet: "custom", bands: state.peq, volumeDb: state.volumeDb, chain: "profile", eq: "applied" },
        };
        api.measurements.unshift(m);
        const { h, distortion: _, ...view } = m;
        json(res, 200, view);
      });
      return;
    }
    const dist = url.pathname.match(/^\/api\/measure\/([^/]+)\/distortion$/);
    if (dist && req.method === 'GET') {
      api.gets.push(url.pathname + url.search);
      const m = api.measurements.find((x) => x.id === decodeURIComponent(dist[1]));
      if (!m) return json(res, 404, { error: 'not found' });
      if (!m.distortion) return json(res, 404, { error: `not found: measurement "${m.id}" has no raw sweep data` });
      return json(res, 200, { id: m.id, ...m.distortion });
    }
    if (url.pathname === '/api/import/measurement' && req.method === 'POST') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = JSON.parse(body);
        api.writes.push({ key: 'POST /api/import/measurement', body: b });
        const m = { ...sampleMeasurement(), id: `imp${api.measurements.length + 1}`, name: b.name, channel: b.channel, origin: 'import', levelDb: 0 };
        api.measurements.unshift(m);
        const { h, ...view } = m;
        json(res, 200, view);
      });
      return;
    }
    if ((url.pathname === '/api/roomeq/preview' || url.pathname === '/api/roomeq/apply') && req.method === 'POST') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = JSON.parse(body);
        api.writes.push({ key: `POST ${url.pathname}`, body: b });
        const canned = api.replies[`POST ${url.pathname}`];
        if (canned) return json(res, canned.status, canned.body || { error: 'bad request: canned failure' });
        // api.residualDb, when set, is how far (dB) a preview of sweeps named "… target N …" reads from its target:
        // the room after a target match.
        const near = api.residualDb !== undefined && [b.left, b.right].some((id) => /target \d/.test((api.measurements.find((m) => m.id === id) || {}).name || ''));
        const side = (id, ch) => {
          const before = [], after = [];
          for (let f = 20; f <= 600; f *= 2 ** (1 / 24)) {
            const target = f <= 60 ? 4 : f >= 300 ? 0 : 4 * (1 - Math.log2(f / 60) / Math.log2(5));
            const peak = 10 * Math.exp(-((Math.log2(f / 39)) ** 2) / 0.02) + 9 * Math.exp(-((Math.log2(f / 90)) ** 2) / 0.02);
            const db = near ? target + api.residualDb : peak;
            before.push({ hz: f, db, target }); after.push({ hz: f, db: Math.min(db, target + 0.7), target });
          }
          const s = { channel: ch, measurement: id, levelDb: -28.4, bands: [{ Fc: 39, dB: -5.5, Q: 4.3, channel: ch }, { Fc: 90, dB: -6, Q: 6, channel: ch }], before, after };
          if (b.maxBoostDb > 0) { // a wide dip filled, a narrow one and one below the extension left alone
            s.bands.push({ Fc: 120, dB: Math.min(b.maxBoostDb, 2.5), Q: 2, channel: ch });
            s.skipped = [{ hz: 30, excessDb: -9, spreadDb: 0, reason: 'rolloff' }, { hz: 50, excessDb: -8.5, spreadDb: 0, reason: 'narrow' }];
            s.extensionHz = 36;
          }
          return s;
        };
        const sides = [];
        if (b.group) {
          const g = api.groups.find((x) => x.name === b.group);
          if (!g) return json(res, 404, { error: `not found: no measurement group "${b.group}"` });
          for (const [ids, ch] of [[g.left, 'L'], [g.right, 'R']]) {
            if (!ids.length) continue;
            const s = side('', ch);
            delete s.measurement;
            const spread = (hz) => 0.8 + 3 * Math.exp(-((Math.log2(hz / 141)) ** 2) / 0.01);
            sides.push({ ...s, group: g.name, members: ids, before: s.before.map((p) => ({ ...p, spreadDb: spread(p.hz) })), after: s.after.map((p) => ({ ...p, spreadDb: spread(p.hz) })), skipped: [{ hz: 141, excessDb: 2.1, spreadDb: 3.7, reason: 'spread' }] });
          }
        }
        if (b.left) sides.push(side(b.left, 'L'));
        if (b.right) sides.push(side(b.right, 'R'));
        if (!sides.length) return json(res, 400, { error: 'bad request: name a left or right room measurement' });
        json(res, 200, url.pathname.endsWith('apply') ? { sides, bands: sides.flatMap((s) => s.bands) } : { sides });
      });
      return;
    }
    if (url.pathname === '/api/audition' && req.method === 'GET') {
      // auditionGetDelays: the next reads answer that many ms late, with the state as it was when they were asked.
      const late = (api.auditionGetDelays || []).shift();
      const now = JSON.parse(JSON.stringify(api.audition));
      if (late) { setTimeout(() => json(res, 200, now), late); return; }
      return json(res, 200, now);
    }
    if (url.pathname.startsWith('/api/audition') && req.method === 'POST') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = body ? JSON.parse(body) : {};
        const key = `POST ${url.pathname}`;
        api.writes.push({ key, body: b });
        const canned = api.replies[key];
        if (canned) return json(res, canned.status, canned.body || { error: 'conflict: canned failure' });
        const a = api.audition;
        const brief = () => ({ state: 'running', playing: api.audition.playing, profile: api.audition.profile });
        switch (url.pathname) {
          case '/api/audition': {
            if (a.state !== 'off') return json(res, 409, { error: 'conflict: an audition is already running' });
            if (!a.ready.ok) return json(res, 409, { error: `conflict: ${a.ready.why}` });
            const sides = ['L', 'R'].map((side) => {
              const pts = (f) => { const out = []; for (let hz = 20; hz <= 20000; hz *= 2 ** (1 / 12)) out.push({ hz, db: f(hz) }); return out; };
              return { side, measurement: side === 'L' ? b.left : b.right, output: side === 'L' ? 2 : 3, lowHz: 312.5, levelDb: -27.3,
                measured: pts((f) => 3 * Math.sin(Math.log2(f))), target: pts(() => 0).filter((p) => p.hz >= 312.5),
                candidate: pts((f) => (f < 312.5 ? 3 * Math.sin(Math.log2(f)) : 0.2)), installed: pts((f) => 1.5 * Math.sin(Math.log2(f))) };
            });
            api.audition = { state: 'running', playing: 'installed', profile: state.profile, outputs: { left: 2, right: 3 }, gainDb: -2.5,
              peaks: { installedDb: -0.4, candidateDb: 2.5 }, eq: 'gateway', eqBands: 1, sides, leaseMs: a.leaseMs, ready: { ok: false, why: 'an audition is running' } };
            api.push({ audition: brief() });
            return json(res, 200, api.audition);
          }
          case '/api/audition/select':
            if (a.state !== 'running') return json(res, 409, { error: 'conflict: no audition is running' });
            if (b.play !== 'installed' && b.play !== 'candidate') return json(res, 400, { error: 'bad request: play is "installed" or "candidate"' });
            a.playing = b.play;
            api.push({ audition: brief() });
            return json(res, 200, a);
          case '/api/audition/keepalive':
            if (a.state !== 'running') return json(res, 409, { error: 'conflict: no audition is running' });
            return json(res, 200, a);
          case '/api/audition/stop':
            if (a.state === 'running') api.endAudition('stopped by the listener');
            return json(res, 200, api.audition);
        }
        json(res, 404, { error: 'not found' });
      });
      return;
    }
    if (url.pathname === '/api/correct/preview' && req.method === 'POST') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = JSON.parse(body);
        api.writes.push({ key: 'POST /api/correct/preview', body: b });
        const side = (id, output) => {
          const measured = [], corrected = [], gain = [];
          for (let f = 20; f <= 20000; f *= 2 ** (1 / 24)) {
            const m = 3 * Math.sin(Math.log2(f)); const g = f < 312.5 ? 1.5 : Math.max(-20, Math.min(3, -m));
            measured.push({ hz: f, db: m }); gain.push({ hz: f, db: g }); corrected.push({ hz: f, db: m + g });
          }
          const sd = { measurement: id, output, lowHz: 312.5, levelDb: -27.3, measured, corrected, gain, engine: b.engine || 'ours' };
          if (b.engine === 'room') { // correct.DesignRoom's shape: a target, what it stacks on, its own figures
            const r = b.room || {};
            const lo = r.lowHz || 20, hi = r.highHz || 500;
            sd.lowHz = lo;
            sd.target = measured.map((p) => ({ hz: p.hz, db: p.hz < 60 ? 4 : p.hz < 300 ? 4 * (1 - Math.log2(p.hz / 60) / Math.log2(5)) : 0 }));
            sd.notes = ['Stacked on profile "maple_a1_room"\'s filter on output ' + output + ', which the seat was measured through: the filter installed does both.'];
            sd.room = { base: 'maple_a1_room', positions: [id, ...((r.positions || {})[output % 2 ? 'right' : 'left'] || [])], highHz: hi, extensionHz: 24, notFilled: [{ hz: 123, db: -12.2, target: 2 }] };
            if (r.phase && r.phase.on) sd.room.phase = { strength: 0.79, maxStrength: 0.79, advanceMs: 4.17, agreement: 1, excessBeforeMs: 1.91, excessAfterMs: 1.01, preRing: { preEnergyDb: -40, limitDb: -25, pass: true }, filterPreRing: { preEnergyDb: -28, limitDb: -25, pass: true } };
          }
          return sd;
        };
        if (b.engine === 'room' && b.params) return json(res, 400, { error: 'bad request: params are the speaker correction\'s settings; the room engine takes room' });
        const sides = [];
        if (b.left) sides.push(side(b.left, (b.outputs && b.outputs.left) || 2));
        if (b.right) sides.push(side(b.right, (b.outputs && b.outputs.right) || 3));
        if (!sides.length) return json(res, 400, { error: 'bad request: name a left or right measurement' });
        json(res, 200, { sides });
      });
      return;
    }
    if (url.pathname === '/api/measure/sweep' && req.method === 'POST') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = JSON.parse(body);
        api.writes.push({ key: 'POST /api/measure/sweep', body: b });
        const failed = api.sweepFail && api.sweepFail(b); // a test's way to make one sweep fail: {status, error}
        if (failed) return json(res, failed.status, { error: failed.error });
        if (!api.setup) return json(res, 409, { error: 'unit is not in setup mode' });
        if (b.levelDb > -20) return json(res, 400, { error: 'sweep level -10.0 dB is above the -20.0 dB ceiling' });
        api.running = true; api.stage = 'play';
        setTimeout(() => {
          api.running = false; api.stage = '';
          const m = { ...sampleMeasurement(), id: `m${++api.seq}`, name: b.name, channel: b.channel, levelDb: b.levelDb, filter: b.filter || undefined, at: new Date().toISOString(), context: { purpose: b.purpose || "design", tag: b.tag, profile: state.profile, eqSet: "custom", volumeDb: b.levelDb, chain: { flat: "flat", profile: "profile-fir" }[b.filter] || "driver", eq: "unverified", filterProfile: b.filter === "profile" ? (b.filterProfile || state.profile) : undefined, outputs: b.filterChannels } };
          api.measurements.unshift(m);
          const { h, ...view } = m;
          json(res, 200, view);
        }, api.sweepMs);
      });
      return;
    }
    if (url.pathname === '/api/measurements' && req.method === 'GET') {
      api.gets.push(url.pathname + url.search);
      const q = url.searchParams;
      if (q.get('purpose') && !['design', 'validation'].includes(q.get('purpose'))) return json(res, 400, { error: 'bad request: purpose must be "design" or "validation"' });
      const hits = api.measurements.filter((m) => {
        const c = m.context;
        for (const k of ['profile', 'eqSet', 'purpose', 'tag']) if (q.get(k) && (!c || c[k] !== q.get(k))) return false;
        if (q.get('since') && m.at < q.get('since')) return false;
        if (q.get('until') && m.at > q.get('until')) return false;
        return true;
      }).map(({ h, response, gateMs, distortion, ...m }) => m);
      // Sessions as the gateway forms them: consecutive (oldest first) in one context, no pause over the gap.
      const gap = (Number(q.get('gap')) || 30) * 60e3;
      const key = (m) => (m.context ? [m.context.profile, m.context.bypassed, m.context.eqSet, m.context.tag].join('|') : '');
      const sessions = [];
      for (const m of [...hits].reverse()) {
        let s = sessions[sessions.length - 1];
        if (!s || s.key !== key(m) || new Date(m.at) - new Date(s.to) > gap) {
          const c = m.context || {};
          s = { key: key(m), id: `s-${m.id}`, from: m.at, to: m.at, profile: c.profile, eqSet: c.eqSet, tag: c.tag, known: !!m.context, purposes: [], count: 0, ids: [], left: [], right: [], both: [], validated: false, validationLeft: [], validationRight: [], validationBoth: [] };
          sessions.push(s);
        }
        s.to = m.at; s.count++; s.ids.push(m.id);
        (m.channel === -3 ? s.both : m.channel === -1 || (m.channel >= 0 && m.channel % 2 === 0) ? s.left : s.right).push(m.id);
        if (m.context && !s.purposes.includes(m.context.purpose)) s.purposes.push(m.context.purpose);
        s.validated = s.validated || (m.context && m.context.purpose === 'validation');
        if (m.context && m.context.purpose === 'validation' && m.channel < 0) (m.channel === -3 ? s.validationBoth : m.channel === -1 ? s.validationLeft : s.validationRight).push(m.id);
      }
      return json(res, 200, { measurements: hits, sessions: sessions.reverse().map(({ key, ...s }) => s), gapMin: gap / 60e3 });
    }
    // ---- Library › Runs (workstream A): GET /api/runs -----------------------------------------------------------
    // opts.runs (or api.runs) as the gateway would list them; otherwise the runs stored with the measurements
    // (context.run), as the gateway lists recorded ones. Filters as the gateway's: kind, and a context field matched
    // by any sweep; scores=0 leaves the scores out. api.runsError makes it fail.
    if (url.pathname === '/api/runs' && req.method === 'GET') {
      api.gets.push(url.pathname + url.search);
      if (api.runsError) return json(res, 500, { error: api.runsError });
      const q = url.searchParams;
      const kinds = ['auto', 'validate', 'speaker', 'manual', 'loop', 'compare', 'live', 'import'];
      if (q.get('kind') && !kinds.includes(q.get('kind'))) return json(res, 400, { error: `bad request: kind must be one of ${kinds.join(', ')}` });
      const byId = new Map(api.measurements.map((m) => [m.id, m]));
      let runs = api.runs || opts.runs || storedRuns(api.measurements);
      runs = runs.filter((r) => {
        if (q.get('kind') && r.kind !== q.get('kind')) return false;
        for (const k of ['profile', 'eqSet', 'purpose', 'tag']) {
          if (q.get(k) && !r.sweeps.some((s) => byId.get(s.id)?.context?.[k] === q.get(k))) return false;
        }
        return true;
      });
      if (q.get('scores') === '0') runs = runs.map(({ score, ...r }) => r);
      return json(res, 200, { runs });
    }
    // ---- end of Library › Runs ------------------------------------------------------------------------------------
    if (url.pathname === '/api/validate' && req.method === 'GET') {
      api.gets.push(url.pathname + url.search);
      const canned = api.replies['GET /api/validate'];
      if (canned) return json(res, canned.status, canned.body);
      const q = url.searchParams;
      let left = (q.get('left') || '').split(',').filter(Boolean), right = (q.get('right') || '').split(',').filter(Boolean);
      const both = (q.get('both') || '').split(',').filter(Boolean); // both speakers together (channel -3), a part of its own
      if (q.get('group')) {
        const g = api.groups.find((x) => x.name === q.get('group'));
        if (!g) return json(res, 404, { error: `not found: no measurement group "${q.get('group')}"` });
        left = g.left; right = g.right;
      }
      if (!left.length && !right.length && !both.length) return json(res, 400, { error: 'bad request: name the validation measurements: group, or left, right and/or both IDs' });
      const missing = [...left, ...right, ...both].find((id) => !api.measurements.some((m) => m.id === id));
      if (missing) return json(res, 404, { error: `not found: no measurement "${missing}"` });
      const sided = [...left, ...right].find((id) => api.measurements.find((m) => m.id === id).channel === -3);
      if (sided) return json(res, 400, { error: `bad request: ${sided} measured both speakers together (L+R): the report checks it as both, not as a left or right position` });
      if (q.get('target') && q.get('targetSet')) return json(res, 400, { error: 'bad request: give a target or a targetSet, not both' });
      if (q.get('target') && !presetOf(q.get('target'))) return json(res, 400, { error: `bad request: no target "${q.get('target')}"` });
      if (q.get('targetSet') && !api.sets.some((s) => s.name === q.get('targetSet'))) return json(res, 404, { error: `not found: no EQ set named "${q.get('targetSet')}"` });
      return json(res, 200, validationReport(left, right, q, api.sets, { rollOffHz: api.rollOffHz, both })); // rollOffHz: workstream B
    }
    if (url.pathname === '/api/roomeq/targets' && req.method === 'GET') {
      api.gets.push(url.pathname);
      return json(res, 200, { presets: ROOMEQ_PRESETS });
    }
    if (url.pathname === '/api/roomeq/targets/import' && req.method === 'POST') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = JSON.parse(body);
        api.writes.push({ key: 'POST /api/roomeq/targets/import', body: b });
        // roomeq.ParseCurve's rules, as far as the page's tests need them.
        const points = [];
        const lines = String(b.text || '').split(/\r?\n/);
        for (let n = 0; n < lines.length; n++) {
          const s = lines[n].trim();
          if (!s || '*#;'.includes(s[0])) continue;
          const f = s.split(/[\s,;]+/);
          const hz = Number(f[0]);
          if (!Number.isFinite(hz) || f[0] === '') continue;
          const db = Number(f[1]);
          if (f.length < 2 || !Number.isFinite(db)) return json(res, 400, { error: `bad request: roomeq: line ${n + 1}: no level after ${hz} Hz` });
          if (points.length && !(hz > points.at(-1).hz)) return json(res, 400, { error: `bad request: roomeq: line ${n + 1}: frequencies must ascend (${hz} Hz after ${points.at(-1).hz} Hz)` });
          points.push({ hz, db });
        }
        if (points.length < 2) return json(res, 400, { error: 'bad request: roomeq: a target curve needs at least 2 points' });
        json(res, 200, { points });
      });
      return;
    }
    if (url.pathname === '/api/peq/limits' && req.method === 'GET') {
      return json(res, 200, { fcMinHz: 10, fcMaxHz: 24000, gainMinDb: -24, gainMaxDb: 24, qMin: 0.1, qMax: 30, channels: ['', 'L', 'R'] });
    }
    if (url.pathname === '/api/measure-groups' && req.method === 'GET') {
      return json(res, 200, { groups: api.groups });
    }
    const grp = url.pathname.match(/^\/api\/measure-groups\/([^/]+)(\/average)?$/);
    if (grp && req.method === 'GET' && grp[2]) {
      api.gets.push(url.pathname + url.search);
      const g = api.groups.find((x) => x.name === decodeURIComponent(grp[1]));
      if (!g) return json(res, 404, { error: 'not found: no measurement group' });
      const hz = logGrid(20, 20000, 160);
      const sides = [[g.left, 'L', 0], [g.right, 'R', 1.5]].filter(([ids]) => ids.length).map(([ids, channel, off]) => {
        const db = hz.map((f) => r2(-30 + off + 10 * Math.exp(-(Math.log2(f / 40) ** 2) / 0.03)));
        const sd = hz.map((f) => r2(0.8 + 3 * Math.exp(-(Math.log2(f / 141) ** 2) / 0.01)));
        return { channel, members: ids.map((id, i) => ({ id, name: `${g.name} pos ${i + 1} ${channel}`, offsetDb: 0 })), hz, db, std: sd, min: db.map((v, i) => r2(v - 2 * sd[i])), max: db.map((v, i) => r2(v + 2 * sd[i])) };
      });
      return json(res, 200, { name: g.name, method: 'power', normalize: 'band', smoothOct: 1 / 6, sides });
    }
    if (grp && (req.method === 'PUT' || req.method === 'DELETE')) {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = body ? JSON.parse(body) : null;
        api.writes.push({ key: `${req.method} ${url.pathname}`, body: b });
        const name = decodeURIComponent(grp[1]).trim();
        api.groups = api.groups.filter((x) => x.name !== name);
        if (req.method === 'DELETE') return json(res, 200, { deleted: name });
        const g = { name, left: b.left || [], right: b.right || [], missing: [] };
        api.groups.push(g);
        json(res, 200, g);
      });
      return;
    }
    if (url.pathname === '/api/peq/sets' && req.method === 'GET') {
      if (api.setsError) return json(res, 500, { error: api.setsError });
      const sets = [...api.sets].sort((a, b) => (a.name < b.name ? -1 : 1)).map((s) => {
        const t = s.target || inferTarget(s.name);
        return t ? { ...s, target: t } : s;
      });
      return json(res, 200, { sets, off: state.peqOff });
    }
    const set = url.pathname.match(/^\/api\/peq\/sets\/([^/]+)(\/apply)?$/);
    if ((set || url.pathname === '/api/peq/off' || url.pathname === '/api/peq/on') && req.method !== 'GET') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = body ? JSON.parse(body) : null;
        api.writes.push({ key: `${req.method} ${url.pathname}`, body: b });
        const canned = api.replies[`${req.method} ${url.pathname}`];
        if (canned) return setTimeout(() => json(res, canned.status, canned.body), api.delayMs);
        const refused = (url.pathname === '/api/peq/off' || url.pathname === '/api/peq/on' || (set && set[2])) && runWriteRefused(req);
        if (refused) return json(res, 502, refused);
        const name = set && decodeURIComponent(set[1]).trim();
        const found = set && api.sets.find((x) => x.name === name);
        let reply;
        if (url.pathname === '/api/peq/off') {
          if (!state.peqOff) { snapUndo('EQ turned off'); api.stash = state.peq; api.push({ peq: [], peqOff: true }); }
          reply = { off: true, bands: [] };
        } else if (url.pathname === '/api/peq/on') {
          if (!state.peqOff) return json(res, 409, { error: 'conflict: the EQ is not off' });
          snapUndo('EQ turned on');
          api.push({ peq: api.stash, peqOff: false });
          reply = { off: false, bands: state.peq };
        } else if (set[2]) {
          if (!found) return json(res, 404, { error: `not found: no EQ set named "${name}"` });
          snapUndo(`EQ set "${name}" applied`);
          api.push({ peq: found.bands, peqOff: false });
          reply = { bands: found.bands };
        } else if (req.method === 'PUT') {
          const bands = b?.bands ?? state.peq;
          const target = b?.target ? cleanTarget(b.target) : null; // a save without one drops the old one
          if (b?.target && !target) return json(res, 400, { error: `bad request: no target "${b.target.id}"` });
          // The run that made it goes with these bands too: a save without one drops the old link.
          const s = { name, bands, ...(target ? { target } : {}), ...(b?.run ? { run: b.run } : {}) };
          api.sets = [...api.sets.filter((x) => x.name !== name), s];
          reply = s;
        } else {
          if (!found) return json(res, 404, { error: `not found: no EQ set named "${name}"` });
          // A set a comparison uses is not deleted from under it.
          const user = api.compares.find((c) => (c.contenders || []).some((ct) => ct.eq === name));
          if (user) return json(res, 409, { error: `conflict: the EQ set "${name}" is used by the comparison ${user.id}; delete that comparison first` });
          api.sets = api.sets.filter((x) => x.name !== name);
          reply = { deleted: name };
        }
        setTimeout(() => json(res, 200, reply), api.delayMs);
      });
      return;
    }
    if (url.pathname === '/api/prefs' && req.method === 'GET') {
      if (api.prefsError) return json(res, 500, { error: api.prefsError });
      return json(res, 200, api.prefs);
    }
    if (url.pathname.startsWith('/api/prefs/') && !url.pathname.startsWith('/api/prefs/orphans')) { // orphans: manageRoute
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = body ? JSON.parse(body) : null;
        const key = `${req.method} ${url.pathname}`;
        api.writes.push({ key, body: b });
        const canned = api.replies[key];
        if (canned) return json(res, canned.status, canned.body);
        const p = api.prefs;
        const bump = () => api.push({ prefsRev: (state.prefsRev || 0) + 1 });
        const findNote = (id) => {
          for (const [kind, byName] of Object.entries(p.notes)) for (const [name, list] of Object.entries(byName)) {
            const i = list.findIndex((n) => n.id === id);
            if (i >= 0) return { kind, name, list, i };
          }
          return null;
        };
        const noteId = url.pathname.match(/^\/api\/prefs\/notes\/([^/]+)$/);
        if (key === 'PUT /api/prefs/favourite') {
          const list = p.favourites[b.kind].filter((n) => n !== b.name);
          p.favourites[b.kind] = (b.on ? [...list, b.name] : list).sort();
          bump();
          return json(res, 200, { favourites: p.favourites });
        }
        if (key === 'POST /api/prefs/notes') {
          if (!b.text || !b.text.trim()) return json(res, 400, { error: 'bad request: the note is empty' });
          const n = { id: `n${++api.noteSeq}`, text: b.text.trim(), at: new Date().toISOString(), ...(b.author ? { author: b.author } : {}) };
          (p.notes[b.kind][b.name] ||= []).push(n);
          bump();
          return json(res, 200, { ...n, kind: b.kind, name: b.name });
        }
        if (noteId) {
          const f = findNote(decodeURIComponent(noteId[1]));
          if (!f) return json(res, 404, { error: 'not found: no note' });
          if (req.method === 'DELETE') {
            f.list.splice(f.i, 1);
            if (!f.list.length) delete p.notes[f.kind][f.name];
          } else {
            f.list[f.i] = { ...f.list[f.i], text: b.text.trim(), edited: new Date().toISOString() };
          }
          bump();
          return json(res, 200, req.method === 'DELETE' ? { deleted: noteId[1] } : f.list[f.i]);
        }
        if (key === 'PUT /api/prefs/source-label') {
          const src = Object.keys(DEFAULT_LABELS).find((s) => s === b.source || state.sourceLabels[s].label.toLowerCase() === String(b.source).toLowerCase());
          if (!src) return json(res, 400, { error: `unit: invalid request: unknown source "${b.source}"` });
          if (b.label) p.sourceLabels[src] = b.label; else delete p.sourceLabels[src];
          api.push({ sourceLabels: labelsFor(p.sourceLabels), prefsRev: (state.prefsRev || 0) + 1 });
          return json(res, 200, { source: src, sourceLabels: state.sourceLabels });
        }
        json(res, 404, { error: 'not found' });
      });
      return;
    }
    // ---- phase 2: Library management (measurement rename/archive, group rename, info, profiles, sets, cals) ----
    if (url.pathname === '/api/info' && req.method === 'GET') {
      return json(res, 200, { writes: state.writes || [], files: { measurements: '/home/x/Library/Application Support/odx/measurements', eqSets: '/home/x/Library/Application Support/odx/eq-sets.json', groups: '/home/x/Library/Application Support/odx/measurement-groups.json', prefs: '/home/x/Library/Application Support/odx/prefs.json', micCal: '/home/x/Library/Application Support/odx/mic-cal' }, maxVolumeDb: -10, maxSweepDb: -20, mcp: true, setupUrl: state.setupUrl, measurements: api.measurements.length });
    }
    if (url.pathname === '/api/tls' && req.method === 'GET') return json(res, 200, { enabled: true, port: '7342', ca: '/odx-ca.pem' });
    // ---- Library › Sound & unit (workstream C): the outputs a profile drives, and the REW import's dry run ----
    if (url.pathname === '/api/profile/outputs' && req.method === 'GET') {
      api.gets.push(`${url.pathname}?${url.searchParams}`);
      if (blindNow()) return json(res, 409, { error: 'conflict: a blind comparison is in progress; end it first' });
      const name = url.searchParams.get('name');
      if (!state.profiles.some((p) => p.name === name)) return json(res, 404, { error: `not found: no profile named "${name}"` });
      // opts.profileOutputs names them per profile; the factory profiles drive all eight, ours outputs 2 and 3.
      const outs = (opts.profileOutputs || {})[name] || (state.profiles.find((p) => p.name === name).builtIn ? [0, 1, 2, 3, 4, 5, 6, 7] : [2, 3]);
      return json(res, 200, { name, outputs: outs });
    }
    if ((url.pathname === '/api/peq/import' || url.pathname === '/api/peq/import/preview') && req.method === 'POST') {
      const preview = url.pathname.endsWith('/preview'); // the import's preview: no class, writes nothing
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = body ? JSON.parse(body) : {};
        api.writes.push({ key: `POST ${url.pathname}`, body: b });
        const canned = api.replies[`POST ${url.pathname}`];
        if (canned) return json(res, canned.status, canned.body);
        // REW's "Filter n: ON PK Fc … Hz Gain … dB Q …" lines; the given channel replaces that side's bands.
        const parsed = [...String(b.text || '').matchAll(/Filter\s+\d+:\s+ON\s+PK\s+Fc\s+([\d.]+)\s*Hz\s+Gain\s+(-?[\d.]+)\s*dB\s+Q\s+([\d.]+)/gi)]
          .map(([, fc, db, q]) => ({ Fc: Number(fc), dB: Number(db), Q: Number(q), ...(b.channel ? { channel: b.channel } : {}) }));
        if (!parsed.length) return json(res, 400, { error: 'bad request: no filter lines in the file' });
        const current = state.peqOff ? [] : state.peq;
        const bands = [...current.filter((x) => b.channel && (x.channel || '') !== b.channel), ...parsed];
        if (b.dryRun || preview) return json(res, 200, { imported: parsed.length, bands, preampDb: 0, dryRun: true });
        snapUndo('EQ filters imported');
        api.push({ peq: bands, peqOff: false });
        json(res, 200, { imported: parsed.length, bands, preampDb: 0 });
      });
      return;
    }
    if (url.pathname === '/api/profile/export' && req.method === 'GET') {
      const name = url.searchParams.get('name');
      if (!state.profiles.some((p) => p.name === name)) return json(res, 404, { error: `not found: no profile "${name}"` });
      return json(res, 200, { format: 'deqx-profile', version: 1, name });
    }
    const manageWrite = req.method !== 'GET' && (
      /^\/api\/measure\/[^/]+$/.test(url.pathname) && req.method === 'PATCH'
      || /^\/api\/measure-groups\/[^/]+\/rename$/.test(url.pathname)
      || /^\/api\/peq\/sets\/[^/]+\/rename$/.test(url.pathname)
      || /^\/api\/mic\/cal\/[^/]+$/.test(url.pathname)
      || /^\/api\/prefs\/orphans(\/[^/]+(\/restore)?)?$/.test(url.pathname)
      || ['/api/profile/rename', '/api/profile/duplicate', '/api/profile/delete', '/api/profile/import', '/api/correct/install', '/api/import/fir'].includes(url.pathname));
    if (manageWrite) {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = body ? JSON.parse(body) : {};
        const key = `${req.method} ${url.pathname}`;
        api.writes.push({ key, body: b });
        const canned = api.replies[key];
        if (canned) return setTimeout(() => json(res, canned.status, canned.body), api.delayMs);
        const out = manageRoute(req.method, url.pathname, b);
        setTimeout(() => json(res, out.status || 200, out.body), api.delayMs);
      });
      return;
    }
    if (url.pathname === '/api/compare' || url.pathname.startsWith('/api/compare/') || (url.pathname === '/api/volume' && state.compare)) {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const b = body ? JSON.parse(body) : null;
        const key = `${req.method} ${url.pathname}`;
        if (req.method !== 'GET') api.writes.push({ key, body: b });
        const canned = api.replies[key];
        if (canned) return setTimeout(() => json(res, canned.status, canned.body), api.delayMs);
        const out = compareRoute(req.method, url.pathname, b);
        setTimeout(() => json(res, out.status || 200, out.body), api.delayMs);
      });
      return;
    }
    if (url.pathname === '/api/streamer' && req.method === 'GET') {
      api.gets.push(url.pathname);
      const canned = api.replies['GET /api/streamer'];
      return json(res, canned ? canned.status : 200, canned ? canned.body : api.streamer);
    }
    if (url.pathname === '/api/streamer/art' && req.method === 'GET') {
      api.gets.push(url.pathname + url.search);
      if (!api.streamer.session?.meta?.artUrl) { res.writeHead(404); return res.end(); }
      res.writeHead(200, { 'content-type': 'image/svg+xml', 'cache-control': 'no-store' });
      return res.end('<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 8 8"><rect width="8" height="8" fill="#246"/></svg>');
    }
    if (/^\/api\/streamer\/(output|control|volume-mode|frontend)$/.test(url.pathname) && req.method === 'POST') {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const key = `POST ${url.pathname}`;
        const b = body ? JSON.parse(body) : {};
        api.writes.push({ key, body: b });
        const answer = (status, out) => setTimeout(() => json(res, status, out), api.delayMs);
        if (api.replies[key]) return answer(api.replies[key].status, api.replies[key].body);
        const st = api.streamer;
        if (key === 'POST /api/streamer/output') {
          if (b.output !== 'wired' && b.output !== 'wireless') return answer(400, { error: 'bad request: output must be wired or wireless' });
          const wired = b.device !== undefined ? { ...st.output.wired, device: b.device, available: true, error: '' } : st.output.wired;
          api.setStreamer({ output: { ...st.output, selected: b.output, wired } });
        } else if (key === 'POST /api/streamer/control') {
          const s = st.session;
          if (!s) return answer(409, { error: 'conflict: nothing is playing' });
          if (!s.controls.includes(b.action)) return answer(409, { error: `conflict: ${s.source} cannot ${b.action}` });
          if (b.action === 'stop') api.setStreamer({ session: null });
          else if (b.action === 'seek') api.setStreamer({ session: { ...s, positionMs: b.positionMs } });
          else if (b.action === 'play' || b.action === 'pause') api.setStreamer({ session: { ...s, state: b.action === 'play' ? 'playing' : 'paused' } });
        } else if (key === 'POST /api/streamer/volume-mode') {
          if (b.mode !== 'fixed' && b.mode !== 'down') return answer(400, { error: 'bad request: mode must be fixed or down' });
          api.setStreamer({ volume: { mode: b.mode } });
        } else {
          if (!st.frontends.some((f) => f.id === b.id)) return answer(404, { error: `not found: no front end ${b.id}` });
          api.setStreamer({ frontends: st.frontends.map((f) => (f.id === b.id ? { ...f, on: Boolean(b.on), status: { state: b.on ? 'starting' : 'ready' } } : f)) });
        }
        answer(200, api.streamer);
      });
      return;
    }
    if (url.pathname.startsWith('/api/')) {
      let body = '';
      req.on('data', (d) => (body += d));
      req.on('end', () => {
        const key = `${req.method} ${url.pathname}`;
        api.writes.push({ key, body: body ? JSON.parse(body) : null });
        if (key === 'POST /api/source' && !api.replies[key]) { // the streamer's view of the unit's input follows
          const src = JSON.parse(body).source;
          api.streamer.deqxInput = { ...api.streamer.deqxInput, current: src, matches: src === api.streamer.deqxInput.wanted };
        }
        if (key === 'POST /api/setup' && !api.replies[key]) { api.setup = !!JSON.parse(body).on; api.push({ source: api.setup ? 'setup' : 'optical1' }); }
        const b = body ? JSON.parse(body) : {};
        if (key === 'POST /api/profile' && !api.replies[key]) {
          snapUndo(`Selected ${b.name}${b.bypass ? ' (bypassed)' : ''}`);
          // The unit keeps EQ per profile: selecting one brings its own bands (api.profileEQ, else as they were).
          const own = api.profileEQ && api.profileEQ[b.name];
          if (api.profileEQ && state.profile) api.profileEQ[state.profile] = { peq: state.peq, peqOff: state.peqOff, stash: api.stash };
          // api.staleAfter names profiles whose EQ the gateway cannot re-read after the switch: the snapshot then
          // says peqStale, and still holds the bands from before.
          const stale = (api.staleAfter || []).includes(b.name);
          api.push({ profile: b.name, bypassed: Boolean(b.bypass), ...(own && !stale ? { peq: own.peq, peqOff: own.peqOff } : {}), peqStale: stale || undefined });
          if (own) api.stash = own.stash;
          return setTimeout(() => json(res, 200, state), api.delayMs); // the gateway answers with the snapshot
        }
        if (key === 'POST /api/profile/bypass' && !api.replies[key]) {
          snapUndo(b.on ? 'Correction bypassed' : 'Correction back on');
          api.push({ bypassed: Boolean(b.on) });
        }
        if (key === 'PUT /api/peq' && !api.replies[key]) {
          const refused = runWriteRefused(req);
          if (refused) return json(res, 502, refused);
          snapUndo('EQ edited');
          api.push({ peq: b.bands, peqOff: false });
        }
        if (key === 'POST /api/undo' && !api.replies[key]) {
          const u = api.undoSnap;
          if (!u) return setTimeout(() => json(res, 409, { error: 'conflict: nothing to undo' }), api.delayMs);
          api.undoSnap = null;
          api.stash = u.stash;
          api.push({ profile: u.profile, bypassed: u.bypassed, peq: u.peq, peqOff: u.peqOff, undo: undefined });
          return setTimeout(() => json(res, 200, state), api.delayMs);
        }
        // POST /api/undo/drop: the one undo step is dropped (a run that tried EQs leaves none behind).
        if (key === 'POST /api/undo/drop' && !api.replies[key]) {
          const dropped = Boolean(api.undoSnap);
          api.undoSnap = null;
          if (state.undo) api.push({ undo: undefined });
          return setTimeout(() => json(res, 200, { dropped }), api.delayMs);
        }
        if (key.startsWith('DELETE /api/measure/')) api.measurements = api.measurements.filter((m) => m.id !== decodeURIComponent(key.slice('DELETE /api/measure/'.length)));
        if (key === 'POST /api/measure/stop') { api.running = false; api.stage = ''; }
        // The gateway answers a volume write with the level it applied; a page that loses that answer under load
        // would step from a stale level, so the mock gives it too.
        const vol = key === 'POST /api/volume' && body ? JSON.parse(body) : null;
        const applied = vol && { volumeDb: vol.db !== undefined ? vol.db : state.volumeDb + vol.delta };
        const r = api.replies[key] || { status: 200, body: applied || {} };
        setTimeout(() => json(res, r.status, r.body), api.delayMs);
      });
      return;
    }
    const file = path.join(root, url.pathname === '/' ? 'index.html' : path.normalize(url.pathname));
    if (!file.startsWith(root) || !fs.existsSync(file)) {
      res.writeHead(404);
      return res.end();
    }
    res.writeHead(200, { 'content-type': types[path.extname(file)] || 'application/octet-stream' });
    fs.createReadStream(file).pipe(res);
  };
  const server = http.createServer((req, res) => handle(req, res));
  // The browser's microphone for a live session (GET /api/live/mic?token=…, a WebSocket of little-endian float32
  // samples). As the gateway: the origin must be the page's own and the token the one POST /api/live gave, once.
  server.on('upgrade', (req, socket) => {
    const url = new URL(req.url, 'http://x');
    const refuse = (code, why) => {
      api.mic.refused.push({ code, why });
      socket.end(`HTTP/1.1 ${code} ${why}\r\nContent-Length: 0\r\n\r\n`);
    };
    if (url.pathname !== '/api/live/mic') return refuse(404, 'Not Found');
    if (req.headers.origin && new URL(req.headers.origin).host !== req.headers.host) return refuse(403, 'Forbidden');
    if (!api.mic.token || url.searchParams.get('token') !== api.mic.token) return refuse(403, 'Forbidden');
    api.mic.token = null; // one-time
    const accept = crypto.createHash('sha1').update(req.headers['sec-websocket-key'] + '258EAFA5-E914-47DA-95CA-C5AB0DC85B11').digest('base64');
    socket.write(`HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ${accept}\r\n\r\n`);
    api.mic.sockets.add(socket);
    socket.on('close', () => {
      api.mic.sockets.delete(socket);
      // The socket closing while the session runs leaves its microphone away: the session waits for a resume.
      if (api.live && api.live.running && api.live.mic === 'browser' && !api.mic.sockets.size) api.pushLive({ ...api.live, micAway: new Date().toISOString() });
    });
    socket.on('error', () => {});
    if (api.live) {
      const { micAway, ...l } = api.live;
      api.pushLive({ ...l, stage: 'measuring', status: liveSession().status });
    }
    let buf = Buffer.alloc(0);
    socket.on('data', (d) => {
      buf = Buffer.concat([buf, d]);
      for (;;) { // client frames: always masked
        if (buf.length < 2) return;
        const op = buf[0] & 0x0f;
        let len = buf[1] & 0x7f, at = 2;
        if (len === 126) { if (buf.length < 4) return; len = buf.readUInt16BE(2); at = 4; }
        else if (len === 127) { if (buf.length < 10) return; len = Number(buf.readBigUInt64BE(2)); at = 10; }
        if (buf.length < at + 4 + len) return;
        const mask = buf.subarray(at, at + 4);
        const data = Buffer.from(buf.subarray(at + 4, at + 4 + len));
        for (let i = 0; i < data.length; i++) data[i] ^= mask[i & 3];
        buf = buf.subarray(at + 4 + len);
        if (op === 2) {
          api.mic.messages++;
          api.mic.bytes += data.length;
          if (data.length % 4) api.mic.odd++;
          for (let i = 0; i + 4 <= data.length; i += 4) api.mic.peak = Math.max(api.mic.peak, Math.abs(data.readFloatLE(i)));
        } else if (op === 8) {
          socket.end(Buffer.from([0x88, 0]));
          return;
        }
      }
    });
  });
  await new Promise((r) => server.listen(0, '127.0.0.1', r));
  api.url = `http://127.0.0.1:${server.address().port}/`;
  return api;
}

/** Live curves as the gateway sends them: a gentle room shape offsetDb high, coherence falling below 40 Hz and above 14 kHz. */
export function liveCurves(offsetDb = -6, sides = ['H']) {
  const hz = [];
  for (let f = 20; f <= 20000; f *= 2 ** (1 / 24)) hz.push(Math.round(f * 10) / 10);
  const mk = (name, k) => ({
    name,
    db: hz.map((f) => r2(offsetDb + k + 4 * Math.exp(-((Math.log2(f / 45)) ** 2) * 4) - 2 * Math.exp(-((Math.log2(f / 3000)) ** 2) * 8))),
    deg: hz.map((f) => r2(-30 * Math.log2(f / 1000))),
    coh: hz.map((f) => r2(f < 40 ? 0.3 : f > 14000 ? 0.4 : 0.97)),
  });
  return { hz, sides: sides.map((n, i) => mk(n, i * -1)), blocks: 40, seconds: 12 };
}

/**
 * A state's verdict as the gateway gives it (internal/gateway/liveverdict.go): quality, the target on the live grid
 * and a check per curve. sides: the curves (H, or L, R and sum); per side the bass does not separate.
 */
export function liveVerdict(sides = ['H'], over = {}) {
  const hz = liveCurves().hz;
  const tol = [{ lowHz: 25, highHz: 500, db: 3 }];
  const main = (name) => ({
    curve: name, levelDb: -6.2, tolerances: tol, scored: 14, read: 14, worstDb: 4.2, worstHz: 63, rmsDb: 1.8, pass: false,
    bands: [{ hz: 63, lowHz: 56.1, highHz: 70.7, toleranceDb: 3, measuredDb: 9.7, targetDb: 5.5, deviationDb: 4.2, pass: false }],
    summary: '93% of third-octave bands 25–500 Hz within ±3 dB (13 of 14); biggest miss +4.2 dB at 63 Hz; RMS deviation 1.8 dB.',
  });
  const side = (name) => ({
    curve: name, levelDb: -12.1, tolerances: tol, scored: 14, read: 6, worstDb: 1.1, worstHz: 250, rmsDb: 0.8, pass: null, needsSweep: true, bands: [],
    summary: `Per-side bass needs a sweep: ${name === 'L' ? 'Left' : 'Right'} reads apart only from 150 Hz (the music's bass is the same in both channels). Validate measures each side on its own.`,
  });
  const checks = Object.fromEntries(sides.map((n) => [n, n === 'L' || n === 'R' ? side(n) : main(n)]));
  const ranges = Object.fromEntries(sides.map((n) => [n, n === 'L' || n === 'R' ? { fromHz: 150, toHz: 14000, trustedPct: 88 } : { fromHz: 40, toHz: 14000, trustedPct: 96 }]));
  return {
    quality: {
      grade: 'good', seconds: 22.4, enough: true, ranges,
      summary: 'Readable from 40 Hz to 14 kHz; below 40 Hz the music had too little energy against the room\'s noise; above 14 kHz the music had too little energy to read.',
      notes: sides.includes('sum') ? ['Left alone reads only from 150 Hz: below it the music\'s bass is the same in both channels, so only Both reads it.'] : [],
    },
    target: {
      id: 'harman2013', name: 'Harman (Olive, Welti & McMullin 2013)', set: 'room', why: 'the target the EQ set “room” was designed to', refLowHz: 300, refHighHz: 600,
      db: hz.map((f) => Math.round((6.6 / (1 + (f / 105) ** 2) - 2.4 / (1 + (2500 / f) ** 2)) * 100) / 100),
    },
    checks,
    ...over,
  };
}

/** The session's lock as the gateway judges it. */
export const liveLock = (over = {}) => ({ grade: 'steady', summary: 'Steady lock: clock drift +23.4 ppm, alignment scatter 0.3 samples, 2 of 44 checks refused.', driftPpm: 23.4, scatterSamples: 0.3, checks: 44, rejected: 2, losses: 0, ...over });

/** A running live session with two states (profile, then the bypass) and the live curve. */
export function liveSession(over = {}) {
  const inputs = over.inputs || 1;
  const sides = inputs === 2 ? ['L', 'R', 'sum'] : ['H'];
  return {
    id: 'lv1', running: true, title: 'So What', path: 'Kind of Blue/01 So What.flac', side: 'L', inputs, startedAt: '2026-11-10T21:00:00Z',
    stage: 'measuring', status: { locked: true, driftPpm: 23.4, offsetSeconds: 1.2, position: 42.5, captured: 44, qualityDb: 38, blocks: 120 },
    current: 'listening room|false|room',
    states: [
      { key: 'tweeter_protected_allpass|false|room', label: 'tweeter_protected_allpass · EQ room', seconds: 22.4, context: { profile: 'tweeter_protected_allpass', eqSet: 'room' }, verdict: liveVerdict(sides) },
      { key: 'listening room|false|room', label: 'listening room · EQ room', seconds: 14.1, current: true, context: { profile: 'listening room', eqSet: 'room' },
        verdict: liveVerdict(sides, { quality: { ...liveVerdict(sides).quality, grade: 'fair', seconds: 14.1 } }) },
    ],
    lock: liveLock(),
    effects: [{
      from: 'tweeter_protected_allpass|false|room', to: 'listening room|false|room', fromLabel: 'tweeter_protected_allpass · EQ room', toLabel: 'listening room · EQ room',
      curve: sides.includes('sum') ? 'sum' : 'H', levelDb: 0.4, predicted: false, grade: 'measured',
      summary: 'Measured change: largest −2.1 dB at 63 Hz (level lined up). No prediction: the profile changed too, and its effect is not predicted here (Validate does that).',
    }],
    events: [
      { at: 1.2, kind: 'state', key: 'tweeter_protected_allpass|false|room', label: 'tweeter_protected_allpass · EQ room' },
      { at: 25.0, kind: 'volume', label: 'Volume −30.0 dB' },
      { at: 26.5, kind: 'state', key: 'listening room|false|room', label: 'listening room · EQ room' },
    ],
    live: liveCurves(-6, sides),
    ...over,
  };
}

/** A 16-bit stereo WAV holding seconds of a 1 kHz tone at −12 dBFS, which decodeAudioData accepts. */
export function toneWAV(fs, seconds) {
  const n = Math.round(fs * seconds);
  const buf = Buffer.alloc(44 + n * 4);
  buf.write('RIFF', 0); buf.writeUInt32LE(36 + n * 4, 4); buf.write('WAVE', 8);
  buf.write('fmt ', 12); buf.writeUInt32LE(16, 16); buf.writeUInt16LE(1, 20); buf.writeUInt16LE(2, 22);
  buf.writeUInt32LE(fs, 24); buf.writeUInt32LE(fs * 4, 28); buf.writeUInt16LE(4, 32); buf.writeUInt16LE(16, 34);
  buf.write('data', 36); buf.writeUInt32LE(n * 4, 40);
  for (let i = 0; i < n; i++) {
    const v = Math.round(8192 * Math.sin((2 * Math.PI * 1000 * i) / fs));
    buf.writeInt16LE(v, 44 + 4 * i); buf.writeInt16LE(v, 46 + 4 * i);
  }
  return buf;
}

/** A plausible stored measurement: a 1 m sweep of the left speaker with a floor reflection at 3.25 ms. */
export function sampleMeasurement() {
  const fs = 48000;
  const h = new Array(16000).fill(0);
  const pk = 144;
  for (let i = 0; i < 40; i++) h[pk + i] = -Math.exp(-i / 6) * Math.cos(i / 2) * 0.024;
  for (let i = 0; i < 40; i++) h[pk + 156 + i] += Math.exp(-i / 6) * Math.cos(i / 2) * 0.005;
  const response = [];
  for (let f = 20; f <= 20000; f *= 2 ** (1 / 48)) response.push({ hz: f, db: -30 + 3 * Math.sin(Math.log2(f)) });
  return {
    id: 'm0', name: 'left speaker 1 m', channel: 2, levelDb: -32, at: '2026-11-08T10:01:00Z', fs, micPeakDbfs: -8.4,
    analysis: { peakIndex: pk, peakMs: 3, polarity: -1, reflectionMs: 3.25, gateMs: 3.15, noiseDb: -37 },
    gateMs: 3.15, response, h,
  };
}

const logGrid = (lo, hi, n) => Array.from({ length: n }, (_, i) => lo * (hi / lo) ** (i / (n - 1)));
const r2 = (x) => Math.round(x * 100) / 100;

/**
 * Synthetic answers for the analysis endpoints, shaped like the gateway's: a room mode at 40 Hz that a simulated EQ
 * cuts by 6 dB. `?eq=` names a set (404 if there is none) or "unit"; bands are filtered to the measured side.
 */
export function analysisView(kind, m, q, sets, unitBands) {
  const eqName = q.get('eq') || '';
  let eq = null;
  if (eqName && eqName !== 'off') {
    const bands = eqName === 'unit' ? unitBands : (sets.find((s) => s.name === eqName) || {}).bands;
    if (!bands) return { status: 404, error: `not found: no EQ set named "${eqName}"` };
    const side = m.channel === -1 || (m.channel >= 0 && m.channel % 2 === 0) ? 'L' : 'R';
    const own = bands.filter((b) => !b.channel || b.channel === side);
    const skipped = own.filter((b) => b.Fc >= m.fs / 2);
    eq = { name: eqName, bands: own.filter((b) => b.Fc < m.fs / 2), ...(skipped.length ? { skipped } : {}) };
  }
  const cut = eq && eq.bands.length ? 6 : 0;
  const speaker = q.get('preset') === 'speaker';
  const mode = (f) => 12 * Math.exp(-(Math.log2(f / 40) ** 2) / 0.05);
  if (kind === 'waterfall' || kind === 'spectrogram') {
    const [lo, hi] = speaker ? [200, 20000] : [15, 500];
    const freqs = logGrid(lo, hi, kind === 'waterfall' ? 200 : 160);
    const n = kind === 'waterfall' ? Number(q.get('slices')) || (speaker ? 31 : 41) : 60;
    const times = Array.from({ length: n }, (_, k) => (kind === 'waterfall' ? k * (speaker ? 0.06 : 5) : k * 4));
    const db = times.map((t) => freqs.map((f) => r2(-12 + mode(f) * (1 - cut / 12) - t * (0.12 + 0.2 * (1 - mode(f) / 12)))));
    return { id: m.id, eq, freqs, times, db, refDb: -20 };
  }
  if (kind === 'detail') {
    // A passive three-way, inverted: after the fit 0° at 317 Hz falling 360° by 5 kHz, a tweeter spike and the woofers'
    // later hump. Through a profile (?profile=, refused for a name with "multi") it is nearly flat and steps cleanly.
    const profile = q.get('profile') || '';
    if (profile && /multi/.test(profile)) {
      return { status: 422, error: `unprocessable: profile "${profile}" has different filters on the L outputs [0 2 4] (a multi-way speaker): their acoustic sum after correction needs per-driver measurements` };
    }
    if (q.get('bypass') && !profile) return { status: 400, error: 'bad request: bypass needs a profile' };
    const freqs = logGrid(20, 20000, 200);
    const gateMs = q.get('gate') === 'max' ? 330.2 : Number(q.get('gate')) || 3.15;
    const trustedFromHz = 1000 / gateMs;
    const excess = q.get('phase') === 'excess';
    const n = 300, stepMs = 5;
    const stepTimes = Array.from({ length: n }, (_, i) => r2(-0.5 + (i * (stepMs + 0.5)) / (n - 1)));
    const threeWay = (f) => -360 * Math.min(1, Math.max(0, Math.log10(f / 317) / Math.log10(5000 / 317)));
    const phase = (f) => (profile ? 10 * Math.sin(Math.log2(f)) : threeWay(f) + (excess ? 60 : 0)) - (cut ? 20 * Math.exp(-(Math.log2(f / 40) ** 2)) : 0);
    const step = (t) => (t < 0 ? 0 : profile ? 1 - 0.1 * t : 0.3 * Math.exp(-t / 0.05) + 0.6 * Math.exp(-(((t - 0.7) / 0.25) ** 2)));
    return {
      id: m.id, eq, correction: profile ? { name: profile, bypassed: q.get('bypass') === '1', outputs: [m.channel], taps: 4096 } : null,
      gateMs, delayMs: profile ? 8.018 : 3.024, delayMethod: q.get('delay') || 'fit', peakMs: 3, phase: excess ? 'excess' : 'measured',
      polarityFlipped: !profile && (m.analysis || {}).polarity === -1, trustedFromHz, fitBandHz: [Math.max(200, trustedFromHz), 10000], freqs,
      magDb: freqs.map((f) => r2(-30 + mode(f) - cut)), phaseDeg: freqs.map((f) => r2(f < trustedFromHz ? 300 * Math.log10(trustedFromHz / f) : phase(f))),
      groupDelayMs: freqs.map((f) => r2(1 / (1 + f / 100))), trusted: freqs.map((f) => f >= trustedFromHz),
      stepTimes, step: stepTimes.map(step), stepMinPhase: stepTimes.map((t) => (t < 0 ? 0 : Math.exp(-t / 1.5))),
      ...((m.analysis || {}).reflectionMs ? { reflectionMs: Math.round((m.analysis.reflectionMs - 0.024) * 1000) / 1000 } : {}),
    };
  }
  if (kind === 'response') {
    const freqs = logGrid(20, 20000, 200);
    const gateMs = q.get('gate') === 'max' ? 330.2 : Number(q.get('gate')) || 3.15;
    const off = m.channel % 2 === 0 || m.channel === -1 ? 0 : 1.5;
    return { id: m.id, eq, gateMs, freqs, db: freqs.map((f) => r2(-30 + off + 3 * Math.sin(Math.log2(f)) + mode(f) - cut)) };
  }
  const fraction = Number(q.get('fraction') || 1);
  if (fraction !== 1 && fraction !== 3) return { status: 400, error: 'bad request: bands are octaves (1) or third octaves (3)' };
  const centres = fraction === 1 ? [31.5, 63, 125, 250, 500, 1000, 2000, 4000, 8000] : [20, 25, 31.5, 40, 50, 63, 80, 100, 125, 160, 200];
  const decay = (scale) => ({
    fraction, recordMs: 330.2, limitation: 'The record is 330 ms from the direct sound, so each band’s decay is followed only until it meets the noise floor.',
    bands: centres.map((hz) => ({ hz, edtS: r2((hz < 100 ? 0.6 : 0.45) * scale), t20S: hz < 50 ? null : r2(0.42 * scale), edtReliable: hz >= 63, t20Reliable: hz >= 125, rangeDb: hz < 63 ? 22 : 40, note: hz < 125 ? 'T20: 22.0 dB above the noise, 35 needed' : undefined })),
  });
  const out = { id: m.id, eq, decay: decay(1) };
  if (eq) out.after = decay(0.8);
  return out;
}

/**
 * A validation report shaped like GET /api/validate's: a 40 Hz room mode the fix leaves 4 dB over the target on the
 * left (that band fails) and within it on the right; predicted 1 dB under measured; design measurements only when
 * the query names some.
 */
const NOMINAL = [25, 31.5, 40, 50, 63, 80, 100, 125, 160, 200, 250, 315, 400, 500, 630, 800, 1000, 1250, 1600, 2000, 2500, 3150, 4000, 5000, 6300, 8000, 10000, 12500, 16000, 20000];
const parseTol = (s) => s.split(',').map((p) => { const [r, db] = p.split(':'); const [lo, hi] = r.split('-').map(Number); return { lowHz: lo, highHz: hi, db: Number(db) }; });
const tolOf = (ts, c) => { for (const [i, t] of ts.entries()) if (c >= t.lowHz && (c < t.highHz || (i === ts.length - 1 && c <= t.highHz))) return t.db; return null; };
const fmtHz = (f) => (f >= 1000 ? `${f / 1000} kHz` : `${f} Hz`);
const spanText = (ts) => { const lo = ts[0].lowHz, hi = ts.at(-1).highHz; return hi < 1000 ? `${lo}–${hi} Hz` : `${fmtHz(lo)}–${fmtHz(hi)}`; };
const limitText = (ts) => (ts.every((t) => t.db === ts[0].db) ? `±${ts[0].db} dB` : ts.map((t) => `±${t.db} dB to ${fmtHz(t.highHz)}`).join(', '));
const sgn = (v) => `${v > 0 ? '+' : v < 0 ? '−' : ''}${Math.abs(v).toFixed(1)}`;

/** The report's target as /api/validate resolves it: ?target= (a preset), ?targetSet= (that set's target, saved or read from its name), else the default. */
export function reportTarget(q, sets) {
  let t = null, set;
  if (q.get('targetSet')) {
    set = sets.find((s) => s.name === q.get('targetSet'));
    if (!set) return null;
    t = set.target || inferTarget(set.name);
  } else if (q.get('target')) t = { id: q.get('target') };
  const p = presetOf((t && t.id) || 'default');
  const id = t && t.id === 'custom' ? 'custom' : p.id;
  // The curve, levelled to 0 dB over 300–600 Hz as roomeq.Target does (log interpolation of the points).
  const pts = id === 'custom' ? t.points : p.points;
  const at = (f) => { const i = pts.findIndex((x) => x.hz >= f); if (i <= 0) return (i === 0 ? pts[0] : pts.at(-1)).db; const a = pts[i - 1], b = pts[i]; const k = Math.log(f / a.hz) / Math.log(b.hz / a.hz); return a.db + k * (b.db - a.db); };
  const ref = pts ? (at(300) + at(424) + at(600)) / 3 : 0;
  const gain = id === 'default' ? Number(q.get('roomGainDb') ?? 4) : 0;
  const curve = pts ? (f) => at(f) - ref : (f) => (f <= 60 ? gain : f >= 300 ? 0 : gain * (1 - Math.log2(f / 60) / Math.log2(5)));
  return { id, name: id === 'custom' ? t.name : p.name, ...(set ? { set: set.name } : {}), ...(t && t.inferred ? { inferred: true } : {}), curve };
}

// ---- workstream B: the speakers' roll-off (GET /api/validate rollOff, belowBands) -----------------------------------
/**
 * The scored ranges cut at the speakers' roll-off as the gateway cuts them: rollOff=off scores as asked, a number is
 * the roll-off given, else the mock's own (opts.rollOffHz, as if read from 1 m speaker sweeps; null: none found).
 */
function rollOffSplit(asked, param, mockHz) {
  const out = { scored: asked, below: [], hz: null, source: param === 'off' ? 'off' : 'none' };
  if (param === 'off') return out;
  const given = param && param !== 'auto' ? Number(param) : null;
  const hz = given ?? mockHz;
  if (!hz) return out;
  out.hz = hz;
  out.source = given ? 'given' : 'speaker';
  const from = NOMINAL.reduce((b, c) => (Math.abs(Math.log(hz / c)) < Math.abs(Math.log(hz / b)) ? c : b), NOMINAL[0]);
  if (from <= asked[0].lowHz || from >= asked.at(-1).highHz) return out;
  const edge = from * 2 ** (-1 / 6);
  out.scored = []; out.below = [];
  for (const t of asked) {
    if (t.highHz <= from) { if (t.lowHz < edge) out.below.push({ ...t, highHz: Math.min(t.highHz, edge) }); } else if (t.lowHz >= from) out.scored.push(t);
    else { out.below.push({ ...t, highHz: edge }); out.scored.push({ ...t, lowHz: from }); }
  }
  return out;
}

export function validationReport(left, right, q, sets = [], { rollOffHz = null, both = [] } = {}) {
  const hz = logGrid(20, 20000, 240);
  const hasDesign = !!(q.get('designGroup') || q.get('designLeft') || q.get('designRight'));
  const simulated = q.get('simulateEq') === 'true';
  const tg = reportTarget(q, sets);
  const target = tg.curve;
  const asked = q.get('tol') ? parseTol(q.get('tol')) : [{ lowHz: 25, highHz: 500, db: 3 }];
  const roll = rollOffSplit(asked, q.get('rollOff'), rollOffHz); // workstream B: the speakers' roll-off
  const ts = roll.scored;
  const full = q.get('fullTol') ? parseTol(q.get('fullTol')) : [{ lowHz: 20, highHz: 500, db: 3 }, { lowHz: 500, highHz: 10000, db: 4 }, { lowHz: 10000, highHz: 20000, db: 6 }];
  const mk = (ch, ids, mode, level) => {
    // A room mode at 40 Hz (mode dB), a ripple, and above 2 kHz a reflection notch the room EQ does not touch.
    const meas = (f) => target(f) + mode * Math.exp(-((Math.log2(f / 40)) ** 2) / 0.02) + 0.5 * Math.sin(Math.log2(f) * 3) - 5 * Math.exp(-((Math.log2(f / 3150)) ** 2) / 0.01);
    const bandsFor = (rs) => NOMINAL.filter((c) => tolOf(rs, c) !== null).map((c) => {
      const dev = r2(meas(c) - target(c));
      const tol = tolOf(rs, c);
      return { hz: c, lowHz: c * 0.89, highHz: c * 1.12, toleranceDb: tol, measuredDb: r2(meas(c)), targetDb: r2(target(c)), deviationDb: dev, pass: Math.abs(dev) <= tol, ...(hasDesign && ch !== 'LR' ? { predictedDb: r2(meas(c) - 1), errorDb: 1 } : {}) };
    });
    const bands = bandsFor(ts);
    const belowBands = roll.below.length ? bandsFor(roll.below) : [];
    const fullBands = bandsFor(full);
    const measured = hz.map((f) => r2(meas(f)));
    const side = {
      channel: ch, levelDb: level, hz, measured, min: measured.map((v) => r2(v - 1.5)), max: measured.map((v) => r2(v + 1.5)), std: hz.map(() => 0.7), target: hz.map((f) => r2(target(f))),
      positions: ids.map((id, i) => ({ id, db: measured.map((v) => r2(v + (i - 1) * 0.8)) })),
      members: ids.map((id) => ({ id, name: id, chain: 'profile', eq: simulated ? 'unverified' : 'applied', purpose: 'validation', simulated })),
      design: [], simulated, bands, belowBands, pass: bands.every((b) => b.pass), fullBands, fullPass: fullBands.every((b) => b.pass),
      decay: { before: hasDesign ? { fraction: 1, bands: [{ hz: 63, edtS: 0.8, t20S: 0.62, edtReliable: true, t20Reliable: true }, { hz: 125, edtS: 0.5, t20S: 0.48, edtReliable: true, t20Reliable: true }] } : null,
        after: { fraction: 1, bands: [{ hz: 63, edtS: 0.5, t20S: 0.5, edtReliable: true, t20Reliable: true }, { hz: 125, edtS: 0.49, t20S: null, edtReliable: true, t20Reliable: false }] } },
    };
    if (hasDesign && ch !== 'LR') { // the design measurements are per side: nothing predicts both together
      side.predicted = measured.map((v) => r2(v - 1)); side.predictedLevelDb = level;
      side.before = hz.map((f) => r2(target(f) + 10 * Math.exp(-((Math.log2(f / 40)) ** 2) / 0.02))); side.beforeLevelDb = level;
    }
    const spk = q.get(ch === 'L' ? 'speakerLeft' : 'speakerRight');
    if (spk) {
      const stepTimes = Array.from({ length: 120 }, (_, i) => -5 + i * 0.2);
      side.preRing = { id: spk, source: 'predicted', availableMs: 8, preEnergyDb: -37.5, prePeakDb: -40.2, prePeakMs: 3.1, noiseDb: -60, limitDb: Number(q.get('preRingLimitDb') || -25), guardMs: 0.5, pass: true, stepTimes, step: stepTimes.map((t) => (t < 0 ? 0 : 1 - Math.exp(-t))) };
    }
    return side;
  };
  const sides = [];
  if (left.length) sides.push(mk('L', left, 4.5, -30.2));
  if (right.length) sides.push(mk('R', right, 2, -30.6));
  if (both.length) sides.push(mk('LR', both, 1, -27.4));
  const lrPair = left.length && right.length;
  const failed = sides.flatMap((s) => s.bands.filter((b) => !b.pass));
  const pass = failed.length === 0;
  // validate.Summarise's sentences, as far as the pages read them.
  const score = (bs, span, lim) => {
    const ok = bs.filter((b) => b.pass).length;
    const worst = bs.reduce((w, b) => (Math.abs(b.deviationDb) - b.toleranceDb > Math.abs(w.deviationDb) - w.toleranceDb ? b : w), bs[0]);
    const what = `third-octave bands${span ? ` ${span}` : ''}`;
    return ok === bs.length ? `all ${bs.length} ${what} within ${lim} (largest deviation ${sgn(worst.deviationDb)} dB at ${fmtHz(worst.hz)})`
      : `${Math.round((100 * ok) / bs.length)}% of ${what} within ${lim} (${ok} of ${bs.length}); biggest miss ${sgn(worst.deviationDb)} dB at ${fmtHz(worst.hz)}`;
  };
  const scored = `third octaves ${spanText(ts)} within ${limitText(ts)} of the target`;
  const name = (s) => ({ L: 'Left', R: 'Right', LR: 'Both speakers' })[s.channel];
  const summary = [pass ? `Pass: every check is within its limits (${scored}).` : `Not yet: some checks are outside their limits (scored: ${scored}; below).`,
    ...sides.map((s) => `${name(s)}: ${score(s.bands, spanText(ts), limitText(ts))}.${s.simulated ? ' The EQ is simulated on these measurements, not measured through the unit.' : ''}`),
    ...sides.map((s) => `${name(s)}, full range ${spanText(full)} (not what the room EQ changes): ${score(s.fullBands, '', limitText(full))}.`),
    ...sides.filter((s) => s.belowBands.length).map((s) => `${name(s)}, below the speakers' range (they roll off at ${Math.round(roll.hz)} Hz; not scored): ${s.belowBands[0].hz}–${fmtHz(s.belowBands.at(-1).hz)}, biggest deviation ${sgn(s.belowBands.reduce((w, b) => (Math.abs(b.deviationDb) > Math.abs(w.deviationDb) ? b : w)).deviationDb)} dB at ${fmtHz(s.belowBands.reduce((w, b) => (Math.abs(b.deviationDb) > Math.abs(w.deviationDb) ? b : w)).hz)}.`)];
  const notes = [];
  if (!hasDesign) notes.push('No design measurements given (designGroup, or designLeft/designRight): there is no prediction and no before/after comparison.');
  if (tg.set && tg.inferred) notes.push(`The EQ set "${tg.set}" does not record its target; ${tg.name} is read from its name.`);
  const { curve, ...targetInfo } = tg;
  return {
    validation: { group: q.get('group') || undefined, left, right, both }, design: hasDesign ? { left: [], right: [] } : null,
    profile: { name: q.get('profile') || 'maple_v3', bypassed: false, applied: q.get('profile') !== 'none' },
    eq: { source: q.get('eq') || 'context', bands: [{ Fc: 40, dB: -6, Q: 4, channel: 'L' }] }, simulateEq: simulated,
    tolerances: ts, fullTolerances: full, belowTolerances: roll.below,
    rollOff: { hz: roll.hz, fromHz: roll.below.length ? roll.scored[0].lowHz : null, source: roll.source, ...(roll.source === 'speaker' ? { sides: { L: { hz: roll.hz, source: 'speaker', ids: ['spkL'] }, R: { hz: roll.hz, source: 'speaker', ids: ['spkR'] } } } : {}) },
    target: { ...targetInfo, roomGainDb: 4, kneeHz: 60, tiltDbPerOct: 0, refLowHz: 300, refHighHz: 600 }, smoothOct: 1 / 6,
    sides, lr: lrPair ? sides[0].bands.map((b) => ({ hz: b.hz, diffDb: b.hz === 40 ? 2.5 : 0.4, toleranceDb: b.toleranceDb, pass: true })) : undefined,
    lrLevelDb: lrPair ? 0.4 : undefined, summary, pass, notes,
  };
}

/** Measurements with contexts: a design session, then validation around an A/B compare (tag cmp-7). */
export function contextMeasurements() {
  const base = sampleMeasurement();
  const { h, response, ...rest } = base;
  // The bands are the unit's as the take was made (the gateway records them whatever the set is called): "room"'s.
  const ctx = (purpose, profile, eqSet, tag, chain = 'profile') => ({ purpose, profile, eqSet, tag, chain, eq: chain === 'profile' ? 'applied' : 'unverified', bands: eqSet === 'room' ? [{ Fc: 120, dB: -3, Q: 2 }] : [], volumeDb: -32 });
  const mk = (id, name, channel, at, context) => ({ ...rest, id, name, channel, at, ...(context ? { context } : {}) });
  return [
    mk('vB-R', 'B pos 1 R', -2, '2026-11-10T21:12:00Z', ctx('validation', 'theirs', 'room', 'cmp-7')),
    mk('vB-L', 'B pos 1 L', -1, '2026-11-10T21:11:00Z', ctx('validation', 'theirs', 'room', 'cmp-7')),
    mk('vA-R', 'A pos 1 R', -2, '2026-11-10T21:02:00Z', ctx('validation', 'maple_v3', 'room', 'cmp-7')),
    mk('vA-L', 'A pos 1 L', -1, '2026-11-10T21:01:00Z', ctx('validation', 'maple_v3', 'room', 'cmp-7')),
    mk('dR', 'seat R', -2, '2026-11-10T19:01:00Z', ctx('design', 'tweeter_protected_allpass', 'off', undefined, 'flat')),
    mk('dL', 'seat L', -1, '2026-11-10T19:00:00Z', ctx('design', 'tweeter_protected_allpass', 'off', undefined, 'flat')),
    mk('old', 'seat left (8 Nov)', -1, '2026-11-08T18:40:13Z'),
  ];
}

/** The stored set the Measurements page is built around: tonight's seat, speakers and drivers, and 8 Nov's sweeps. */
export function analysisMeasurements() {
  const base = sampleMeasurement();
  const mk = (id, name, channel, at, extra = {}) => {
    const { h, response, ...rest } = base;
    return { ...rest, id, name, channel, at, ...extra, analysis: { ...base.analysis, ...(extra.analysis || {}) } };
  };
  return [
    mk('seatR', 'seat right (micstand)', -2, '2026-11-09T22:54:17Z', { filter: 'flat', analysis: { noiseDb: -55 } }),
    mk('seatL', 'seat left (micstand)', -1, '2026-11-09T22:53:54Z', { filter: 'flat', analysis: { noiseDb: -57 } }),
    mk('nfRw', 'R upper woofer near-field', 3, '2026-11-09T22:51:05Z', { levelDb: -56 }),
    mk('nfLlw', 'L lower woofer near-field', 2, '2026-11-09T22:48:13Z', { levelDb: -56 }),
    mk('nfLuw', 'L upper woofer near-field', 2, '2026-11-09T22:45:22Z', { levelDb: -56 }),
    mk('nfLbad', 'L upper woofer near-field', 2, '2026-11-09T22:40:14Z', { levelDb: -56, analysis: { noiseDb: -13.2 } }),
    mk('nfLt', 'L tweeter near-field', 2, '2026-11-09T22:38:19Z', { levelDb: -56 }),
    mk('nfLm', 'L midrange near-field', 2, '2026-11-09T22:36:43Z', { levelDb: -56 }),
    mk('spkR', 'speaker right 1 m (micstand)', 3, '2026-11-09T22:25:05Z'),
    mk('spkL', 'speaker left 1 m (micstand)', 2, '2026-11-09T22:23:21Z'),
    mk('oldSeatL', 'seat left (8 Nov)', -1, '2026-11-08T18:40:13Z', { origin: 'import', levelDb: 0 }),
    mk('oldSeatR', 'seat right (8 Nov)', -2, '2026-11-08T18:40:13Z', { origin: 'import', levelDb: 0 }),
    mk('oldSpkL', 'speaker left 1 m (8 Nov)', 2, '2026-11-08T18:40:13Z', { origin: 'import', levelDb: 0 }),
  ];
}

const compareLabels = (c) => (c.mode === 'blind' ? c.contenders.map((_, i) => String(i + 1)) : c.mode === 'abx' ? ['A', 'B', 'X'] : c.contenders.map((_, i) => 'ABCD'[i]));
const contenderName = (ct) => ct.profile + (ct.bypass ? ':bypass' : '') + (ct.eq ? `@${ct.eq}` : '');

/** The exact one-sided binomial p-value of k or more right in n by guessing. */
export function binomialP(k, n) {
  if (k <= 0 || n <= 0) return 1;
  let c = 1, sum = 0;
  for (let i = 0; i <= n; i++) {
    if (i >= k) sum += c;
    c = (c * (n - i)) / (i + 1);
  }
  return sum / 2 ** n;
}

/**
 * Curves as compare.CurvesOf gives them, for [{label, contender, offsetDb}]: a room with a bass hump and a falling top
 * at the seat, each contender's filter on it, moved by its offset. DEQX's own room correction (maple_a1_room) lifts
 * everything below 120 Hz by 4 dB; every other profile is flat, whatever its EQ, so tests know the deltas exactly.
 */
function compareCurves(list) {
  const hz = Array.from({ length: 240 }, (_, k) => 20 * 2 ** (k / 24));
  const room = (f, side) => 5 * Math.exp(-((Math.log2(f / 55)) ** 2)) - 1.5 * Math.max(0, Math.log2(f / 2000)) + (side ? 0.5 * Math.sin(f / 300) : 0);
  const filt = (ct, f) => (ct.profile === 'maple_a1_room' && f < 120 ? 4 : 0);
  const r2 = (v) => Math.round(v * 100) / 100;
  const sides = (fn) => {
    const left = hz.map((f) => r2(fn(f, 0)));
    const right = hz.map((f) => r2(fn(f, 1)));
    return { left, right, both: left.map((l, i) => r2(10 * Math.log10((10 ** (l / 10) + 10 ** (right[i] / 10)) / 2))) };
  };
  return {
    hz, smoothingOct: 1 / 6,
    contenders: list.map(({ label, contender, offsetDb }) => ({
      label, name: contenderName(contender), offsetDb,
      atSeat: sides((f, s) => room(f, s) + filt(contender, f) + offsetDb),
      filter: sides((f) => filt(contender, f) + offsetDb),
    })),
  };
}

/** A comparison as the gateway shows it: nothing that identifies a blind contender until it has ended. */
function compareView(c) {
  const ended = !c.active;
  const labels = compareLabels(c).map((label, slot) => {
    if (c.mode === 'abx' && slot === 2) return { label, trimDb: 0 };
    const i = c.perm[slot];
    const lv = { label, trimDb: c.trims[i] };
    if (c.ratings[i]) lv.rating = c.ratings[i];
    if (c.mode !== 'blind' || ended) Object.assign(lv, { contender: c.contenders[i], name: contenderName(c.contenders[i]) });
    if (c.mode === 'ab' || ended) Object.assign(lv, { loudnessDb: c.loud[i], predictedDb: c.pred[i], offsetDb: c.pred[i] + c.trims[i] });
    return lv;
  });
  const v = { id: c.id, mode: c.mode, blind: c.mode !== 'ab', active: c.active, created: c.created, seat: c.seat, labels };
  if (c.prefer === -1) v.preference = 'none';
  else if (c.prefer !== undefined) v.preference = compareLabels(c)[c.perm.indexOf(c.prefer)];
  if (c.current) v.current = c.current;
  if (ended) v.ended = '2026-11-10T20:10:00Z';
  if (ended && c.endedIdle) v.endedIdle = true;
  if (c.trials) {
    const answered = c.trials.filter((t) => t.answer >= 0);
    const next = c.trials.findIndex((t) => t.answer < 0);
    v.abx = { trials: c.trials.length, answered: answered.length };
    if (!ended && next >= 0) v.abx.trial = next + 1;
    if (ended) {
      const right = answered.filter((t) => t.answer === t.x).length;
      Object.assign(v.abx, { correct: right, pValue: binomialP(right, answered.length), log: c.trials.flatMap((t, n) => (t.answer < 0 ? [] : [{ n: n + 1, x: 'AB'[t.x], answer: 'AB'[t.answer], correct: t.answer === t.x }])) });
    }
  }
  return v;
}

// ---- Library › Runs (workstream A): runs as GET /api/runs lists them ------------------------------------------------

const sideOfChannel = (ch) => (ch === -1 || (ch >= 0 && ch % 2 === 0) ? 'L' : 'R');

/** The runs recorded with the measurements (context.run), newest first, shaped as the gateway lists them. */
export function storedRuns(measurements) {
  const byRun = new Map();
  for (const m of [...measurements].sort((a, b) => (a.at < b.at ? -1 : 1))) {
    const r = m.context && m.context.run;
    if (!r) continue;
    if (!byRun.has(r.id)) byRun.set(r.id, { id: r.id, kind: r.kind, at: m.at, end: m.at, inferred: false, count: 0, positions: 0, tags: [], groups: [], sweeps: [], notes: [] });
    const run = byRun.get(r.id);
    run.end = m.at;
    run.count++;
    if (m.context.tag && !run.tags.includes(m.context.tag)) run.tags.push(m.context.tag);
    run.sweeps.push({ id: m.id, name: m.name, side: sideOfChannel(m.channel), channel: m.channel, pos: r.pos, take: r.take || 1, step: r.step || '', at: m.at, purpose: m.context.purpose, subject: m.context.subject });
  }
  return [...byRun.values()].map((r) => ({ ...r, positions: new Set(r.sweeps.filter((s) => s.pos > 0).map((s) => s.pos)).size }))
    .sort((a, b) => (a.at < b.at ? 1 : -1));
}

/**
 * The author's 11 Nov runs, as the gateway infers them: the 18:28 auto run started during comparison b6fda34d (14 sweeps:
 * three L/R takes, the EQ-off pair, three target rounds) that made "target B&K 1974 2026-11-11 18:35", the Validate run
 * of that set at 18:50, the unattended seat loop (stored as speaker sweeps), speaker takes and a manual seat session
 * of 10 Nov. {measurements, runs, groups, sets}.
 */
export function runsFixture() {
  const { h, response, ...rest } = sampleMeasurement();
  const measurements = [];
  const runs = [];
  const bk = 'target B&K 1974 2026-11-11 18:35';
  const iso = (d) => d.toISOString().replace('.000Z', 'Z');
  const add = (run, id, name, channel, at, ctx, sweep) => {
    measurements.push({ ...rest, id, name, channel, at: iso(at), context: { chain: 'profile', eq: 'applied', profile: 'maple_a1_room', bands: [], volumeDb: -30, ...ctx } });
    run.sweeps.push({ id, name, side: sideOfChannel(channel), channel, at: iso(at), purpose: ctx.purpose, subject: ctx.subject === 'speaker' && ctx.tag?.startsWith('seat-loop-') ? 'seat' : ctx.subject, step: '', ...sweep });
  };
  const mkRun = (over) => ({ inferred: true, tags: [], groups: [], sweeps: [], notes: [], ...over });
  const score = { pct: 93, pass: false, left: { pct: 93, within: 13, of: 14 }, right: { pct: 93, within: 13, of: 14 },
    target: { id: 'bk1974', name: 'B&K 1974', set: bk }, tolerance: '±3 dB, 25–500 Hz', run: 'validate-20261111-185000',
    query: new URLSearchParams({ left: 'vL', right: 'vR', targetSet: bk }).toString() };

  // The auto run.
  const auto = mkRun({ id: 'auto-20261111-182810', kind: 'auto', label: 'Auto run · 11 Nov 18:28', inferredFrom: 'name', tags: ['b6fda34d'], groups: ['auto 2026-11-11 18:28'],
    purpose: 'design', subject: 'seat', profile: 'maple_a1_room', eqSet: 'micstand + mid dip',
    set: { name: bk, target: { id: 'bk1974', name: 'B&K 1974', inferred: true }, created: '2026-11-11T18:35:00Z', inferred: true }, score,
    notes: ['Grouped by the stamp in its sweeps\' names: they were stored before runs were recorded.'] });
  let t = new Date('2026-11-11T18:28:10Z');
  let n = 0;
  const autoTake = (name, ch, eqSet, sweep) => {
    add(auto, `a${String(n++).padStart(2, '0')}`, `auto 2026-11-11 18:28 ${name}`, ch, t, { purpose: 'design', subject: 'seat', tag: 'b6fda34d', compare: 'b6fda34d', eqSet }, sweep);
    t = new Date(t.getTime() + 30e3);
  };
  for (let i = 1; i <= 3; i++) {
    autoTake(`L ${i}`, -1, 'micstand + mid dip', { pos: 1, take: i });
    autoTake(`R ${i}`, -2, 'micstand + mid dip', { pos: 1, take: i });
  }
  autoTake('EQ off L', -1, 'off', { pos: 1, take: 1, step: 'eq-off' });
  autoTake('EQ off R', -2, 'off', { pos: 1, take: 1, step: 'eq-off' });
  for (let k = 1; k <= 3; k++) {
    autoTake(`target ${k} L`, -1, 'custom', { pos: 1, take: 1, step: `target-${k}` });
    autoTake(`target ${k} R`, -2, 'custom', { pos: 1, take: 1, step: `target-${k}` });
  }
  Object.assign(auto, { at: auto.sweeps[0].at, end: auto.sweeps.at(-1).at, count: 14, positions: 1 });

  // The Validate run of the set it made.
  const val = mkRun({ id: 'validate-20261111-185000', kind: 'validate', label: 'Validation · 11 Nov 18:50', inferredFrom: 'tag', tags: ['validate 2026-11-11 18:50'], groups: ['validate 2026-11-11 18:50'],
    purpose: 'validation', subject: 'seat', eqSet: bk, score, validates: bk });
  add(val, 'vL', 'Validate · B&K · maple a1 room · L', -1, new Date('2026-11-11T18:50:00Z'), { purpose: 'validation', subject: 'seat', tag: 'validate 2026-11-11 18:50', eqSet: bk }, { pos: 1, take: 1 });
  add(val, 'vR', 'Validate · B&K · maple a1 room · R', -2, new Date('2026-11-11T18:50:20Z'), { purpose: 'validation', subject: 'seat', tag: 'validate 2026-11-11 18:50', eqSet: bk }, { pos: 1, take: 1 });
  Object.assign(val, { at: val.sweeps[0].at, end: val.sweeps.at(-1).at, count: 2, positions: 1 });

  // The seat loop, stored as speaker sweeps.
  const loop = mkRun({ id: 'loop-20261111-190000', kind: 'loop', label: 'Seat loop · 11 Nov 19:00', inferredFrom: 'tag', tags: ['seat-loop-1111'], purpose: 'validation', subject: 'seat', eqSet: bk,
    score: { ...score, pct: 89, run: 'loop-20261111-190000', query: 'left=loopL1%2CloopL2&right=loopR1%2CloopR2&targetSet=' + encodeURIComponent(bk).replace(/%20/g, '+') },
    notes: ['Read as seat takes: they were stored as speaker sweeps, but the seat loop\'s tag says what they are.'] });
  for (let i = 1; i <= 2; i++) {
    for (const [ch, s] of [[-1, 'L'], [-2, 'R']]) {
      add(loop, `loop${s}${i}`, `v4 -20 ${s} ${i}`, ch, new Date(Date.parse('2026-11-11T19:00:00Z') + (i - 1) * 120e3 + (ch === -2 ? 20e3 : 0)),
        { purpose: 'validation', subject: 'speaker', subjectFrom: 'tag', tag: 'seat-loop-1111', eqSet: bk }, { pos: 1, take: i });
    }
  }
  loop.sweeps.sort((a, b) => a.take - b.take || (a.side < b.side ? -1 : 1));
  Object.assign(loop, { at: '2026-11-11T19:00:00Z', end: '2026-11-11T19:02:20Z', count: 4, positions: 1 });
  for (const m of measurements) if (m.context.tag === 'seat-loop-1111') m.context.subject = 'seat';

  // Speaker takes at 1 m.
  const spk = mkRun({ id: 'speaker-20261111-140000', kind: 'speaker', label: 'Speaker run · 11 Nov 14:00', inferredFrom: 'time', purpose: 'design', subject: 'speaker' });
  add(spk, 'spkL', 'speaker left 1 m', 2, new Date('2026-11-11T14:00:00Z'), { purpose: 'design', subject: 'speaker', eqSet: 'off' }, { pos: 0, take: 1 });
  add(spk, 'spkR', 'speaker right 1 m', 3, new Date('2026-11-11T14:01:00Z'), { purpose: 'design', subject: 'speaker', eqSet: 'off' }, { pos: 0, take: 1 });
  Object.assign(spk, { at: spk.sweeps[0].at, end: spk.sweeps.at(-1).at, count: 2, positions: 0 });

  // A manual seat session of 10 Nov, three positions.
  const man = mkRun({ id: 'manual-20261110-210000', kind: 'manual', label: 'Manual run · 10 Nov 21:00', inferredFrom: 'group', groups: ['seat 10 Nov'], purpose: 'design', subject: 'seat' });
  for (const [i, min] of [[1, 0], [2, 2], [3, 9]]) {
    add(man, `seat-${i}L`, `seat pos ${i} L`, -1, new Date(Date.UTC(2026, 10, 10, 21, min, 0)), { purpose: 'design', subject: 'seat', eqSet: 'off' }, { pos: i, take: 1 });
    add(man, `seat-${i}R`, `seat pos ${i} R`, -2, new Date(Date.UTC(2026, 10, 10, 21, min, 20)), { purpose: 'design', subject: 'seat', eqSet: 'off' }, { pos: i, take: 1 });
  }
  Object.assign(man, { at: man.sweeps[0].at, end: man.sweeps.at(-1).at, count: 6, positions: 3 });

  runs.push(loop, val, auto, spk, man);
  measurements.sort((a, b) => (a.at < b.at ? 1 : -1));
  const groups = [{ name: 'auto 2026-11-11 18:28', left: ['a00', 'a02', 'a04'], right: ['a01', 'a03', 'a05'], missing: [] }, { name: 'seat 10 Nov', left: ['seat-1L', 'seat-2L', 'seat-3L'], right: ['seat-1R', 'seat-2R', 'seat-3R'], missing: [] }];
  const sets = [{ name: bk, bands: [{ Fc: 45, dB: -5, Q: 4, channel: 'L' }], target: { id: 'bk1974', name: 'B&K 1974', inferred: true }, created: '2026-11-11T18:35:00Z', createdFrom: 'name', run: auto.id, runInferred: true },
    { name: 'micstand + mid dip', bands: [{ Fc: 120, dB: -3, Q: 2 }] }];
  return { measurements, runs, groups, sets };
}
// ---- end of Library › Runs ------------------------------------------------------------------------------------------
