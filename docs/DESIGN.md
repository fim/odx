# odx — design

odx is **one Go binary** that runs always-on on a computer near the unit: a Mac, where it has been used, or a Linux
machine (amd64 or arm64), where it is built and unit-tested but has not yet run on real hardware against a real unit
(see "Systems" below). `odx serve` is the gateway and web UI; every other `odx …` subcommand is a
thin CLI client of that gateway. This file is the design reference: what each part does and why it is built that
way. The unit's own protocol is in `docs/API-MAP.md`.

| Looking for | Section |
|---|---|
| Architecture | Why a gateway · Packages |
| Safety rules | Rules · Write classes |
| The HTTP API | HTTP API (v1), with EQ sets, the restore point, the EQ designer and spatial averaging after the table |
| The pages | Web UI |
| Measurement | Measuring with any microphone · The streamer and the gateway's microphone · Validation after a fix · Runs |
| Correction | Speaker correction · In-room correction · Filter audition · Comparisons |
| The listener's own data | Favourites, notes and input names |
| Streaming | Network players (and `docs/STREAMER.md`, `docs/ROON.md`) |
| AI clients | MCP (and `docs/MCP.md`) |
| Flags, files, installing | Config · HTTPS |
| Multi-way speakers (scope, not built) | `docs/MULTIWAY.md` |

```
 browser / phone ──HTTP+SSE──┐
 MCP client ─────HTTP /mcp───┤
 odx mcp (stdio) ───HTTP─────┤
 odx CLI ────────HTTP────────┤  odx serve (gateway, :7341)
                             │   ├─ rpc conn  ws://unit:9001  (one, kept open, pushes → state cache)
                             │   ├─ status    ws://unit:4320  (on demand; results cached 10 s, failures 5 s)
                             │   └─ volumio   http://streamer:3000
```

## Why a gateway
- It holds **one** upstream connection, where the stock UI opens seven. State is cached and updated by
  `MixerBase.clientSync` pushes, so reads are instant and the unit never gets polled by clients.
- Clients talk to the gateway, never to the unit, so a phone needs neither mDNS nor the unit's address. The gateway
  reaches the unit by its factory mDNS name, or whatever `--unit` says (Config).
- It gives a clean HTTP API instead of jrpc-oo internals.
- **Safety lives in one place**: only typed operations exist. There is no generic RPC passthrough, and the dangerous
  server methods (API-MAP §4) are never referenced in code.

## Packages
| Package | Responsibility |
|---|---|
| `internal/jrpc` | jrpc-oo client over WebSocket: handshake (advertises push handlers), calls with `params.args`, all three frame forms, server→client requests answered, per-call timeouts. No DEQX knowledge. |
| `internal/unit` | DEQX domain: parses mixer elements, `State` (volume, mute, source, trims, profile, delays, PEQ), source table, dB quantisation and limits. Typed ops over a `jrpc` caller. |
| `internal/gateway` | Connection supervisor (reconnect with backoff), state cache, event fan-out, HTTP API, SSE, embedded web UI. |
| `internal/volumio` | Volumio REST client (state, transport). |
| `internal/secret` | Small files encrypted at rest: a 32-byte key in the macOS login keychain through `security(1)` (stdin only, read back, cached) or in memory for tests, AES-256-GCM sealing behind a magic line, atomic 0600 writes. Used by the comparison store (unsealed, 0600, where there is no keychain: Linux). |
| `internal/average` | Spatial averaging of in-room measurements: smoothed magnitudes on a log grid, power or dB average, band normalisation, weights, per-frequency spread. |
| `internal/roomeq` | Room EQ cuts from one in-room sweep or from an averaged magnitude response with its spread. |
| `internal/validate` | Checks after a fix: tolerance bands per third octave, L/R, pre-ringing, the plain-language summary; the purpose and tag vocabulary. |
| `internal/compare` | Listening comparisons: the K-weighted loudness prediction that level-matches contenders, and the labelled / blind / ABX session with its secret and the binomial p-value. Pure. |
| `internal/prefs` | The listener's favourites, dated notes, orphans and local input names: one JSON file, validation and bounds (shared by the gateway, the CLI and the MCP schemas). Pure. |
| `internal/signal` | Steady test signals for the streamer: band-limited pink noise (RMS level, deterministic) and a sine tone. |
| `internal/media` | The music folder (`os.Root`: nothing outside it, links included), decoding to 48 kHz stereo natively (a 48 kHz WAV) or through ffmpeg on the opened file, and WAVs generated on demand (seekable, for range requests). |
| `internal/capture` | Recording a microphone on the gateway's computer through ffmpeg: its avfoundation input on macOS, its ALSA input on Linux (the system is chosen at run time behind one interface, so both are tested everywhere). Devices, the one chosen by a piece of its name, a stream or a fixed recording; silence and refusals explained for the system they happen on; a real-time `Fake` for tests. |
| `internal/alsa` | Linux's sound devices as the kernel lists them in `/proc/asound`: cards, each card's devices and whether they play or record, their ALSA names, and what an open device runs at. Plain file reading, no Linux-only code. Used by the capture and the wired output. |
| `internal/live` | The transfer function from music: PHAT alignment, clock-drift tracking, H and coherence (one input, or left and right separated), per-state averages, impulses. Pure. |
| `internal/streamer` | The gateway as a network player (docs/STREAMER.md): the contract front ends are built against, the hub (one session, newest wins), the ffmpeg decoder, the wired (CoreAudio through ffmpeg on macOS, ALSA through aplay on Linux) and wireless (endless HTTP stream) outputs, the reference ring and its fixed-rate timeline. No gateway knowledge. |
| `internal/status`, `internal/levels` | The unit's other services: DeqxStatus getters on :4320 (identity, audio settings, board health; its setters are never called) and the level-meter stream on :9002. |
| `internal/fir` | The unit's profile FIR (one 8-channel 48 kHz WAV): parse, encode in both layouts the unit stores, frequency response, and `Check`, the upload rules (taps, gain, the tweeter rule). `firtest` builds a synthetic profile for tests. |
| `internal/measure` | The unit's own sweep engine on wss :9000 (setup mode): the client, impulse peak and polarity, first reflection, gated response, a REW-importable WAV, harmonic distortion from the raw sweep. `measuretest` is its fake. |
| `internal/sweep` | The gateway's own stimulus for any microphone: Novak's synchronised exponential sweep, its inverse, and the analysis of a recording into an impulse and distortion. |
| `internal/correct` | Speaker correction (one FIR per side from a measured impulse) and the in-room correction (`DesignRoom`); packing filters into a profile the unit accepts. |
| `internal/analysis` | Views of a stored impulse: waterfall, spectrogram, phase, group delay, step response, decay times, and the same after a simulated EQ. Pure. |
| `internal/audition` | Hearing a filter before it is installed: convolution of the streamed music with a candidate or installed filter, with crossfades. |
| `internal/dsp`, `internal/resample`, `internal/wavio` | Shared primitives: FFT and smoothing; windowed-sinc resampling of filter coefficients to 48 kHz; a WAV reader for what measurement and filter-design programs export. |
| `internal/rew`, `internal/miccal` | Reading other tools' files: parametric-EQ text of the REW / Equalizer APO family; microphone calibration files. |
| `internal/raop`, `internal/upnp`, `internal/slimproto`, `internal/spotify`, `internal/roon` | The network player's front ends (AirPlay 1, UPnP/DLNA, Squeezebox, Spotify Connect through go-librespot as a separate program) and the read-only Roon extension that supplies now-playing data (docs/STREAMER.md, docs/ROON.md). |
| `internal/writes` | The write classes and the set a gateway allows (Write classes). |
| `internal/origin`, `internal/tlscert`, `internal/netx` | Which browser requests may write (Rules); the local CA and server certificate (HTTPS); HTTP clients that resolve `.local` names over IPv4 on every dial. |
| `internal/apierr` | The gateway's error answers, read by its HTTP clients (the CLI and the MCP server). |
| `internal/mcpserver` | MCP tools, resources and prompts over the HTTP API; the `/mcp` handler. |
| `cmd/odx` | CLI: `serve`, `mcp` (stdio MCP server) and client subcommands over the gateway's HTTP API. |
| `web/` | The web UI, static files embedded into the binary. |

## Rules
- **TDD against recorded fixtures** (`fixtures/`). Tests use an in-process fake jrpc-oo server that replays them; no
  test touches the unit.
- **Writes the gateway may perform:** Master volume and mute; source (`Control` 0–8 only, never 9 or 10, which are
  calibration); output trims, mutes and inverts; profile select, bypass, duplicate, rename, delete, import; channel
  delays; PEQ bands. Each class was exercised live on a PRE-8, muted and restored, before the gateway offered it (`docs/API-MAP.md`
  §3.4, §3.5).
- **Volume ceiling:** the gateway refuses Master above `--max-volume`, default **−30 dB**. A typo like `odx vol 0`
  must not drive the amps at full scale, and a first start on a system nobody has described to the gateway must not
  be loud: the default is low on purpose, to be raised to what is loud but safe on that system.
- **Measurements (setup mode only):** the gateway drives the unit's own sweep engine on
  wss :9000 (`internal/measure`). It may write the unit's temporary measurement filter (`fir-measure`), and nothing
  else on the unit's disk, and only while the unit is in setup mode. The tweeter outputs (6, 7) are never swept and
  never carry the measurement filter: DEQX's own "tweeter protection" writes an empty file. A whole-side sweep must
  name the outputs the measurement filter goes on. Master is capped at `--max-sweep`, default **−20 dB** and never
  above the volume ceiling (left unset, it follows a lower `--max-volume` down), for the sweep (−32 dB measured
  well on the development system). :9000 presents the unit's self-signed certificate, so that one dial
  skips verification (`netx.InsecureClient`).
- **Setup write and a stale Control:** the unit may go on reporting the replaced `Control` after an acknowledged
  write; the gateway's own write holds until the unit says something else, Mode leaves setup *after setup was seen*
  (a late Mode from before the write does not count), a setup that never engages passes `SetupEngageLimit` (8 s), or
  the connection is renewed (`docs/API-MAP.md` §3.6).
- **Tweeter outputs (6, 7) on upload (`docs/MULTIWAY.md` phase 0):** every filter and every bypass filter
  the gateway sends (`/api/import/fir`, `/api/profile/import`, correction installs) passes `fir.Check`, whose tweeter
  rule is always on: on 6 and 7, at most −20 dB anywhere from 0.4×edge to the edge and at most −30 dB anywhere
  below 0.4×edge, the edge being 500 Hz (so −20 dB to 500 Hz and −30 dB to 200 Hz, read off the factory
  `tweeter_protected_allpass`, which measures −41 and −52 dB there). A filter that passes may go on 6 or 7 with no
  flag. The importer may raise the edge to its tweeters' real protection frequency (`tweeterProtectHz`, 500–20000;
  never lower). The one override is `fullRangeOnHighOutputs`, a statement that 6 and 7 drive full-range speakers,
  not tweeters; it lifts the rule for them and is logged (warn, "tweeter high-pass rule lifted"). The old
  `allowFullRangeHigh`, which was both the only way onto 6 and 7 and the switch that turned the rule off, is
  refused by name when true. Our own corrections never go on 6 or 7 (`correct.Profile`).
- **The bypass the gateway builds keeps band limits.** `correct.Profile` (our corrections: full range by design)
  writes a unit impulse per driven output, as profiles made by the stock setup app have. `correct.ProfileWith` (imports) writes the unit
  impulse only on an output whose filter is full range (neither its 20–50 Hz nor its 10–20 kHz band wholly more
  than 15 dB under its peak); a band-limited output, and every tweeter output whatever its filter, gets its main
  filter again. DEQX's app writes the crossover without the correction there; an imported filter cannot be split,
  and a unit impulse would be full range into a tweeter the moment the bypass is selected (Tune selects it by
  itself). So on such an output the bypass is safe but not uncorrected. Not covered yet (phase 2, with a layout):
  bypass forms of profiles made elsewhere, a profile document imported without a bypass (the unit generates one;
  the one case seen kept the tweeter high-pass), and drivers behind a crossover on outputs 0–5, which no rule knows
  about.
- No retries on non-idempotent operations. One timeout per call (15 s by default: a full mixer read reached 8.9 s on
  a busy unit), 60 s for profile import/export, errors surfaced as-is. A profile operation that outlives its HTTP
  request keeps waiting (up to 5 min) for the unit's answer, then reloads the profile list.
- Volume writes are coalesced: at most one in flight, queued requests merge into one write of the latest target,
  and every merged request gets that write's real outcome. Relative steps and mute toggles build on our own last
  command for 2 s, because the unit's confirming push lags the write.
- Pushes are handled strictly in order. A periodic full resync never overwrites an element pushed during the read.
- Only the mixer read is required for a session; profile, delay and PEQ reads are best effort.
- Writes must be `application/json` and pass the origin rule (`internal/origin`). There is no login, so this is what
  stops another web page from driving the unit. A request without `Origin` (curl, the CLI, MCP clients) passes. A
  browser request passes only when `Sec-Fetch-Site`, if sent, is `same-origin` or `none`, its `Origin` names the
  request's own host and port, and that host is an IP literal, `localhost`, or an allowed name: this machine's mDNS
  name (`<hostname>.local`, from `os.Hostname`) plus each `serve --allowed-host NAME` (repeatable). The host rule is
  what defeats DNS rebinding, where the attacker's domain is made to resolve to the gateway so that the page's
  `Origin` and the `Host` header agree on that domain and a same-host test passes. `.local` names are not trusted
  wholesale, since any device on the LAN can answer mDNS for any name; only listed names are (the simpler of the two
  sound options; the other, resolving `Host` and checking the address is ours, needs a lookup per write and fails
  oddly when mDNS is slow). Opening the UI under any other DNS name needs `--allowed-host` for writes to work. The
  same rule guards `/mcp`. Profile operations must name a profile the unit has.
- **A gateway writes only the classes it was started with** (`serve --writes`, default `none`): see Write classes.

## Write classes (`serve --writes`)
A gateway with no login answers anyone on the LAN, so it makes no write to the unit or its streamer unless whoever
runs it said which kinds it may make. `internal/writes` names five classes; `odx serve --writes`
(env `ODX_WRITES`; the flag wins) takes `none` (the default: read-only), `all`, or a comma list of them. The zero
`gateway.Config.Writes` allows none, so a gateway built without saying is read-only too.

A write may need several classes, and is refused unless all are allowed.

| Class | Routes (`internal/gateway/writes.go`, `writeRoutes`) |
|---|---|
| `level` | `POST /api/volume`, `/api/mute`, `/api/source`; and the Master of a playback or sweep (below) |
| `stream` | `POST /api/stream/{cmd}`, `/api/streamer/{output,control,volume-mode,frontend}`, `/api/play`, `/api/play/stop`; and every playback through a streamer (below), the wireless output included |
| `tone` | `PUT /api/peq`, `POST /api/peq/import`, `/api/peq/sets/{name}/apply`, `/api/peq/{off,on}`, `/api/trim`, `/api/delay`, `/api/roomeq/apply`, `/api/undo` |
| `profile` | `POST /api/profile`, `/api/profile/{bypass,rename,duplicate,delete,import}`, `/api/correct/install`, `/api/import/fir` |
| `measure` | `POST /api/setup`, `/api/measure/{sweep,auto,stop}`, `/api/validate/now`, `/api/live`, `/api/live/stop`, `/api/streamer/test`, `/api/restore-point`, `/api/restore-point/restore`, `/api/compare`, `/api/compare/{id}/{select,trim}` |

- **Playback is classed the same whatever the route**: a test signal (sweep, pink noise,
  tone) is `measure`; playing anything through a streamer (the DEQX's, or the gateway's own network player) is
  `stream`, which includes putting the DEQX on its streaming input for the playback and back; setting Master for it is
  `level`. So `POST /api/measure/sweep` (the unit's engine at the sweep's Master) needs measure and level;
  `/api/measure/auto` and `/api/validate/now` (a sweep through the DEQX's streamer at its Master) measure, stream and
  level; `/api/streamer/test` (a test signal through the network player at a fixed level) measure and stream;
  `POST /api/play` stream, plus measure for a sweep, noise or tone and level for a `levelDb` or `volumeDb`; `POST
  /api/live` measure, plus stream unless `source` is `streamer` (listening to the network player plays nothing) and
  level for a `volumeDb`. The last two are read from the body (`writeBody`), in `gateWrites` itself: it reads the
  body (at most 1 MB, as the handlers do) and hands it on whole. A comparison's `select` and `trim` stay `measure`
  alone although they switch profile, EQ and Master: that is what a comparison is, and `measure` is the class that
  allows it.
- **Every route that is not a read is in the table**, with its classes or with `nil` when it touches only the
  gateway's own files (measurements, groups, EQ sets, prefs, calibrations, comparisons' records) or
  computes a preview: `POST /api/peq/import/preview` is the REW import's dry run as a route of its own, so a
  read-only gateway still shows what an import would leave (the old `dryRun` on `/api/peq/import` still works, under
  `tone`). A test reads the package's source for every `HandleFunc` with POST, PUT, DELETE or PATCH and fails on
  one that is not listed, so a new route is classed when it is added. `PUT /api/peq/sets/{name}` reads the unit's
  bands when none are given and stores a set: no class.
- **Two that may surprise:** `POST /api/live/stop` (stopping is in the class that starts); `POST /api/restore-point`
  (taking a point writes only a file, but the watchdog puts a point back by itself, so a point may only be taken
  where it may be put back; a point loaded from disk at start is only ever offered, never put back by the watchdog).
- **Refused first.** `gateWrites` sits between the JSON/origin guard and everything else: it asks the mux which
  pattern the request matches (`ServeMux.Handler`) and answers 403 `{"error": missing.Refusal(), "class": first,
  "classes": [every missing class]}` ("writes of class tone (EQ, trims, delays, room EQ and undo) are off on this
  gateway: start odx serve with --writes tone (or all; env ODX_WRITES) to allow them"; with several, "writes of
  classes level (…), stream (…) and measure (…) are off … --writes level,stream,measure …") before the restore point's bookkeeping of a run's writes
  (which reads the unit), before `notBlind`, and before the handler. So a refused write reaches neither the unit nor
  any side effect (setup mode, playback, a profile switch, a run marked disturbed).
- **The wireless output needs `stream`.** It starts the DEQX's own streamer, which sets the unit's volume as it
  starts, and it is reached without a route (a test signal through the hub, a network player's music). Without
  `stream` it is unavailable as it is without `--wireless-out`: not selectable, a remembered choice of it not used,
  its state naming the flag, `volumioPlayer.Play` refuses, `GET /api/streamer/live.{flac,wav}` (which the DEQX's
  streamer fetches by itself) answers 403 so it never connects, and a connection that got through anyway is failed
  without the Master hold. The front ends themselves are opted into with
  `--frontends` and, wired, play to a device of this computer, not to the unit: they are not a class.
- **Who sees it.** The snapshot and `GET /api/info` carry `writes`, the allowed classes (`[]` for none). The pages
  disable what is off (Web UI, "Write classes"); `odx status` prints `writes   none (read-only)` or the list; the CLI's
  writes print the refusal as their one error line. MCP (below) registers only the write tools of allowed classes.
- **`--writes` given empty** (`--writes ""`, `--writes=`) is refused, not taken for "use `ODX_WRITES`".
- **Installing:** the plist template never passes `--writes`; it is a line the machine's user adds to `serve-flags` (`--writes` and
  `all`, two lines). `install.sh` warns when the installed agent has none (an empty `--writes=` counts as none) and a gateway ran before ("the gateway is now
  read-only"), and says so as a note on a first install.

## HTTP API (v1)
Errors are `{"error": "..."}` with 400 (bad input), 404 (no such profile), 415 or 403 (write guard), 422 (safety
limit), 502 (unit refused or failed), 503 (unit not connected), 504 (timeout).

| Method | Path | Body / result |
|---|---|---|
| GET | `/api/state` | full snapshot. `peqStale: true` (absent otherwise) says the last read of the unit's bands failed (after a profile switch, a write's read-back, a periodic re-read): `peq` is then what was read before and may be another profile's, so a client must not write it back anywhere (a "keep what was there" restore refuses); the next read that works clears it. The gateway keeps the same rule: a measurement taken meanwhile records its EQ as unknown (context `eqSet: "unknown"`, no `bands`; reports and predictions treat it as carrying no EQ, a design measurement so marked is refused for a prediction, 409), and what would be computed from or play the unit's own bands (`GET /api/validate` with `eq=unit`, or `eq=context` falling back on the unit; a comparison or preview with the active profile "as stored") is refused, 409: "the unit's EQ could not be read after the last profile switch; switch profile again or reconnect". `restorePoint: {"id", "reason", "run"?, "at", "matches", "live", "disturbed"?}` (absent with none, and during a blind test) is the pending restore point of a measurement run: `matches` says the unit already holds all of it, `live` that its run is still heard from, `disturbed: true` that somebody else changed the unit while the run was at work (never `live` then; see The restore point) |
| GET | `/api/events` | SSE: a `state` event with the full snapshot on connect and on every change (it is ~2 KB) |
| GET | `/api/levels` | SSE: `levels` events, `{"in": [dBFS…], "out": [dBFS…]}`, from the unit's meter stream (:9002), while a client listens |
| POST | `/api/volume` | `{"db": -30}` or `{"delta": 1}` → `{"volumeDb": applied}` |
| POST | `/api/mute` | `{"muted": true}` or `{"toggle": true}` |
| POST | `/api/source` | `{"source": "optical1"}` (aliases such as `opt 1`, `AES-3`, and the inputs' names, e.g. `tv`, accepted case-insensitively; a name two inputs share is refused) → `{"source", "label"}` |
| POST | `/api/profile` | `{"name": "...", "bypass": false}` → snapshot |
| POST | `/api/profile/rename`, `/duplicate`, `/delete` | `{"from","to"}` / `{"name"}` → snapshot |
| POST | `/api/profile/bypass` | `{"on": bool}`: the active profile's bypass version or back, the active profile read under the profile lock → snapshot; 404 without a bypass version |
| POST | `/api/trim` | `{"channel": 0-7, "db"?, "muted"?, "inverted"?}` |
| POST | `/api/delay` | `{"channel": 0-7, "samples": 0-48000}` |
| PUT | `/api/peq` | `{"bands": [{"Fc","dB","Q","channel"?}]}` |
| GET | `/api/status` | DeqxStatus: versions, voltages, sample rate; `errors` lists getters that failed |
| GET | `/api/info` | where things are kept (`files`: `measurements`, `eqSets`, `groups`, `prefs`, `micCal`; empty = memory only), `maxVolumeDb`, `maxSweepDb`, `mcp`, `writes`, `setupUrl`, the measurement count: Library › Sound & unit. (`/api/tls` and `/odx-ca.pem` come from `serve` itself) |
| GET | `/api/diag` · `/api/diag/{id}` | the unit's diagnostic logs (:4321, read-only): the list, and one log as plain text; only ids the unit lists are fetched |
| GET | `/api/stream` · POST `/api/stream/{play,pause,stop,toggle,next,prev}` | Volumio |
| GET | `/api/profile/export?name=` | importable `.deqx-profile.json` |
| GET | `/api/profile/measurements?name=` | the profile's stored measured and verification data, raw (`{"measured", "verification"}`, null when absent) |
| GET | `/api/profile/outputs?name=` | `{name, outputs}`: the unit outputs (0–7) the profile's filter drives (its non-silent channels), read through the export once and kept until a profile operation changes the name (`cachedProfileFIR`); 409 during a blind test. Library › Sound & unit asks one profile at a time |
| POST | `/api/profile/import` | `{"profile": {...}, "name"?, "tweeterProtectHz"?, "fullRangeOnHighOutputs"?}`; the FIR and the bypass FIR (if the document has one) are safety-checked (fir.DefaultRules, tweeter rule always on; see Rules). `allowFullRangeHigh: true` is refused (400) |
| POST | `/api/peq/import` | `{"text": REW filter export, "channel"?: "L"/"R", "append"?, "dryRun"?}`; `dryRun` answers `{imported, bands, preampDb, dryRun: true}`, the bands the import would leave (from the snapshot's, none while the EQ is off) and sends nothing (it needs `tone` all the same) |
| POST | `/api/peq/import/preview` | the same body without `dryRun`: the dry run's answer, needing no write class (Write classes); Sound & unit reviews the bands, then writes them with `PUT /api/peq` |
| GET | `/api/peq/limits` | `{fcMinHz, fcMaxHz, gainMinDb, gainMaxDb, qMin, qMax, channels}`: the band limits every EQ write is checked against (`unit.PEQBandLimits`, enforced by `ValidateBands`), inclusive; needs no unit |
| GET | `/api/peq/sets` | `{"sets": [{"name","bands","target"?,"created"?,"createdBefore"?,"createdFrom"?,"run"?,"runInferred"?}] (by name), "off": bool, "warning"?}`; `warning` when the sets file could not be read and its backup was loaded (below); `target` (see EQ set targets below), with `inferred: true` when read from the set's name; `created`/`run` see Runs |
| PUT | `/api/peq/sets/{name}` | `{"bands"?, "target"?, "run"?}`; without bands, saves the unit's current bands (read from the unit). Name: trimmed, 1–64 chars, no `/`, not `off` or `unit` in any case (reserved by the analysis `?eq=`). A save without `target` (or `run`) drops the set's earlier one (the bands changed); every save stores `created` = now. `run` is a run ID (`<kind>-YYYYMMDD-HHMMSS`, 400 otherwise) |
| DELETE | `/api/peq/sets/{name}` | 404 if there is none; 409 while the comparison in progress plays the set (as a rename: it plays its sets by name) |
| POST | `/api/peq/sets/{name}/rename` | `{"to"}` (set-name rules; 404 without the set, 409 when `to` exists, 409 during a blind test or while the comparison in progress plays the set) → `{"name","bands"}`; its favourite and notes follow |
| POST | `/api/peq/sets/{name}/apply` | writes the set to the active profile's PEQ → `{"bands"}` |
| POST | `/api/peq/off` · `/api/peq/on` | off stashes the bands and clears the EQ (no-op if already off); on restores them, 409 without a stash. The snapshot's `peqOff` mirrors it |
| POST | `/api/undo` | `{}`: puts back the snapshot taken before the last EQ or profile-variant write (see Undo) → snapshot; 409 with nothing to undo or during a blind test, 404 when that profile is gone |
| POST | `/api/undo/drop` | `{}` → `{"dropped": bool}` (whether there was a snapshot): forgets the undo snapshot without restoring it; nothing is sent to the unit. For a page whose Auto or Validate run has finished (see Undo). The write guard of every write applies (JSON, same origin) |
| GET | `/api/restore-point` | the pending restore point (see The restore point) or `null`: `{"id", "at", "reason", "run"?, "profile", "bypassed", "eqOff", "bands", "eqSet" (the saved set those bands equal, else ""), "others"? ([{profile, bypassed, eqOff, bands}]: other variants whose EQ the run changed, as they were), "ran"? (what the run last left), "ranUnknown"?, "disturbed"?, "matches", "live"}`. 409 during a blind test (it names a profile and an EQ) |
| POST | `/api/restore-point` | `{"reason": "auto"\|"validate"\|"speaker", "run"?: run id}` → the point, as GET. The gateway records what the unit has **now**, read from the unit in this request (the active variant; its bands, or the ones kept aside while its EQ is off), on disk before it answers. 409 when a point is pending (the message names it; the same `run` gets its own point back, 200), when the unit is not connected, when its profile or EQ cannot be read (what `peqStale` marks) or the unit holds bands behind an EQ the gateway has as off ("written from elsewhere"), and during a blind test (the usual wording); 400 for another reason or a run id that is not `[a-z0-9-]{1,64}` |
| POST | `/api/restore-point/restore` | `{"id"?, "run"?}` → `{"restored", "pending", "steps": [{"what", "ok", "error"?}], "restorePoint"? (what is left), "disturbed"?}`: the gateway puts the whole point back itself (see The restore point), every step verified, going on past a failed one. All back: the point is cleared and the undo step dropped. Otherwise `restored: false, pending: true`, the point is kept and offered; when the unit is then not on the profile from before, the last step says where it is ("the unit is left on …"). Nothing pending: `restored: false, pending: false`, no write. No write either when the unit already holds it all. With `run` naming the point's own run this is the run's end, which no person asked for: if the unit holds something the run did not leave, nothing is written and the answer is `restored: false, pending: true, disturbed: true` with one failed step ("nothing was put back: someone changed what the unit plays…"). 409 when `id` names another point than the pending one, when another profile operation holds the unit, and during a blind test; 503 with the unit away. The work is not tied to the request: a page sends this as it closes |
| POST | `/api/restore-point/release` | `{"id"?}` → `{"released": bool}`: clears the point without a write (the listener keeps what plays) and drops the undo step. 409 when `id` names another point |
| POST | `/api/restore-point/touch` | `{"id"?}` → `{"id", "live": true}`: the run says it is alive (see the watchdog), and the gateway checks the unit against what the run last left. 409 tells the run to stop: that point is not pending any more (put back or released), so the unit no longer plays what the run set up; or the unit holds something the run did not leave ("someone changed what the unit plays while this measurement run was at work; the run was stopped and nothing was put back…"): the point is then disturbed, for good |

**EQ set targets** (`eqtarget.go`). A set remembers the target curve it was designed to, so Validate
checks it against that curve and not a generic one: `target` is `{id, name?, roomGainDb?, kneeHz?, highHz?,
tiltDbPerOct?}` with `id` a preset of `/api/roomeq/targets` (an alias is stored under today's id, `name` filled in;
room gain, knee and range top only with `default`) or `{id: "custom", name, points}` (a house curve, checked like
`roomeq.ValidateCurve`); 400 otherwise. Tune's target matching (`tuneflow.js`), Tune's result "Keep" and Room EQ's
Save set send it. It is kept in the same file under `targets` (by set name; older files have none), follows a rename,
goes with a delete, and is dropped by a save without one. A set with none has its target read from its name
(`roomeq.InferPreset`: Tune names kept designs "target <preset name> <time>", so "harman" → `harman2013`, "B&K"/"bk1974"
→ `bk1974`, "dolby" → `dolby-music`, "target default…"/"target flat…"), listed with `inferred: true`; a rename keeps an
inferred target the new name would lose.

EQ sets and the off stash live in one JSON file, `--eq-sets` (default `<UserConfigDir>/odx/eq-sets.json`, beside the
measurements directory, never in it). A file that cannot be read is never overwritten: saves fail until it is fixed.
Sets apply to the **active profile's** PEQ: the unit keeps bands per profile. Selecting a profile reloads its stored
bands, and the bypass form seems to have its own (observed 2026-11-09: bypass brought back bands cleared on the normal
form, unbypass came back with none; rule not yet pinned down). So the off stash is kept **per variant** (profile,
bypassed), named by the unit at "off" time ("off" is refused when the unit cannot say which profile is active). A
stash survives switching away and back; "on" restores it only while its own variant is active (otherwise 409 naming
it); any other EQ write (PUT, import, roomeq apply, a set) drops only the stash of the variant it writes, once the
unit has accepted the bands. When the unit cannot name the active variant, the write still happens but every stash is
left alone (with a warning in the log): dropping a guessed variant's stash could destroy its only copy of the bands.
The read-modify-writes (REW import, roomeq apply) merge with the **stashed** bands while off, as "save current" does,
so the EQ comes back on with the merge and the untouched channel keeps its bands. `off` (GET and snapshot) means the
active variant has a stash; the file also keeps the variant the unit last named active (`last`), so a gateway that
starts with the unit offline reports that variant's off state rather than "on" (no `last`: no claim). Stashes follow
the profile list after every profile operation: a rename moves both variants' stashes to the new name, a deleted
profile loses them, and a name that is new (a duplicate, an import, a correction install) starts with none; an import
drops any stash under its name before the profile is created. `GET /api/peq/sets` answers 500 with the reason when
the sets file could not be read.

**The sets file** is written through a synced 0600 temporary file and a rename (`secret.WriteFileAtomic`, as the
comparison store), so a crash or a power cut never leaves it empty or half-written, and every save first keeps the
file it replaces as `<file>.bak` when that file parses (one that does not never replaces a good backup). A file found
empty or corrupt at startup (its bytes were read and are no sets file) is replaced by the backup when the backup reads: the store then holds the sets as they
were one save earlier, the file as found is kept as `<file>.unreadable-<UTC time>` (unless empty), and it is said,
never silently: in the log and as `warning` in `GET /api/peq/sets` for as long as that gateway runs. With no readable
backup the file is reported and never overwritten, as before. A file that is there and could not be read at all
(permission denied, an I/O error, no descriptors left) is not a corrupt file: nothing says its contents are bad, and
they are one save newer than the backup's. The store is then unavailable (the list answers 5xx with the reason), the
backup is not loaded in its place and nothing is saved over the file, at startup or by a later save, which reads the
file it is about to replace and does not go ahead when that fails.

**Undo** (`internal/gateway/undo.go`). Every EQ write from a client (`PUT /api/peq`, a set applied, EQ off and on,
a REW import, room EQ apply) and every profile-variant switch (`POST /api/profile`, `/api/profile/bypass`) first
snapshots the active variant: profile, bypass, the unit's bands and that variant's off stash. The snapshot is kept
only when the write succeeds (a failed write keeps the earlier one); a snapshot that cannot be taken (the unit does not
name its variant) drops the earlier one, since restoring it would undo two writes. One level: `POST /api/undo`
selects the snapshot's variant again if another is active (and waits for the unit to confirm it), then puts its bands
and off state back (an off variant gets its stash back and an empty EQ), and forgets the snapshot; a failed restore
keeps it for a retry. The snapshot's `undo` (`{id, what, at, profile, bypassed, bands, eqOff}`) says what an undo
would restore; it is hidden while a blind test runs, undo is refused then, and creating a comparison drops it (its
switches are not client writes), as does a profile operation that deletes, renames away or imports anew the profile
it names (that is no longer the profile it was taken on). A profile switch holds the PEQ lock from its snapshot to
its record, and an undo holds it from checking that its snapshot is still the last one to the end of the restore,
so an EQ write from another client can neither have its snapshot replaced by an older one nor be overwritten unseen;
a refused clear while restoring an "off" EQ puts the stash back as it was. Not covered: trims, delays, profile rename/duplicate/delete/import (a delete cannot
be undone), correction install. CLI `odx undo`, MCP `odx_undo`. **Dropping it** (`POST /api/undo/drop`): an Auto or
Validate run makes EQ writes of its own (EQ off, each target round, the put-back), so the snapshot the last of them
leaves is a state the run passed through and rejected, and Undo after the run would bring that back; the page that
ran it drops the snapshot when the run finishes (a gateway restore point does it itself, below).

**The restore point** (`internal/gateway/restorepoint.go`). A measurement run changes what the unit plays
and must put it back: Tune's Auto writes trial EQs, a validation that picks another profile selects it (unbypassed)
and turns its EQ off or writes a set to it, Speaker Auto turns the profile's bypass on and the bypass version's room
EQ off. The way back lived in the page: a page that goes away can send **one** request that outlives it, so a
validation that had switched profiles got its bands back but not the profile, Speaker Auto's way back was page memory
only, and a tab that died without `pagehide` left everything until someone opened a page. Now the gateway holds it:
- **One point at a time**, taken before the run's first write (`POST /api/restore-point`): the active profile
  variant (profile, bypassed) and its EQ (`eqOff` and the bands: the unit's, or the ones kept aside while it is off),
  read from the unit in that request, never from a snapshot that may lag. Written to `--restore-point` (default
  `restore-point.json` beside `eq-sets.json`; a synced temporary file and a rename, as the other stores; refused
  inside `--data-dir`) before the answer, so a gateway restart still knows it. An unreadable file is reported and
  never overwritten.
- **The run's own writes** carry its run id in the `X-Odx-Run` header (`TuneRun.api`/`req`). For those, and only
  those: before an EQ write lands on a variant the point does not hold yet (the picked profile of a validation, the
  bypass version of a speaker run), that variant's EQ as it is now is added to the point (`others`) and saved first;
  a write that cannot be recorded (the EQ unreadable, the variant unnamed) is refused. After each of the run's
  writes the gateway takes stock: what the unit holds then, read from the unit (a snapshot may lag a profile
  switch), is **what the run last left** (`ran`: variant, EQ on or off, bands); `ranUnknown` when the unit could not
  be read. Nothing else moves `ran`: not a touch, not anybody else's request. A profile operation that outlives its
  request (504, or the client gone) has its stock taken when it is over. A write without the header is somebody
  else's: its variant is not recorded, and what it leaves on another variant is not undone.
- **Disturbed.** Whenever the run is heard from as itself (each touch; before each of its own writes; its own
  restore at its end) the unit is read and compared with what the run last left (before its first write: with what
  the point says). A unit that holds something else was changed by somebody else, who is using it: the point is
  marked `disturbed`, on disk, for the rest of its life. A disturbed point is never `live` and is never put back by
  the gateway itself, neither by the watchdog nor by the run's own end; it is offered, and a person's restore (the
  banner, the CLI) puts it back. A touch of it answers 409 with "someone changed what the unit plays while this
  measurement run was at work; the run was stopped and nothing was put back": the run stops (the 409 is the same
  "stop" signal as for a point that is gone) and sends no put-back. The run's write that found it still happens:
  it may be the run's clean-up (setup mode off). Nothing is concluded while one of the run's own writes is under
  way, when the unit cannot be read, or while `ranUnknown`. (At first each touch *adopted* what the unit
  held as the run's own: a listener who picked another profile from their phone while a run waited at "move the
  mic" had that choice recorded as the run's at the next 20 s touch, and three minutes after the tab died it was
  overwritten.) Not seen: a change somebody makes and takes back between two checks, which needs no restore.
- **Restore** (`POST /api/restore-point/restore`) is the whole way back in one request, done by the gateway with the
  operations every EQ and profile write uses (`switchVariant`, `writeVariantLocked`, the off stash), under the
  profile lock and the PEQ lock: each variant in `others` first (the one playing before the rest), then the variant
  from before; each is selected if it is not active (profile and
  bypass are one selection on the unit; the unit must confirm it), then given its EQ if it does not have it (the
  bands, or off with the bands kept aside and the unit's EQ emptied; the unit is asked once more which variant plays
  before any band is written), read back and compared. A failed step is reported and the rest still happen, except
  that a variant that could not be selected never has its bands written (they would land on whatever plays). A
  variant that is back leaves the point. All steps ok: the point is cleared, its file removed and the undo step
  dropped. Otherwise the point stays, marked as offered (`live: false`), and the answer lists what failed. The
  restore takes no undo snapshot of its own. It runs to its end whether or not the request is still there. Nothing
  but a profile selection and EQ bands (with their read-backs) is ever sent to the unit: no volume, no trims, no
  outputs.
- **A restore that fails part-way** does not leave the unit on a variant it merely passed through (with two
  variants in `others` the restore visits both; at first a failed last selection left the unit on the
  second, possibly bypassed: a state nobody was listening to). When a step failed and the unit, asked, is not on
  the variant from before: it goes back to the variant that played when the restore began ("profile … again, where
  the restore began"). The bypass is not left on unless the point's own variant is bypassed: where going back
  would mean that (the restore began on a bypass the run had turned on), the variant from before is tried once
  more, then the unbypassed version of the profile that plays. The last step is then "the unit is left on …", in
  the unit's own word, with why; it counts as failed, so every client shows it.
- **Master is not part of a point**, and a restore never writes the volume. Checked live, because a restore
  that put back a profile under a Master somebody had raised would play louder than before: (1) no run's page
  writes the volume (`tuneflow.js`, `validate.js` and `tunerun.js` have no `/api/volume`; `roomeq.js` "Lower
  Master" and the comparison's base volume are not runs). (2) Every run that takes a restore point (`TuneRun.guard`:
  Auto's `everything`, Validate's `switchTo`, Speaker's `uncorrect`) measures through `POST /api/measure/auto`,
  where the gateway's playback session sets Master to the take's level and puts it back itself, down-first,
  detached from the request (`autoMeasure`, `playback.go`: "a client that gives up must not leave the DEQX on the
  streamer at the sweep level"); a tab that dies changes nothing about that. (3) The runs with the DEQX microphone
  (`unitAuto`, Speaker with `setupOn`) do leave Master at the sweep level (`runSweep` sets it, at most
  `max_sweep_db`, and nothing puts it back, whether the run dies or ends well), but they write no EQ and no profile
  and take **no** restore point, so a Master in the point would not reach them.
- **Known limitation: Master after a setup-mode sweep.** The unit drops Master to −98 dB when it enters setup mode
  and does not put it back when it leaves (`docs/API-MAP.md` §3.6). `runSweep` sets Master to the sweep's level (at
  most `--max-sweep`, itself never above `--max-volume`), and neither it nor `POST /api/setup` restores the volume
  from before. So after a measurement with the unit's microphone Master is at the last sweep's level, and with no
  sweep at −98 dB: the listener sets the volume again. What a gateway that stops in the middle of a streamer
  take leaves on the unit is untested.
- **Release** (`POST /api/restore-point/release`) clears the point and the undo step without a write: the run's
  result is kept (Auto's matched EQ), or the listener chose "Keep what plays".
- **The snapshot** carries `restorePoint: {id, reason, run, at, matches, live, disturbed?}`, computed as it is
  served: `matches` when the snapshot's variant and EQ equal the point's and no other variant is still to put back
  (never while `peqStale`); `live` while the run was heard from within half the idle limit (at most 90 s), the
  point is not offered (a restore failed, the watchdog declined, it was found at startup) and not disturbed. It is
  absent during a blind test, which also refuses GET, create and restore (release and touch are harmless and
  allowed).
- **On disk** beside the point: `seen` (when the run was last heard from; written at most every 5 s for its own
  sake) and `offered`; `disturbed` is in the point. **A point found at startup is only ever
  offered**: its run's page is most likely gone, nobody knows for how long the gateway was away, and what happened
  to the unit meanwhile was not seen (at first the clock started anew and a file from days ago was put back
  three minutes after any restart). If its run is heard from after all, it works on and the pages stop offering the
  point while it does, but the watchdog stays out of it.
- **The watchdog** covers a tab that died without a word. It acts behind the listener's back, so its rule is: in
  doubt, put nothing back; offer the point, and the banner asks. "Heard from" is: `POST /api/restore-point/touch`,
  any request carrying the run's id, a sweep, recording or validation measurement request from anyone (`POST
  /api/measure/sweep`, `/recording`, `/auto`, `/api/validate/now`; reading a report is not one), or a sweep or
  test-signal playback found running when a timer fires. Only the run itself (its id, its touch) makes an offered
  point live again, and never a disturbed one; somebody's sweep merely keeps the watchdog waiting. When a pending
  point's run has not been heard from for `Config.RestoreIdle` (`odx serve --restore-idle`, 3 minutes; negative:
  the watchdog never puts anything back, the point is only offered):
  1. Never for a point that is offered already, disturbed, or was found at startup.
  2. Never during a comparison (blind, ABX or open: its switches own the unit), nor while a sweep or a test-signal
     playback runs (that counts as hearing from the run), nor while one of the run's own writes or another profile
     operation is under way, nor while the unit is away or cannot be read: it looks again shortly.
  3. Not when time is in doubt. A point taken more than 30 minutes ago (`DefaultRestoreMaxAge`; the hub's
     `maxAge` overrides it, which is not yet a `gateway.Config` field) is offered. So is
     one whose timer fired more than 30 s later than it was set for: the machine slept, or its clock was set (Go's
     timers do not run while a Mac sleeps, so "three minutes of silence" used to be three *waking* minutes after
     hours of sleep). Times here are wall-clock times.
  4. The unit is read: the variant, and its bands, also when the gateway holds that variant's EQ as off (the bands
     kept aside, the unit's EQ emptied). A unit that has bands all the same was written to from elsewhere (the
     vendor's app); at first the gateway's own note was trusted there and those bands were overwritten.
     If the unit holds **what the run last left** (`ran`; when the run wrote nothing, what the point says), nobody
     else has touched it: the point is put back exactly as the restore endpoint would, and the log says so
     ("restore point: the run went silent, so what the unit had was put back"). A unit that already holds all the
     point says has the point cleared the same way.
  5. Anything else on the unit was put there by somebody else (another page, the remote, the vendor's app; the
     unit is read, so a change behind the gateway's back counts too): the gateway does **not** put the point back.
     The point is marked disturbed and stays offered (`live: false`), the log says why, and the pages' banner asks.
     With `ranUnknown` it is offered too (not disturbed: nothing is known).
  6. One automatic attempt: if it fails, the point stays, offered, and is not tried again until the run is heard
     from or someone asks.
- CLI `odx restore-point [show|restore|release]`.

| Method | Path | Body / result |
|---|---|---|
| GET | `/api/measure` | setup/connection state, the sweep in progress, the stored measurements (no impulse data). A measurement's `channel` is the output 0–5, −1/−2 for the left/right side, or −3 for both speakers together (only a live measurement of music stores it; see "Both speakers together") |
| POST | `/api/measure/sweep` | `{"channel": 0-5 or -1/-2, "levelDb", "name", "filter": ""/"flat"/"profile", "filterChannels", "filterProfile"?, "purpose"?, "tag"?}` → measurement with `gateMs`, `response` (gated 1/48-octave magnitude) and `context` |
| GET | `/api/measurements` | measurements by context and their sessions (see Validation after a fix) |
| GET | `/api/runs` | the runs, newest first (see Runs); `?kind, tag, profile, eqSet, purpose, since, until` (a run is listed when any sweep matches), `scores=0` leaves the scores out |
| GET | `/api/validate` | the validation report (see Validation after a fix) |
| POST | `/api/measure/stop` | stops the running sweep on the unit |
| GET | `/api/measure/{id}?gate=ms` | the measurement with its impulse `h` and the response at that gate |
| GET | `/api/measure/{id}/wav` | the impulse as mono float32 WAV, for REW |
| DELETE | `/api/measure/{id}` | its notes become an orphan (prefs) |
| PATCH | `/api/measure/{id}` | `{"name"?, "archived"?, "context"?: {"subject"}}` → the measurement (no impulse). `context.subject` puts right what it measured (`speaker`, `driver`, `seat` or `""`; 409 for a measurement without a context, 400 for any other context field) and is recorded as set by hand (`context.subjectSet: true`), so it stands against any correction made when reading (a seat loop's take patched to `speaker` stays one). The only fields that change after a measurement is stored: the ID is its identity (groups, notes, comparison seats and contexts refer to it) and never changes, so a rename touches nothing else. Name: trimmed, 1–128 characters, no control characters. `archived` (omitted when false) hides it from the pages' lists and pickers by default; it still works everywhere. The file is rewritten whole (temporary file, rename) |
| GET | `/api/measure/{id}/waterfall` | cumulative spectral decay (`internal/analysis`): `?preset=room` (15–500 Hz, 1/6 oct, slices every 5 ms to 200 ms, windows ending at 300 ms, 10 ms rise; a shorter record or `end` shrinks the step in proportion unless `step` is given) or `speaker` (200 Hz–20 kHz over the measurement's gate), overridable by `lo`, `hi`, `end`, `step`, `rise`, `slices` (≤ 60), `points` (≤ 200), `smooth` → `{freqs, times, db[time][freq], refDb}`, 0 dB = the t0 slice's peak |
| GET | `/api/measure/{id}/spectrogram` | Hann STFT on a log grid: `?preset`, `lo`, `hi`, `window`, `start`, `end` (frame centres, ms), `frames` (≤ 100), `points` → the same grid shape, 0 dB = the grid maximum |
| GET | `/api/measure/{id}/detail` | `?gate` (ms, or `max` for the whole record; default: the analysis gate), `step` (ms after time zero; default 5, or the record if shorter), `lo`, `hi`, `points`, `smooth`, `delay`, `phase`, `polarity`, `profile`, `bypass` → `magDb`, unwrapped `phaseDeg` and `groupDelayMs` with the delay to time zero (`delayMs`, `delayMethod`) removed, `trusted` per point, the `step` response and its minimum-phase ideal `stepMinPhase`, `reflectionMs`, `correction`. See "Phase and step" below |
| GET | `/api/measure/{id}/response` | `?gate`, `lo`, `hi`, `points`, `smooth` (default 1/12) → smoothed magnitude in absolute dB, for overlays |
| GET | `/api/measure/{id}/decay` | `?fraction=1\|3`, `lo`, `hi` (band centres) → `decay`: per band EDT and T20 (Schroeder, noise subtracted, truncated where the decay meets the noise) with reliability flags and a `limitation` text; with `eq`, `after` as well. 400 for a record under 50 ms after time zero |
| GET | `/api/measure/{id}/distortion` | for a microphone recording: the distortion stored when it was analysed (`sweep.Analyse`), in this same shape (`harmonics` windows all equal, `smoothOct` 1/3, noise from the stored impulse's last stretch); options are refused (400), 404 if it has none. For a unit sweep: harmonic distortion from the sweep's raw companion (`<id>.raw`: the mic period and chirp), by `measure.HarmonicDistortion` (`docs/API-MAP.md` §12.4): `?order` (highest harmonic, 2–9, default 5 or the highest the sweep keeps apart if lower; asking for more is a 400 naming that order), `window` (ms cap on every window; default each harmonic's 80 % of the gap to the next lower one, 78 ms for H2 … 25 ms for H5), `smooth` (octaves, default 1/3), `points` (per octave, default 12) → `{id, fs, sweep: {startHz, rateS}, topHz, smoothOct, orders, harmonics: [{order, offsetMs, windowMs, preMs, ir}], points: [{hz, fundDb, h[], noise[], thdPct, thdNoisePct}]}`. `h` and `noise` follow `orders`, in dB re the fundamental, `null` where order·hz > `topHz` (20 kHz); `noise` is the same window over a stretch with no harmonic, and a harmonic within a few dB of it is not resolved. No `eq`. The fundamental's peak is found anywhere in the period, so any latency reads alike. The decoded companion and the order-independent analysis are cached for the 4 most recently used measurements and dropped on delete. 404 with a message for an import or a sweep with no companion (or a measurement deleted meanwhile); 500 when the companion cannot be read; 422 when it cannot carry the analysis (not a raw sweep, a silent mic, mismatched lengths, a chirp that is not a constant-amplitude exponential sweep from the period's first sample); 400 for options out of range |
| POST | `/api/correct/preview` | `{"left": id, "right": id, "params": {gateMs, maxHz, boostDb, cutDb}, "outputs": {left, right}}` → per side: measured, gain and corrected curves (`internal/correct`), nothing sent to the unit |
| POST | `/api/correct/install` | the same plus `"name"`: builds the profile (filters on their outputs, other outputs silent, pass-through bypass) and imports it through the usual checks |
| | | `"engine": "room"`: the in-room correction (`correct.DesignRoom`, "In-room correction" below) from seat sweeps. `params` is refused (400); `"room"` holds its settings, each optional: `lowHz`, `highHz`, `boostDb`, `cutDb`, `window` (`{low, high}` FDW cycles), `target` / `roomGainDb` / `kneeHz` / `tiltDbPerOct` (as room EQ's, checked the same way), `positions: {left: [id…], right: [id…]}` (more seat sweeps per side, averaged with the main one), `centreWeight`, `phase: {on, lowHz, highHz, window, preRing: {guardMs, limitDb}}`, `base` (`""` from the sweeps' context, `"none"` for sweeps of the uncorrected speaker whose context does not say). Refused: a sweep measured with the room EQ on, a chain that is not known (an import without `base: "none"`), `base: "none"` over a sweep taken through a profile, positions taken through different things, L+R measurements. Each side adds `target`, `notes` (what it stacks on) and `room: {base, positions, highHz, extensionHz, notFilled, phase}`; `gain` is what the installed filter changes against the filter the seat was measured through. Install goes the same way as the other engines (`correct.Profile`, `unit.ValidateImport`, `fir.DefaultRules`) |
| GET | `/api/roomeq/targets` | `{"presets": [{"id", "name", "description", "approx", "points"?, "roomGainDb", "kneeHz"?}]}`: `default` (today's parametric target, +4 dB below 60 Hz), `flat` (no room gain), and three published in-room targets built from their authors' stated numbers (`approx: true`: the originals are figures, not data): `harman2013` (Olive, Welti & McMullin 2013, AES 8994: +6.6 dB below 105 Hz, −2.4 dB above 2.5 kHz re 1 kHz, as octave-wide shelves), `bk1974` (B&K application note 17-197: flat to 160 Hz, straight to −6 dB at 20 kHz), `dolby-music` (+1 dB below 160 Hz, flat to 1.6 kHz, −1.5 dB/oct to 10 kHz, −3 dB/oct above). `harman-like`/`bk1974-like` remain aliases. A digitised curve can still be imported as a house-curve file |
| POST | `/api/roomeq/targets/import` | `{"text"}`: a REW house curve (one `freq dB` pair per line, whitespace/comma/semicolon between; `*` `#` `;` lines and lines not starting with a number skipped; further columns ignored; 2–2000 points, ascending, 10 Hz–24 kHz, ±30 dB) → `{"points": [{hz, db}]}`; 400 naming the line (`roomeq.ParseCurve`). The page draws the points and sends them as the target |
| POST | `/api/roomeq/preview` | `{"left": id, "right": id, "target"?, "roomGainDb"?, "kneeHz"?, "tiltDbPerOct"?, "maxBoostDb"?, "highHz"?, "maxBands"?, "maxCutDb"?, "toleranceDb"?, "bands"?}` → per side: proposed bands (`internal/roomeq`), response before/after against the target (each point carries the target used). The target is `roomeq.Target` (one function for the single-sweep and the averaged proposal): without `target` (or `{"id": "default"}`), room gain up to the knee (default 60 Hz), tapering in log frequency to 0 dB at the range top, plus a tilt (±3 dB/octave) about the middle of the 300–600 Hz reference band. `target` is exactly one of `{"id": preset}`, `{"points": [{hz, db}]}` or `{"text": house curve}`; a curve is interpolated linearly in log frequency, held flat past its ends and shifted so its log-frequency mean over 300–600 Hz is 0 dB, plus the tilt; `roomGainDb`/`kneeHz` are refused with a curve or `flat` (400), an unknown id names the presets. `highHz` is the range top (default 300, up to 1000; nothing above it is designed; the curves run to twice it). `maxBoostDb` (0–6, default 0 = cuts only) lets the design fill dips too, only those at least 1/3 octave wide (half-depth width, on the smoothed response), wholly above the bass extension (the lowest frequency within 6 dB under the target, reported as `extensionHz`), and never past `maxBoostDb` per band or summed at any frequency 10 Hz–24 kHz; peaks and dips compete for `maxBands`, the one further from the target first. Each side's `skipped` lists what was left alone with `reason`: `spread` (positions disagree), `narrow`, `rolloff`, `headroom`; `excessDb` is negative for a dip. `bands` is an EQ to fit on top of: that side's and the both-channel bands are applied to the sweep first (`analysis.ApplyEQ`), so the proposal only adds what they leave. Or `{"group": name, "average"?: {"method", "normalize", "refLowHz", "refHighHz", "centreWeight"}, ...}` (not with left/right): each side from its positions' average; the points carry `spreadDb` and the side lists `members` and `skipped` (peaks left alone because the positions disagree). Knee, tilt and `bands` work there too; `bands` go on each position's impulse before it is smoothed and averaged (smoothing does not commute with a narrow band; the same EQ on every position leaves the spread alone) |
| POST | `/api/roomeq/apply` | the same without `bands` (400: apply writes the proposal alone); writes the proposed bands to the PEQ, replacing that side's bands and keeping the rest |
| GET | `/api/measure-groups` | `{"groups": [{"name", "left": [ids], "right": [ids], "at", "missing": [ids since deleted]}]}`; 500 when the groups file could not be read |
| PUT | `/api/measure-groups/{name}` | `{"left": [ids], "right": [ids]}` creates or replaces a group. Every ID must exist (404), once, on its side (L: outputs 0/2/4 and −1; R: 1/3/5 and −2), ≤ 32 per side. First ID = the centre position. Name rules as EQ sets', without the reserved words |
| DELETE | `/api/measure-groups/{name}` | 404 if there is none |
| POST | `/api/measure-groups/{name}/rename` | `{"to"}` (group-name rules) → the group, members and `at` kept; 404 without it, 409 when `to` is another group's |
| GET | `/api/measure-groups/{name}/average` | `?method=power\|db` (default power), `normalize=band\|none` (default band), `refLo`, `refHi` (default 300–600 Hz), `smooth` (octaves, default 1/6), `lo`, `hi` (default 20–20000 Hz), `centreWeight` → per side `members` (`id`, `name`, `offsetDb`) and `hz`, `db`, `min`, `max`, `std` on a 1/48-octave grid. 409 if a member no longer exists |
| POST | `/api/import/fir` | `{"name", "wav": base64, "outputs": {left, right}` or `"channels": {"<file ch>": output}, "tweeterProtectHz"?, "fullRangeOnHighOutputs"?}`: any PCM/float WAV at any rate, converted to 48 kHz, at most 4096 taps (refused with the count), installed as a profile through the usual checks. Any output 0–7; a filter on 6 or 7 must pass the tweeter rule. The bypass keeps a band-limited or tweeter output's filter (see Rules). `allowFullRangeHigh: true` is refused (400) |
| POST | `/api/import/measurement` | `{"name", "wav", "channel": 0–7 or -1/-2, "fileChannel"?}`: stores an impulse response as a measurement (origin "import") |
| GET | `/api/sweep` | `?fs, from, to, seconds, level, fadeIn, fadeOut, silence, tail, marker` (defaults 48000, 20, 20000, 5, −6, 0.05, 0.02, 0.5, 1, false) → `{params, duration, sweepStart, total, rates}` in seconds |
| GET | `/api/sweep.wav` | the same query plus `ch=L\|R\|LR` → the sweep as a 24-bit stereo WAV, on one side or both |
| POST | `/api/measure/recording` | `{"name", "channel", "wav", "fileChannel"?, "sweep": params, "cal"?: id, "irSeconds"?}` → a measurement with origin "recording", method "farina" and `recording` (how it was made); its distortion is read at `/api/measure/{id}/distortion`. 400 for no sweep found, clipping (≥ 0.999 FS), a recording over 60 s; 404 for an unknown calibration |
| GET | `/api/mic/cal` | `{"cals": [{id, name, angle, serial, sensFactorDb, points, lowHz, highHz}]}` |
| POST | `/api/mic/cal` | `{"text", "fileName"?, "name"?, "angle"?: 0\|90}`; ID `<serial>-<angle>` (or the file name's), angle from the file name when not given ("…_90deg.txt"); the same file again replaces it |
| DELETE | `/api/mic/cal/{id}` | |

Every analysis takes `?eq=`: `unit` (the unit's bands now; 503 while offline) or a saved EQ set's name (404 if none).
The measured side's bands (L for even outputs and −1, R for odd outputs and −2) and the bands for both channels are
applied to the impulse as RBJ peaking biquads in the time domain; the reply names them in `eq` (`bands`), and lists
in `eq.skipped` any at or above half the measurement's sample rate, which are left out rather than failing the view. Time zero stays the
unequalised peak and the waterfall and spectrogram are read against the unequalised reference, so a cut shows as a
cut. Nothing here writes to the unit. The page is Library › Measurements (`library.html`).

**Phase and step** (`analysis.Detail`). The impulse is windowed from 0.5 ms before the reference sample (the peak) to
`gate` after it; below `trustedFromHz` = 1/gate the window cannot resolve the response, and those points are still
sent with `trusted` false so a plot can fade them. Then:
- **Polarity** (`polarity=auto`, default): an impulse whose reference sample is negative is flipped first (phase and
  step alike), reported as `polarityFlipped`; `asis` keeps it. Each request decides for its own impulse, so a
  correction that itself inverts the polarity shows as a flip on one side of a before/after pair only.
- **Time zero** (`delay=fit`, default): the delay that best straightens the phase over the fit band `fitBandHz`,
  max(1/gate, 200 Hz) to min(10 kHz, 0.45·fs): the magnitude-weighted least-squares fit of a linear phase, done on the
  unit circle (maximise |Σ X(ω)·e^{jωτ}| over the band: every whole sample at once by an inverse FFT, then
  golden-section between samples), so it needs no unwrapping and a crossover's rotation in one part of the band
  weakens that part instead of dragging the fit. `delay=peak` is the reference sample, as before. `delayMs` is time
  zero's position in the record; phase, group delay and the step's times are relative to it. The unwrapped phase is
  shifted by whole turns so the fit band's low end reads within ±180°.
- **Excess phase** (`phase=excess`): the measured phase less the minimum phase of the windowed magnitude (folded
  cepstrum, `dsp.MinimumPhaseLog`; continuous, never wrapped): what crossovers and delay add beyond a minimum-phase
  filter. With `delay=fit` the delay is fitted to the excess phase, so a minimum-phase speaker reads flat.
- **Step**: the running sum of the (flipped) impulse from 0.5 ms before time zero to `step` ms after it; past
  `reflectionMs` (the measurement's first reflection on the same axis) it includes the room. `stepMinPhase` is the
  step of the minimum-phase system of the same windowed magnitude, starting at the excess-phase delay: the clean rise
  the speaker would have without its crossovers' rotation.
- **With correction** (`profile=NAME`, `bypass=1` for its bypass filter): the impulse (after `eq`, if any) is
  convolved with the profile's filter for the measured output, or, for a whole-side sweep, the one filter the side's
  outputs carry (`sideTaps`, as the validation report reads it; 422 for a multi-way profile whose outputs differ, or a
  profile silent on the measured output). The reference is the corrected impulse's own peak (window and polarity follow where the correction put the energy). A filter is resampled to a
  measurement not at 48 kHz. The filter comes from the profile's export, cached per profile and bypass form like the
  comparisons' and dropped when a profile operation changes that name (misses read one export at a time, and one a profile operation overtook is not kept; a profile replaced from DEQX's own pages is not
  noticed until then). The profile's stored PEQ is not applied: `eq` does that. `correction` names the profile, the
  outputs, the tap count and notes (a tweeter output left out, a resampled filter, a measurement already taken
  through a profile). Before/after is two requests, one without `profile`.

Library › Measurements' "Phase & step" view (and Speaker correction's comparison) draws through `web/static/plots/phasestep.js` (pure: scales, trust, series, drawing,
readouts, the query, the correction picker's order and the "How to read this" text; tested in node by
`web/test/phasestep.test.mjs`), so every page draws it alike. Phase defaults to unwrapped on a 90°/180°
scale through a 0° line, set by the trusted points only, the untrusted band shaded and the trace faded and dashed
there; "Excess phase" refetches with `phase=excess`. "With correction" lists the unit's profiles (the active one, then
the listener's favourites, then the rest, by `format.js` display name); with a profile or an EQ the measurement is drawn thin and the result bold,
in the side's colour (ds.css `--left` amber, `--right` blue), references in `--text-3`, the first reflection in
`--accent`. A refused "after" (a multi-way profile, the unit offline) leaves the measurement drawn and says why.

**EQ designer** (Tune › Room EQ, `roomeq.html`; linked from Listen's Room EQ and Library › Sound & unit): REW's EQ
window for the unit's PEQ. It draws a measurement per side (default the newest seat sweeps; any stored one; window
auto or in ms; 1/3–1/24-octave smoothing, 1/6 for seat sweeps) relative to its 300–600 Hz median, roomeq's target
(a preset or an imported house curve; room gain and corner for the default; tilt; the range top), the EQ and the prediction (measurement + EQ). Bands start from the unit's EQ, a set, an
auto-fit or nothing; each is a numbered handle (drag = Fc/gain, wheel/pinch/`[` `]` = Q, arrow keys) and a table row
(channel, on/off, delete). The EQ and the prediction are computed in the browser by `web/static/eqmath.js` with the
same RBJ biquad as `internal/analysis` and the same target as `roomeq.Target`; `internal/analysis/eqref_test.go`
writes reference values to `web/test/fixtures/eq-reference.json` (`-update-eqref`) and `web/test/eqmath.test.mjs` checks
the JS against them to 1e-9 dB. Like the gateway's simulation, a band at or above half the measurement's rate is left
out of the prediction (and named). It warns when either side's EQ boosts above 0 dB (headroom) and marks bands outside
`/api/peq/limits`, which block saving and sending. Auto-fit calls `/api/roomeq/preview` with the target settings and
either replaces the shown side's own bands (fitting around the both-channel ones) or adds to all of them. Save as set
(`PUT /api/peq/sets/{name}`, asking before it replaces one), Send to unit (`PUT /api/peq`, after an in-page
confirmation naming the profile and the headroom) write the enabled bands only; Export (refused while any band breaks the limits) is Equalizer APO /
AutoEQ text (`Filter N: ON PK Fc … Hz Gain … dB Q …`, OFF for switched-off bands, `Channel:` scoping, `Preamp:` for the
largest boost); `internal/rew` reads it back (fixture `web/test/fixtures/eq-export.*`, checked on both sides).

**Spatial averaging (room EQ from several mic positions, REW/MMM style).** One position sits in whatever local
interference pattern the room puts there; 6–9 positions around the head show what the room does to the seat.
`internal/average` takes each whole-side in-room impulse from 2 ms before its peak to the end of the record
(ungated: the room is what is measured), smooths its power over fractional octaves and reads it on a 1/48-octave
grid. Positions are combined by magnitude only ("vector-free": arrival times differ between positions, and a complex
sum would cancel the treble): a **power** (RMS) average, 10·log10 of the mean energy, so a peak at some positions
counts for more than a dip at others, or a **dB** average. Before that, **band** normalisation shifts each position so its median
level over the reference band (300–600 Hz, roomeq's 0 dB band) equals the weighted mean of all positions' levels,
so mic-distance level differences are not mistaken for room spread. Weights are per position; `centreWeight` weighs
each side's first (centre) position against 1 for the rest. The spread reported per frequency is min, max and the
weighted standard deviation of the normalised positions.

`roomeq.ProposeResponse` designs from a magnitude response. **The rule for an average with a spread:** every excess
over the target is reduced by `SpreadWeight` (default 1) standard deviations of the positions at that frequency
before peaks are found, measured and sized. A room mode shows at every position with a small spread and keeps
nearly all of its cut; a peak at one position only leaves a bump in the average about as large as its spread and is
not cut (cutting it would carve a hole at every other seat position). Such peaks are reported in `skipped`, unless
a proposed band covers them (within its bandwidth): what a cut leaves of its peak is not a peak left alone. Tests:
a +10 dB peak at one of six positions is left alone, the same peak at all six is cut, and without the spread
(control) the bump the single position leaves in the power average would have been cut. `Propose(h)` for one sweep
reads the impulse through the same front end (`average.Spectrum`: from 2 ms before the peak, at most one 65536-point
FFT, on `roomeq.Grid`), so a one-position group proposes exactly what `left` does (tested for equality). That moved
single-sweep proposals slightly from the earlier nearest-bin reading (the development system's seat sweeps: L 38 Hz Q 4.3→3.9, R 89 Hz Q
6.4→5.4; places and depths unchanged).

**Measurement groups** live in their own JSON file, `--groups` (default `<UserConfigDir>/odx/measurement-groups.json`,
beside the measurements directory and the EQ sets; `serve` refuses a path inside `--data-dir`, whose loader takes
every `.json` file for a measurement). Not a field on the measurements: a measurement file holds the impulse and is
written once (later only for a new name or the archived flag); a group is a relation with its own name and lifecycle, edited as a whole, and one sweep may belong to
several groups (a 9-position average and the 5-position one inside it). A file that cannot be read is never
overwritten. A member deleted later is listed in `missing` and the average refuses (409) until the group is
redefined, rather than quietly averaging fewer positions.

The Measure page's seat session (Tune 2 Room, "Your listening seat") guides it: choose the number of positions (3–9), a seat plan
shows where the mic goes (centre; 30 cm left, right, forward, back; 15 cm higher and lower; two 20/20 cm diagonals),
and each position sweeps the left side then the right through `/api/measure/sweep` (setup mode and the sweep level
cap as for any sweep, outputs given as "left,right", names `<group> pos N L/R`). A position can be skipped or redone
(a redo deletes the sweeps it replaces unless a stored group still uses them, and like a sweep needs setup mode and
no sweep running). If the left sweep succeeds and the right fails, the left is kept and the retry sweeps only the
right. When none is left (or on request from two done positions) it builds the
group, shows the average with its min–max band in the scope's Average view, and proposes the room EQ from the group
in the Room EQ panel, whose ±σ band shows how position-dependent each peak is. The Room EQ panel can also pick any
stored group. CLI: `odx measure group [create NAME --left … --right … | show NAME | rm NAME]`, `odx roomeq --group
NAME [--method] [--normalize] [--centre-weight]`.

## Web UI
The UI splits the two jobs: listening every day, tuning now and then. Every capability lives under one of **five
destinations**, built by `web/static/shell.js` on every page (Play is the gateway as a streamer,
`docs/STREAMER.md`):

| Destination | Pages |
|---|---|
| **Listen** | `index.html` (`listen.js`, `listen.css`): volume, input, speaker correction and room EQ, outputs summary · Live response `live.html` |
| **Play** | `play.html` (`play.js`, `play.css`): the gateway as a network player: what plays to it, how to play to it, where it plays, the volume |
| **Compare** | `compare.html` |
| **Tune** (choice) | `measure.html`: Speaker \| Room, no step marked |
| **Tune** 1 Speaker | `measure.html?job=speaker` (the wizard) · `correction.html` |
| **Tune** 2 Room | `measure.html?job=room` (the wizard) · `roomeq.html` |
| **Tune** 3 Validate | `validate.html` |
| **Library** | Runs `runs.html` · Measurements `library.html` · Sound & unit `sound.html` |

**Play** (`play.html`, tests `web/test/play.test.mjs` against the mock's scripted `streamer`). Two columns on a wide
screen, one on a phone. Left: **now playing** (large artwork through `GET /api/streamer/art?v=<per-track key>`, a
placeholder with none or when it fails; title / artist / album; "from Roon / Squeezebox · controlled by Roon",
`format.js` `streamSource`; "44.1 kHz · 16 bit" and "bit-perfect" only when the gateway says so; progress that ticks
on locally between reads and seeks on a click, drag or arrow key when `seek` is offered; transport buttons only for
the session's `controls`, a play/pause the source offers half of disabled with why, and one line when it takes no
commands at all), or **Nothing is playing** with how to play to it; under it **Ways to play**: each front end with a
status dot, the gateway's detail (an error's install hint), how to reach it from its controller by the player's
name, and a switch (`POST /api/streamer/frontend`). Right: **Output to the DEQX** (Wired · Wireless, `POST
/api/streamer/output`; the wired device picker, "No output chosen", the gateway's reason when one is unavailable;
wireless "about 3 s behind"; "The DEQX is on tv: Switch to Streaming" (the inputs by their names) when `deqxInput.matches` is false, which is
Listen's `POST /api/source` and never sent without the tap), **Volume** (the DEQX's level with −/+ through
`volume.js`, the sender Listen uses; "Controller volume: Ignored (recommended) · Follow downward only", `POST
/api/streamer/volume-mode`) and **Measure while this plays** (`live.html?source=streamer`). The page reads `GET
/api/streamer` on load, whenever the snapshot's trimmed `streamer` or the unit's `source` changes, after each write
(whose answer it takes when that is the state) and every 5 s while visible. **Listen's now-playing widget** shows the
hub's session while the snapshot has `streamer` ("title · artist · from <source>", linking to Play; its buttons then
send `POST /api/streamer/control`), and the DEQX's own streamer (Volumio) otherwise.

**Old addresses** (`setup.html`, `record.html`, `eq.html`, `analysis.html`, `verify.html`) are stubs that send the
browser on with the query (and any fragment that is not a step) kept: `web/static/routes.js` (pure, node-tested in
`web/test/routes.test.mjs`, and in a browser in `web/test/redirects.test.mjs`). `setup.html` → `measure.html?method=unit`
(`#correction` → `correction.html`, `#roomeq` → `roomeq.html`), `record.html?tag=…&purpose=validation` →
`measure.html?…&method=mic`, `eq.html?…` → `roomeq.html?…`, `analysis.html?id=…` → `library.html?id=…`,
`verify.html?group=…` → `validate.html?…`, `verify.html?view=sessions…` or `?tag=…` → `runs.html?…`, `sessions.html?…` →
`runs.html?…`.

**The shell** (`shell.js`, `ds.css`) gives every page one sticky header: the brand, the destinations (on a phone,
≤ 40rem, a bottom tab bar with icons), and the **status strip**: input (by its name, `sourceLabels`),
profile, EQ (the saved set the unit's bands match, "Custom, n bands", or Off), volume and connection. While the unit
is in setup mode (`source: setup`) the strip turns red on every page with "Turn off setup mode" (`POST /api/setup
{on:false}`), since setup mode mutes the music. Tune pages carry **tabs** like Library's sections (no numbers, arrows or check circles: each is a page of its own,
not a path; their order, speaker first, then the room it plays into, then a check, is the only hint), each with a
real status after its name and a quiet dot when done (`measlib.stepStatus`): 1 Speaker, the active profile (done when it
is not a factory profile and not bypassed); 2 Room, "2 of 5 positions" while a seat session is in progress (kept as
`{name, total, done}` in `localStorage` under `odx.measure.session`, read again on a `storage` event and when a page
calls `refreshSteps()`), else "9 bands" or "EQ off"; 3 Validate, green only for a current, passing validation: the
newest validation is "out of date" once another profile, bypass or EQ plays (`measlib.playsNow` against its recorded
context: the bands it recorded, `context.bands`, are compared with the unit's by `sameBands` in every case, the set's
name being only a label, so a set edited under its name is out of date and the same bands under another name are
current), "passed 9 Nov, 22:53" (done) or "not yet · 9 Nov, 22:53" by the verdict Validate last read for those
measurements (`localStorage` `odx.validate.verdict`, `storeVerdict`), "last 9 Nov, 22:53" until it has read one, or
"not run". Archived
measurements do not count. The step a page belongs to comes from `shell.placeOf`: `measure.html` by its `?job`
(none on the Speaker | Room choice; the wizard calls `setTuneStep(n)` as the job changes), `correction.html` 1 (2 with `?mode=room`),
`roomeq.html` 2, `validate.html` 3; `measure.html?job=speaker|room` alone opens that job's
Auto | Manual screen. Each Tune page's head carries its **Next** action (`measlib.nextStep`: Speaker → "Next: Room" →
Validate → "Listen: compare before / after"); the choice screen has none, since its two cards are the next step. Library pages carry its sections. The shell
follows `/api/events` itself.

**Undo after a write.** The shell watches the snapshot's `undo` and, when a new snapshot appears after the page has
loaded, shows a toast naming the write ("EQ set "room" applied.") with **Undo** (`POST /api/undo`), then says what it
went back to, or why the gateway refused. It covers every page's EQ and profile writes (Listen, Sound & unit, Room
EQ's Send, Speaker correction's "Install and switch") and writes from other clients too, which on a shared remote is
a feature: the phone sees that the Mac changed the sound and can put it back. **Review before a write**: Listen's set
and profile pickers, Room EQ's "Send to unit…" (the bands that change, are removed or added against the unit's,
`bandDiff`; the profile it goes to; an EQ that is off turned on; headroom) and Speaker correction's "Installing will"
list. **Destructive actions** (delete a profile, set, group, calibration or measurement, clear orphans) ask first in
an in-page dialog (`ds.js` `confirmDialog`) and live in an overflow menu (`overflowMenu`), never beside Export. A
disabled action says why inline with its one-click fix (`setBlocked`: "Needs setup mode · Turn on setup mode",
"Use the microphone", "Open the secure page", "Measure a speaker").

**Write classes** (`web/static/writes.js`; see Write classes above). Every control that would make a write carries
`data-writes="<class> [<class>…]"`, every class it needs: Listen's fader, −/+, mute, inputs, profile and set pickers
and switches, transport; Play's transport, seek, outputs, input switch, volume and controller-volume mode, each front
end's switch; Compare's Start, the contender keys, trims and base volume; Sound & unit's Play and bypass, the
profile menu's Rename, Duplicate and Delete, profile import, EQ power, Review and send, the outputs' unlock (Edit
bands and the REW import's preview write nothing and stay open); Room EQ's Send and "Lower Master"; Speaker correction's review, installs and FIR import; Live's
start (`measure`, plus `stream` for a track and `level` for a volume), stop and EQ switch; Tune's Auto starts (every
class: they sweep through the streamer at a level and try EQs and profiles), the results' buttons, the pending
decision's two (`profile` for a correction, `tone` for a room EQ), the manual take (by method: `measure level` for
the unit's engine, `measure stream level` through the DEQX's streamer whichever mic records, none for a recording
the listener plays); Validate's Measure now (`measure stream level`); the shell's "Turn off setup mode", "Put it
back" (`measure` for the gateway's point, `tone profile` for the page's own record) and the Undo toast's action; `setBlocked`
fixes, overflow items and toast actions take a `writes` option. The shell calls `guardWrites(state)` on every
snapshot: a tagged control of an off class is disabled (`aria-disabled` when it is not a form element) with why in
its title ("Off on this gateway: it makes no tone writes (EQ, …). Start odx serve with --writes tone to allow
them."); a MutationObserver puts it back whenever the page re-enables it or retitles it as it renders, and a
capture-phase listener drops clicks, keys (but Tab), pointers and the wheel on it, so pages need no logic of their
own. Allowed again, a control returns to what the page last wanted: the guard counts its own changes of `disabled` /
`aria-disabled`, and any other change while the class is off is the page's, kept for then. The status strip shows one chip, "Read-only" or "Off:
stream, tone…", with the flag in its title. A gateway from before the classes sends no `writes`: nothing is off.
The mock gateway (`web/test/mockgateway.mjs`) refuses by the same table, and `web/test/writes.test.mjs` checks its
table, the class words and the refusal against the Go source.

**A review says what the write will do when it is confirmed, not when it was opened.** A review can sit
open for hours. Listen's inline panels (`listen.js` `refreshReviews`) and Sound & unit's dialogs (`sound.js` `review`,
which takes a function, not a list) are computed again on every snapshot and every change to the sets: when what
they would do changed, the text is replaced, marked "The unit changed: review again", and the confirming button
waits 0.8 s (a tap under way must not confirm text nobody read); when nothing is left to do (the unit holds it, the
set or profile is gone, a blind test began) they close unconfirmed. "Turn the EQ on?" lists no bands: the snapshot of
an EQ that is off carries neither the bands kept aside nor their number, so the dialog says that plainly instead of
listing the ones the page last saw. "Save the EQ on the unit as…" under an existing set's name asks first, as Room
EQ's save does: the band diff against the unit's bands, and that the set's target and run link are replaced (the
save carries neither). Deleting a set a comparison uses is refused by the gateway (409): its reason is shown and the
row stays.

**Run identity.** Every measurement Tune and Validate make sends `run` (`context.run`, the gateway's contract):
`{id: "<kind>-YYYYMMDD-HHMMSS" (the run's start), kind: auto|validate|speaker|manual, pos (seat position 1..n,
0 for a speaker), take (1..n per position, side and step), step?}`; an Auto run's extra sweeps carry `step` (`level`
probes, `eq-off`, `target-N` rounds), its plain takes none (`tuneflow.js` `TuneRun.begin`/`nextTake`, `runId`). Manual
keeps one run per seat session or visit (`measure.js` `manualRun`); the run's id and its take counters are kept with
the seat session (`odx.measure.session`: `run`, `takes`), and a position half done (left swept, right failed) keeps
the session too, so a reload continues the same run and a retry counts on (an attempt the unit failed is a take).
EQ sets saved by target matching, by the result screen (Play, Keep, Compare: `ResultView` is given the run's id) and
by Room EQ's Save set link their run by id (`PUT /api/peq/sets/{name} {bands, target, run: "<id>"}`; Room EQ's is the
run its shown measurements recorded). A `before <stamp>` set (the EQ that played before a run) is saved with bands
only: no run made it.
**The stamps are the gateway's, not the browser's** (`gwclock.js`): the gateway reads run ids and the stamps in set
and group names back in its own zone (`time.Local`), so `runId` and `stamp` write the gateway's wall time: its zone
from the snapshot's `updatedAt` (RFC 3339 with the gateway's offset; the shell and Measure note it on every
snapshot, `TuneRun.begin` once more), its clock from the `Date` header of its answers (`ds.js` `request`; a
difference under 2 s is the header's resolution, not a skew). Until a snapshot has been seen, the browser's own.

**The way back from a run** (`restore.js`, `tuneflow.js`; the gateway's restore point, see The
restore point). Auto (target matching, the EQ-off pair), Validate's "Pick another", and Speaker Auto and each Manual
speaker take through normal playback (`TuneRun.uncorrect`: the bypass on, then the bypass version's room EQ off)
change what the unit plays and put it back at the end. The gateway holds the way back, not the page:
- **Before the first write** the run asks the gateway for its restore point (`TuneRun.guard` → `takePoint`: `POST
  /api/restore-point {reason, run}`), and from then on sends its requests with its run id (`X-Odx-Run`). A point an
  earlier run left that the unit already matches is released and the run takes its own; one that is not back stops
  the run ("an earlier measurement run was interrupted…": the banner decides first), as does a living run elsewhere.
- **Auto still saves a custom EQ first**: when the bands that play match no saved set they are saved as `before
  <stamp>` (`{bands}` only; a name taken the same minute gets " (2)"), and the run log and the report say so.
- **Alive**: the run touches the point before every sweep and every 20 s while it waits (the mic being moved). A
  touch answered 409 stops the run with the gateway's reason (`pointRefusal`) instead of measuring something else:
  the gateway put the point back meanwhile or it was released; or somebody else changed what the unit plays (the
  point is disturbed). The run then sends no put-back: the point is not its own any more, and a disturbed one stays
  with the gateway for the banner.
- **The end** (success, Stop, failure) is ONE request: `POST /api/restore-point/restore` (`putBackPoint`), sent with
  `keepalive` always and naming the run (`{id, run}`): nobody asked for it by hand, so the gateway declines it when
  somebody else changed the unit meanwhile ("nothing was put back: someone changed what the unit plays…" is then
  the run's `restoreFailed`, and the banner offers the point; the banner's own request names no run). The gateway does every step and the answer's failed steps are the run's
  `report.restoreFailed` / `error.restoreFailed` ("What played before could not all be put back: profile "x": …");
  the gateway then keeps the point and the banner offers it. A result that is kept (Auto's matched EQ) releases
  the point instead (`POST /api/restore-point/release`). Either way the gateway drops the undo step, so the strip's
  Undo never offers a trial EQ.
- **The page going away mid-run** (`pagehide`): the run is stopped and the same one request goes out, once, whichever
  of the two asks first (a take cut off by the unload reaches the run's own put-back before `pagehide`). That is the
  whole way back, a profile switch and a bypass included. A tab that dies without `pagehide` is the gateway's
  watchdog's.
- **The banner** on every Tune and Listen page (`shell.js` `renderRestore`) is drawn from the snapshot alone: a
  `restorePoint` with `matches: false` and `live: false`, that is not the run in this very page, shows "A
  measurement run was interrupted: what the unit played before is not back. [Put it back] [Keep what plays]" with
  what the unit had (`GET /api/restore-point`, once per point) and what plays now. Put it back is the one restore
  request, its failed steps shown in the banner; Keep what plays is the release.
- **A gateway without restore points** (it answers 404 or 405 to `POST /api/restore-point`: Go's mux says 405 when
  only the pages' `GET /` matches; a page served by an older gateway) falls back to what the page did before: a record in `localStorage` (`odx.tune.restore`: `{run, kind,
  at, beat, base: {profile, bypassed, eqOff, bands|null, set}, picked?}`), `restorePlan`/`putBack` against fresh
  reads, the plan's writes sent with keepalive at `pagehide` (the first outlives the page), the banner from the
  record, `POST /api/undo/drop` at the end; Speaker Auto then puts back from page memory. Nothing else uses that
  path.
- A kept result is not an interrupted run: the point is released, and the result screen's own "waiting for a
  decision" (`odx.tune.decision`) takes over.
Auto does not start during a blind comparison (the same reason Validate gives; the gateway would refuse its first EQ
write only after the probes and six sweeps), and during a labelled one it asks first ("A comparison is running:
starting ends it") and ends it (`POST /api/compare/{id}/end`) before the first sweep.

**The microphone, shared** (`micrec.js` `MicPicker`, Measure and Validate): one model of the gateway computer's inputs
and this device's, the pick, and the last pick on either page (`localStorage` `odx.mic`). On load: the last pick while
it is there (this device's only once the browser has allowed it: its inputs have labels then), else the gateway's
measurement mic. A mic on this device chosen that way opens on the click that starts the take, not on load. Why
one shared choice: the gateway's computer may have no measurement microphone at all (its only input a USB audio
device) while the UMIK is on the laptop in hand; with a choice per page and none remembered, Validate would say "No
measurement mic found" right after Measure had recorded with the laptop's UMIK. With none, the line says the last mic
here can be opened again.

**Tune › Measure is a wizard** (`measure.html`, steps 1 and 2 by job, so the shell, the old-address redirects and every
deep link keep their target; `correction.html` and `roomeq.html` stay as the full editors, with their own links). It
opens on one choice, **Speaker | Room**: Speaker corrects the speakers themselves (1 m, the room cut out by a time
gate; installs a correction profile) and is marked "Start here" until a profile of ours plays (not a factory one, not
bypassed: the stepper's step-2 rule), Room corrects the room at the seat (a room EQ set) and is marked "After the
speaker". Then **Auto | Manual** for that job (the last one marked; `localStorage` `odx.tune.mode.<job>`), then one
decision per screen with Back/Next and a step bar whose steps are ways back. **Auto in one click** (so that nothing
has to be answered before something happens): the Auto | Manual screen leads with a quick start for the job: the
microphone (the shared list plus the DEQX's own) and, for the room, the target (the one the playing EQ set was
designed to, else the one used last, `odx.tune.target`, else Harman 2013, with why), each changeable where it is, and
Start, which runs Auto straight away (for the speaker: with the mic at the left speaker, as said there). Auto | Manual
step by step follow under "Or step by step". **Manual does not ask again** what the job answered: for Room the "What
are you measuring?" card says "Your listening seat" with "Measure a speaker instead"; for Speaker it offers a speaker
or one driver, the seat behind "Measure the seat instead".

- **Room, Auto**: Microphone (the DEQX's own in setup mode, or an external one: this device's or the gateway
  computer's, permission handled as before) → Target (the presets of `GET /api/roomeq/targets`, Harman 2013 by default,
  each with its description; takes per speaker and most boost folded away) → Start. With an external mic the run
  always matches the target: level found with short sweeps, L/R × N seat takes with
  retakes of outliers and noisy takes, the EQ-off pair when an EQ plays, target rounds, the kept EQ saved as a set.
  With the DEQX mic: setup mode on, the unit sweeps L/R × N through a flat filter on the form's outputs (2/3; `POST
  /api/measure/sweep`, at −32 dB or the sweep ceiling if lower), the takes are checked and grouped, setup mode goes off
  again and the room EQ is designed from the group. Setup mode cannot measure with the EQ on, so that design is a
  prediction and is **not applied**: the result offers it ("Play the new EQ"). Auto does not start while the room EQ
  is off (its bands are stashed; an EQ write would drop the stash and the way back).
- **Room, Manual**: Microphone → What and how (positions, names, purpose, tag; the target and most boost; the sweep:
  level, outputs and filter for the DEQX mic, or length, Master and playback path for an external one; upload and
  impulse import folded away) → Measure: the take-by-take run as before (positions, Redo, Skip, Average now, Retake,
  the last sweep's plot and the session's takes). A seat session saved for design offers "See the room EQ": `POST
  /api/roomeq/preview` on the group (with the EQ that played at the session's first take taken back out by its model
  when the takes went through normal playback), shown in an editor.
- **Speaker** is measured **uncorrected**. The DEQX's own mic does that by itself (setup mode, `filter: flat` on the
  side's output) and is the default. An external mic hears the normal chain, so it is offered only when the active
  profile has a bypass (`profiles[].hasBypass`, or it is bypassed already; the profiles we install carry a
  pass-through bypass on full-range outputs, while an imported crossover's band-limited outputs keep their filter in
  it, so for those the take is not uncorrected; see Rules): each take then turns the bypass on (`POST /api/profile/bypass`) and the room EQ off (`POST
  /api/peq/off`), sweeps, and puts both back; without a bypass the external mic is disabled with the reason.
  - **Auto**: Microphone → Mic placement (1 m, on the axis between midrange and tweeter, the same height both sides)
    → the left speaker, a stop to move the mic ("The mic is there: continue"), the right speaker (a mostly-noise take
    is taken once more), the correction designed with Speaker correction's defaults (`POST /api/correct/preview`: auto
    gate, 20 kHz, +3/−20 dB, 1/12 octave, phase corrected, outputs 2/3) and installed under a new name (`POST
    /api/correct/install`; the active profile's next version or `speaker_correction_N`, never an existing one). It is
    not switched to.
  - **Manual**: Microphone → What and how (a speaker at 1 m or one driver near-field; the correction's gate,
    smoothing, boost, cut, top, outputs, phase, one design for both sides) → Measure, one speaker at a time (the side
    is switched on the run view). With both sides in (or the left, for one design) "Design the correction" shows it;
    it is installed only by "Install as a new profile".
  - The result (`tunespeaker.js`): each side as measured, corrected and the filter's gain; flatness (RMS about the
    mean, from the gate's limit to the top) before and after; which profile plays; "Compare with your current profile"
    (`POST /api/compare {mode: ab, contenders: [{profile: previous, bypass}, {profile: new}]}`), "Keep: switch to the
    new profile" and "Go back to the profile before" (`POST /api/profile`).
- Deep links (`?method=`, `subject=`, `tag=`, `purpose=`, `retake=`, `channel=`…) land in Manual with the fields
  filled, in Room for the seat and in Speaker for a speaker or a driver (`retake=`, or a seat session in progress,
  straight on the run view).

All share **`tuneflow.js`** (the engine, no DOM: `TuneRun.everything`, `.matchTarget`, `.unitAuto`, `.speaker`; the page passes
how a take is made and receives progress events `{kind: phase | phase-done | phase-fail | sweep | idle | note, side,
text}`), **`tunerun.js`** (the run view: the room from above, the speaker playing lit amber or blue with a pulse and the
other dimmed, the mic positions for a Manual seat session or the mic 1 m in front of the speaker measured, a "now" line and a log: "Finding the level", "Sweep 3 of
6 · right", "Retaking left 2: noise", "Matching the target, round 2") and **`tuneresult.js`** (the result: without EQ,
with the new EQ as measured or predicted, and the target, per side; the RMS distance from the target, 25–500 Hz,
with the previous EQ, without EQ and with the new one; the bands, editable in Manual with the prediction following
every edit; and the decision). **Nothing is kept silently**: the result says which EQ plays; "Compare with your
previous EQ" saves the previous bands as a set when they are none ("before <date>"), starts a level-matched labelled
A/B (`POST /api/compare {mode: ab, contenders: [{profile, eq: previous}, {profile, eq: new}], seat}`) and opens
Compare; "Keep this EQ" leaves (or puts) the new set on; "Go back to my previous EQ" applies the previous set (or
bands). A choice left open (an EQ, or a new profile) is kept in `localStorage` `odx.tune.decision`, and the chooser
asks again.

**Measurements, shared** (`web/static/measlib.js`, pure, `web/test/measlib.test.mjs`): what each measurement measured
(`subjectOf`: the context's `subject` when the Measure page said, else read from the name, the output and the level:
near-field takes run ~20 dB quieter), its side, noisy (`analysis.noiseDb` within 20 dB of the peak: "mostly noise"),
repeat takes numbered ("· take 2", same name, by time), sessions for the Library (runs without a pause over an hour,
imports apart, titled by group, tag or the name's bracket), the pickers' filter (`pick`: subject, side, purpose,
noisy and archived hidden, a kept choice never vanishes), search, the Retake request (`retakeParams`: same output,
filter, name, method; a noisy take +6 dB within the sweep ceiling), and the newest validation and design groups.

**Tune › Measure, Manual** (`measure.js`): first *what* (speaker at 1 m, one driver near-field, the seat; side and output for
the first two, tweeter outputs shown as never swept; for the seat 3–9 positions with the seat plan, skip and redo, left
then right, a failed right retried alone, a redo deleting the replaced sweeps unless a stored group uses them, the
group saved at the end or early, asking before it replaces one), then *how*: the DEQX mic in setup mode (level under
the sweep ceiling, outputs, flat or profile filter) or any mic / UMIK by normal playback (everything the microphone
page had: device with the UMIK preselected and voice processing off, the meter, calibration files (90° picked for
the seat, 0° otherwise, upload), Web Audio with an output choice, the AirPlay / wireless path, "I'll play
the file myself" with the marker file and a countdown, upload of a recording made elsewhere, distortion, the HTTPS link from
`/api/tls` where the page is not a secure context). Purpose is inferred (validation for a tag or `?purpose=validation`,
or for the seat by normal playback while a correction or EQ is active) and overridable; every take sends `subject`,
`purpose` and `tag`. Names are generated ("seat pos 2 L", "speaker left 1 m") and editable. Results: the last take's
response with the previous one faint, the first reflection, a Good take / Mostly noise / Nearly clipped badge, "Open
in Library"; this session's takes with repeats numbered and noisy ones hidden behind a count, each with Retake. The
address prefills it: `?retake=ID&…`, `?method=unit|mic`, `?subject=`, `?tag=X&purpose=validation` (Compare's "Measure
this"). Also the impulse-WAV import. A finished seat group links to Room EQ (design) or Validate (validation).
The third *how*, **Automatic** (`?method=auto`), plays the sweep through the DEQX's streamer while the gateway records
the UMIK on its own computer (`POST /api/measure/auto`; see "The streamer and the gateway's microphone"): no browser
microphone and nothing to time. It shows the microphone the gateway found (`GET /api/capture/devices`, with "Look
again"), the sweep level (under the sweep ceiling), the sweep length and the calibration (the same choice as the mic
panel's); a seat position is both sides in one call, so the unit stays on the streamer between them. It is refused
inline, each with its fix, in setup mode, without the microphone, above the ceiling, while the gateway is busy, and
for a driver (normal playback plays the whole speaker). Stop cancels it (`POST /api/play/stop`).

**Tune 1 Speaker, correction editor** (`correction.js`): Left and Right pickers of 1 m speaker sweeps of the matching side
taken to design from only (purpose design; validation takes and seat-loop runs, tagged `seat-loop-…`, left out and counted
"N others hidden"; "Show all measurements" lists every measurement of the side, a kept choice never vanishing) ("Take a new one" → Measure), or one design for both sides (the same sweep on both outputs); window, boost,
cut, upper limit, smoothing, phase correction, outputs. Preview draws the realised
filter (`/api/correct/preview`). "Compare with" an installed profile adds that profile's corrected response
(`/detail?profile=`; the picker lists the active profile, then the favourites, then the rest:
`phasestep.suggestedProfiles`) and Phase and Step through `plots/phasestep.js`; the new design has no phase/step until it is
installed (it is not on the unit). The review says what installing does (a new profile, N → N+1; which stays
installed for one-tap undo; the room EQ stays with the old profile: the unit keeps EQ per profile and a new profile
starts with none). "Install and switch" = install, then `POST /api/profile`; "Install only". The name is suggested
from the active profile's next version and a clash is refused inline. FIR-from-WAV import is here too. Its first choice,
**The speaker, at 1 m | In the room, at the seat** (`?mode=room`, which `shell.placeOf` puts under Tune step 2 with
Back to Measure's room job and Next to Validate), switches the whole card: in the room the pickers list seat sweeps,
each side takes more positions (a multi-select of its other seat sweeps), and the settings are the band (from, up to),
boost and cut, the target (room EQ's presets) and the excess-phase switch; window, smoothing, upper limit, the speaker
phase switch, one-design-for-both, "Compare with" and the Phase and Step views are the speaker's
and hide. The preview draws the seat, the dotted target and the result relative to the reference band with the band
shaded, says what the design stacks on, and lists positions, extension, the nulls left alone and what the phase
correction did; the review adds "an in-room correction" and the stacking note.

**Tune 2 Room, EQ editor** (`roomeq.js`): measured at a group's
average (±1σ band, peaks left alone) or one seat sweep per side, default the newest design group; the target (Curve: the
presets from `/api/roomeq/targets` or "Import a house curve…", read by `/api/roomeq/targets/import`; room gain and
knee for the default only; tilt); auto-fit bands per side, deepest cut, most boost (0–6 dB, 0 = cuts only) and range
top (300/500/1000 Hz, which also ends the default target's taper; a set opened, or the set the unit plays, brings the
target it was designed to, saved or read from its name: "What “Harman · 11 Nov 18:21” was designed to"), its proposal naming cuts, boosts and the dips left
alone and why, shown as dashed handles to use or discard, replacing or adding
to the shown bands; the full band editor (below); start from the unit, a set, auto-fit or nothing (`?set=`,
`?left=`, `?right=`, `?smooth=`, `?group=`); a boost warning's "Lower Master to −X dB" (the unit's Master less the boost, down to 0.5 dB; `POST /api/volume`,
which only lowers, with a notice to put it back); sets named by what plus when (`format.setLabel`); a bottom bar with
the changes against the start, Save set, Send to
unit… (review, then `PUT /api/peq`; Undo covers it), Export and Next. The page never applies a proposal
directly: it is auto-fit, then Send, through the review; `/api/roomeq/apply` is for the CLI and MCP.

**Tune 3 Validate** (`validate.js`, `validlib.js`). The page answers one question in plain words, lets the listener
pick the profile, the EQ and the target to check, measures by itself, and labels every past run with what played.
Top to bottom:
1. **What you're validating**: what plays now, as chips (profile, and the EQ: the set its bands match, "custom n
   bands" or "EQ off"). "Pick another" chooses a profile and an EQ set (or EQ off); measuring then switches to them
   (`TuneRun.switchTo`: `POST /api/profile` with `bypass: false`, `POST /api/peq/off`, or `POST /api/peq/sets/{name}/apply`,
   each only when it is not what plays) after the gateway recorded what the unit has (its restore point), and puts
   back what played afterwards with one request (`POST /api/restore-point/restore`: the picked profile's own EQ, the
   profile and its bypass, the EQ and its off state), on success, Stop or failure alike; a switch that fails part-way
   puts back what did switch. See "The way back from a run": a closed tab is covered by the same request, a dead one
   by the gateway's watchdog; a step that fails is reported with the gateway's reason ("could not all be put back:
   …") and the point stays for the banner. The gateway drops the undo step (it holds the validated EQ). Nothing touches outputs or trims; the gateway's volume ceiling and sweep cap apply
   to every take.
2. **Target**: the validated set's own target first ("Harman …: what “room” was designed to", or "(from its name)"),
   then every preset; the default is that set's target, else Default room gain, with the reason under it. A target
   picked by hand stays when the EQ choice changes. Tolerance: ±3 dB (default), ±2, ±4 over 25–500 Hz, the older strict
   ranges, or custom; the full range is always shown beside it.
3. **Measure now**: the Tune wizard's microphone list and recorder (`micrec.js`, shared with Measure: the gateway
   computer's mic records by `POST /api/measure/auto`, this device's records while the streamer plays and is analysed by
   `POST /api/measure/recording`), the calibration (the 90° file by default), 1 position or 3 averaged (centre, 30 cm
   left, 30 cm right; the run asks for each move), and the level: the last good one (`localStorage`
   `odx.validate.level`) or found by Auto's short sweeps (`TuneRun.findLevel`). The run is `TuneRun.validation`
   (`tuneflow.js`) in the shared run view (`tunerun.js`, `tunerun.css`): left then right per position, each stored
   with `purpose: validation`, `subject: seat`, `tag` = the run's group name `validate <time>`, `target` and the name
   "Validate · <EQ set | EQ off | custom n bands> · <profile> · L" (" · pos 2" with several), then saved as that group.
   Stop ends the take (`POST /api/play/stop`, or the browser recording) and the put-back runs.
4. **The result**, plain words first, and of what is validated now: without an address the page opens on the newest
   validation of what plays (else the newest, labelled); a result whose recorded profile, bypass or EQ is not what is
   validated, or that was checked against another target than the one chosen, says so first ("Out of date: this
   result is for micstand + mid dip · maple v3, against Default, 11 Nov, 15:33. Another EQ plays now." with Measure
   now), its verdict greyed (`validlib.freshness`); it follows the unit live. When, what played (sets by what plus
   when), the target and tolerance, and where scoring starts when it is the speakers' roll-off; the verdict line; per side a plot
   (1/6-octave measured in the side's colour, the target dotted, the scored range's ±tolerance corridor and the full
   range's faint one, misses marked) with "Left: 93% of third-octave bands 25–500 Hz within ±3 dB (13 of 14); biggest
   miss +4.4 dB at 40 Hz", the full range's line under it, and the bands below the speakers' roll-off apart (shaded
   on the plot, marked in the detail's table). **More detail** (folded): the full report — tiles,
   five overlays, a lamp and table row per third octave over the full range with L − R, decay, step and pre-ringing,
   notes.
5. **Past validations**: one card per run (`validlib.validationRuns`: whole-side validation seat measurements, one run
   per tag and playback context, else per stored group, else per stretch without a 30-minute pause in one context;
   archived ones left out), newest first: when, what played (from each measurement's recorded context), the target it
   recorded ("—" for older runs), positions, and both sides' score (the newest six read after the page is up). A card
   reopens the result with its group or sweeps and its target (`runQuery`: the recorded target by its set while the
   set exists, else the preset; an older run: the target of the EQ set it played).
6. **Use earlier measurements** (folded): a form — a validation group or picked sweeps, the design group,
   the fix, EQ, simulation, the default target's parameters, speakers for pre-ringing. Every `verify.html` query key
   still works, plus `target`, `targetSet` and `fullTol`; the address carries the report's query. Without an address
   the page opens the newest validation against the target it recorded; without any validation it says so.

**Library › Measurements** (`library.js`): the list grouped by run (`GET /api/runs?scores=0`; newest first, each in the
run's order, titled `runLabel` with `runDetails` under it; rows read `measurementLabel` with the stored name leading the
line under it, and so does the head, whose context links "Open its run" → `runs.html?run=`), what no run holds (an
older gateway) by session (`sessionsOf`); search also matches the readable label; filter chips All / Seat /
Speaker 1 m / Near-field, search, "Hide noisy takes (N)" on by default, "Show archived (N)", L/R marks in the side
colours, take numbers, Retake on noisy rows. A measurement's head: Rename in place (`PATCH /api/measure/{id}`; the ID
and the address stay), Export for REW, and "…" with Archive / Restore (Undo toast) and Delete (asks, naming the groups
that use it, that its notes become orphans in Manage, and that Archive is the alternative). Multi-select: one .zip of
WAVs (`zip.js`, a STORE-only writer with CRC-32, node-tested), one download each, Archive or Delete all. Views:
waterfall, spectrogram, overlay, Phase & step (`plots/phasestep.js`), decay per band, distortion; range presets;
preview with an EQ; notes; "Measured in the same context" → Sessions. `?id=&view=&eq=`, `?archived=1`.

**Library › Sessions** is retired for Library › Runs (see Runs): `sessions.html` redirects to `runs.html`; `GET
/api/measurements` and its sessions stay for the CLI and MCP.

**Library › Sound & unit** (`sound.html`, `sound.js`, `sound.css`). One inventory, an index of sections with counts
(a jump list on a phone), so that profiles and EQ are switched in two places only, Listen and here. **No
one-click writes**: every Play, the bypass and the EQ switch open a review in a dialog (what changes, as Listen's
review: the profile it goes to and that it brings its own stored bands, the outputs it drives, a factory profile; for a
set the bands against the unit's by `bandDiff`, an EQ that is off turned on, the profile written to) and write only on
confirm; the shell's Undo toast follows. Sections:
- **Correction profiles**: label, Factory / Ours, Playing (bypassed), its bypass version, notes count, the outputs it
  drives (`GET /api/profile/outputs`, one profile at a time); Play, Bypass… / Correction on… on the one playing,
  Export, and Notes, Rename, Duplicate, Delete… (asks; the active one refused) in "⋯"; favourite ★; import a file;
  the notes panel shows what plays unless a row's Notes picked another. Hidden during a blind test.
- **EQ sets**: by `setLabel` with the stored name (when it differs) and the target's full name on the details line,
  bands, notes; favourites first, then newest; Play (disabled for the set on the unit), Edit in Room EQ, and Notes,
  Rename, Delete… in "⋯"; the EQ's state with "Turn the EQ off… / on…" (reviewed: the bands put aside, or the ones that
  come back when this page saw them); save the unit's EQ as a set; a sets file the gateway cannot read is said there.
- **EQ on the unit**: the playing profile's bands; Edit bands makes a draft (remove, add, read a REW / Equalizer APO
  file by the import's dry run) with "N changes", Review and send… (`PUT /api/peq`) or Discard.
- **Outputs**: trim, mute, polarity, delay and level per output (`meters.js`), locked until "Unlock to edit"; a cleared
  field writes nothing and a refused value goes back.
- Also: input names, measurement groups (members editor), microphone calibrations, favourites and
  notes with orphans, archived measurements, data and gateway. **The unit**: its details (`/api/status`) when opened.

`system.html` and `manage.html` are stubs (`routes.js`): `system.html#outputs-panel` → `sound.html#outputs`, `#eq` →
`#sets`, `#unit-info` → `#unit`; `manage.html`'s fragments are kept as they are. The Library's sections are Runs, Measurements
and Sound & unit (`shell.js`; `sessions.html` counts as Runs).

**Where the old addresses' features live** (for links and bookmarks from earlier versions):

| Was | Now |
|---|---|
| setup.html: setup mode on/off, sweep (output or side, level, filter flat/profile, outputs, name, purpose, tag), stop | Measure (DEQX mic); setup mode also off from the shell's red strip |
| setup.html: frequency response / impulse plot with draggable window | Measure (last take: response and impulse with the window) and Library (overlay, phase & step) |
| setup.html: measurement list with export and delete; impulse WAV import | Library › Measurements (export, archive, delete, bulk); import on Measure |
| setup.html: Average positions (seat plan, skip, redo, group, average view) | Measure (seat, positions); the average and its spread on Room EQ |
| setup.html: Correction (sides, parameters, preview, install); FIR from WAV | Speaker correction |
| setup.html: Room EQ panel (sweeps or group, propose, apply) | Room EQ (auto-fit, then Send to unit) |
| record.html: any microphone (devices, calibration, playback paths, marker, upload, distortion), "Validate current setup" with positions and a group, `?tag=` | Measure (any mic; seat positions with purpose validation; `?tag=&purpose=validation`) |
| eq.html: the EQ designer (bands, handles, target, auto-fit, start from, save, send, export) | Room EQ |
| analysis.html: every analysis view, EQ preview, notes, context, picker | Library › Measurements |
| verify.html: report (inputs, verdict, overlays, bands, L − R, decay, pre-ringing) | Validate (Measure now, the answer per side, More detail, Use earlier measurements) |
| verify.html?view=sessions: sessions | Library › Runs |
| system.html: profiles, EQ sets, bands, outputs, unit | Library › Sound & unit (every write reviewed first) |
| manage.html: profiles, sets, inputs, groups, cals, notes, archived, data | Library › Sound & unit |

Not carried over, on purpose: the setup page's two-measurement overlay lives in the Library's Overlay view; a
finished seat group no longer proposes room EQ on the Measure page (it links to Room EQ, which does).

**Design system** (`ds.css`, `ds.js`, `format.js`). One dark theme: surfaces
#0E1013 → #16191E (cards) → #1D2127 (wells) → #23272E (controls); text #ECEEF1 / #A8AEB8 / #868D98, all AA on cards
and wells; amber #F5A524 the accent and **Left**, blue #6CB4FF **Right**, everywhere (meters, EQ curves, seat
pickers); green #46D39A for done, red #FF7A7A / #3A1E1E for danger and setup mode. Inter (variable, 400–800) for text,
JetBrains Mono for numbers, both under the SIL OFL (`web/static/fonts/*-OFL.txt`). Radii by size of
thing (8 → 16 px, pills 999). Components: cards, wells, buttons (primary, quiet, danger), tiles that show selection
with an amber ring **and** a check icon (never colour alone), real `role=switch` switches, segmented controls,
level bars, review panels, toasts, dialogs, overflow menus, inline reasons, badges, summary tiles. Most pages
load `ds.css` alone; `app.css` is still loaded by Listen and Compare (`ds.css` re-points
its variables at the tokens) and goes once those are redone. `format.js` (pure, tested in node) holds the one
display name per profile (`maple_v3_micstand` → "maple v3 micstand"), en-GB 24-hour dates ("9 Nov, 22:53", the year
only when it is not this one), dB with a real minus sign, the EQ status and the band diff. `meters.js` is the
level-meter stream (visible pages only; stale and frozen frames shown as silence), shared by Listen and Sound & unit.
Every page works at 390 px with no sideways scroll (each page's test checks it).

**Listen** (`index.html`, `listen.js`) has volume (the fader with its taper, keys, wheel-when-focused, the ceiling, L/R input
meters), mute, the streamer's now playing and transport, the input tiles by group (Digital, Analogue, Network) with
"Rename an input" (`prefs.js` `renameSource`; "Use the usual name" clears it), the two sound wells with favourites
first and starred in their pickers and notes on the active profile and set, the EQ curve per side, and the outputs
summary (live levels per pair, what is trimmed, muted, inverted or delayed). Everything else about the sound and the
unit is in **Library › Sound & unit** (above): the profile list with bypass, favourite, export and import, profile
notes, EQ sets with the full band table, band add/remove and REW import, the outputs editor (trims, mutes, polarity,
delays, output meters) and the unit details.

## Measuring with any microphone (no unit involved)
Like REW with a USB microphone: the gateway generates the stimulus, anything plays it, anything records it, and the
recording is analysed into the same measurement store, so correction, room EQ and the Measurements page take it as
they take a unit sweep. Nothing here touches the unit.

- **Sweep** (`internal/sweep`): Novak's synchronised exponential sweep, x(t) = A·sin(2π·f1·L·(e^(t/L) − 1)) with
  f1·L rounded to a whole number, raised-cosine fades, leading silence, a tail, and an optional marker (a 30 ms
  0.5–8 kHz chirp 0.5 s before the sweep). It is defined in continuous time, so a recording at any rate is
  analysed against the same sweep regenerated at that rate (a 48 kHz file recorded at 44.1 kHz works).
- **Deconvolution** (`sweep.Analyse`): the inverse filter is Farina's (the reversed sweep, −6 dB/oct towards the
  low end). Locating: the inverse is a matched filter, so the sweep's arrival is where its output peaks (with a
  marker, within ±20 ms of where the marker says, and the marker is silenced first). The stretch holding the sweep
  and the decay is then deconvolved **linearly** (FFT longer than recording + sweep, so nothing wraps) and divided
  by the sweep's own response through the inverse, regularised at −60 dB, which removes the inverse's band-edge
  error and its delay. Harmonic n's impulse lands exactly L·ln(n) before the linear one. A matched-filter peak
  under 25 dB above its RMS is "no sweep". The impulse (1 s by default) is cut 3 ms before its peak, resampled to
  48 kHz (`internal/resample`), mic-corrected, and re-aligned so the peak is exactly 3 ms in, the unit's convention.
- **Distortion** (stored on the measurement, served only by `GET /api/measure/{id}/distortion`, in the unit-sweep
  analysis' shape `measure.Distortion`): orders 1–5 are read through the same window (0.9·L·ln(5/4), at most 100 ms, a pre-roll of
  ≤ 3 ms, half-Hann fades), 1/3-octave smoothed (as the unit-sweep analysis); Hn at excitation f is |Hn(n·f)| / |H1(f)| (both mic-corrected);
  THD is their power sum; the noise floor per order is the same window over the stored impulse's last stretch. Points every 1/12 octave from max(f1, 2/window) up to f2/2; an order is left out where
  n·f is above the sweep or 0.45·fs. A reflection inside the window affects f and n·f differently, so in a room the
  ratios include the room, as REW's do.
- **Calibration** (`internal/miccal`): "freq dB [phase]" lines (spaces, tabs, commas), comments before the data,
  miniDSP's `"Sens Factor =…dB, [AGain =…dB,] SERNO: …"` header. The correction is the **minimum-phase** inverse of
  the magnitude (folded cepstrum; phase columns ignored): a capsule's deviation is close to minimum phase, so this
  removes its phase error too, stays causal and leaves the peak in place. Files live in `--mic-cal` (default
  `mic-cal` beside `--data-dir`, never in it). The 0° file is for a mic aimed
  at the speaker, the 90° file for one aimed at the ceiling (the seat); the page defaults to 0°.
- **SPL**: with a Sens Factor, 0 dBFS is taken as 94 − (−18 + Sens Factor) dB SPL: the UMIK-1's nominal −18 dBFS
  at 94 dB SPL, moved by the factor, with the Mac's input volume at maximum. `recording.splOffsetDb` = that + the
  sweep's level, so response dB + offset is the SPL the sweep produced. **Not checked against a sound level meter:
  the nominal figure and the sign of the factor are assumptions**; the UI says "approximate".
- **Page** (Measure, `measure.html`, "any mic"): getUserMedia with echo cancellation, noise suppression and AGC off, an AudioContext at
  the device's own rate, an AudioWorklet (`record-worklet.js`) for the meter and the capture. The UMIK-1 is found by
  its label and preselected; its fixed gain means the level is set by playback volume. Playback is either Web Audio
  (optionally `setSinkId` to choose the output; recording runs for the file plus 1.3 s) or "I'll play it myself"
  (the file with a marker, a 3 s countdown, the file plus 8 s recorded). Upload is mono float WAV. Browsers allow
  the microphone only in a secure context: it works at http://localhost:7341 on the Mac, not from a phone over plain
  http, where the page says so and offers only the file upload. CLI: `odx sweep`, `odx measure recording`,
  `odx mic cal`.

## The streamer and the gateway's microphone (closed loop)
Measuring without a browser or button presses, and measuring while music plays. The DEQX's built-in streamer is
Volumio 3.912 (`--streamer`, the input "streaming", Control 0); `POST /api/v1/replaceAndPlay` with a `webradio` item
plays any URL it can fetch, replacing whatever played (AirPlay included; verified 2026-11-10). The measurement microphone (a UMIK-1,
say) is plugged into the gateway's computer.

**Playback** (`playback.go`). One session at a time, owned by a playback (`POST /api/play`), an automatic measurement
or a live measurement. It stops the streamer, then puts the DEQX on the streaming input at the session's Master:
turned down before the switch, raised only after our stream plays (the old input must never come back loud), through
the volume coalescer and `unit.SetSource` (Control 0–8 only). The file is served at an unguessable URL,
`/api/play/stream/<token>.wav`, generated on demand from the decoded samples (a 24-bit WAV with exact sizes, range
requests answered), so nothing else in the music folder is reachable this way. The URL names our address on the
streamer's network (`netx.LocalAddrFor`: the interface whose subnet holds the streamer, else the routing table's
choice) at `--listen`'s port, or `--playback-url`. The session waits until Volumio reports `play` with our URI (≤ 15
s, else 503 "can it reach …") and ends when Volumio stops playing it (two polls), the file's length passes, someone
else's stream replaces it, or `POST /api/play/stop`. **Afterwards** it stops our stream and puts back the volume and
the input it found, down-first again, unless someone changed them meanwhile: Master no longer within 0.3 dB of what we
set means the listener took over, and a source write after ours or a third input means the same. The switch back is
followed by a full mixer re-read: the unit's pushes for the first switch may still be on their way, and Mode and
Digital Input decide the source as much as Control. The same on any failure. Levels: a sweep at most `--max-sweep`
(−20 dB), pink noise and tones at most `--max-noise` (default **−25 dB**, never above the ceiling), music at most the
ceiling (or left as it is). Refused in setup mode (it mutes every input) and during a blind comparison unless the
request names it (`compare`); then music never sets the volume (the comparison owns Master), and a test signal's or
an automatic sweep's level is the listener's **base** volume: Master is that level plus the offset of the option
playing (so measuring each option keeps the level match), the cap is checked on that Master (422 naming it), the
context records the real Master, and afterwards Master goes back to what the comparison had (unless it moved, e.g. a
switch to another option, which then owns it). A request claims the streamer before it decodes or generates anything
(`claimPlayback`, then `preparePlayback`), so a refused one runs no ffmpeg. The decoded track belongs to the session
that decoded (or reused) it and is dropped when that session ends, failed starts included, never a newer session's;
`GET /api/play` names it (`cachedTrack`). The snapshot's `activity` (`{kind: play|auto|live,
id, stage, title, side}`) shows what runs, on every page.

**Gateway-side capture** (`internal/capture`). `ffmpeg -f avfoundation -list_devices true -i ""` lists the inputs
(format checked against ffmpeg 9.0.1 on the Mac); the device is the one whose name contains `--capture-device`
(default `umik`, any case; none or two is an error naming the inputs). Recording runs `ffmpeg -f avfoundation -i
:<index> [-af pan=mono|c0=c<N>] -ac 1 -ar 48000 -f s24le pipe:1` (24-bit; `bits: 32` reads float). ffmpeg is found
by `--ffmpeg`, `PATH`, then `/opt/homebrew/bin` and `/usr/local/bin` (a launchd agent's `PATH` has neither). Without
it the gateway still runs: capture and non-WAV music are unavailable (503 with the reason).

**On Linux** (`capture/alsa.go`, `internal/alsa`) the inputs are the devices `/proc/asound/pcm` lists as capturing,
named by their card (`/proc/asound/cards`; "card: device" where a card has several): the kernel's own files, in one
format whatever the system's language, with nothing to install or run. Recording runs `ffmpeg -f alsa -c:a pcm_s32le
-ar <rate> -ac <channels> -i plughw:CARD=<id>,DEV=<n> [-af pan=…] -ac 1 -ar <rate> -f s24le pipe:1`: the device
itself through ALSA's plug layer, asked for 32-bit samples (ffmpeg's ALSA input asks for 16 unless told, which would
cost the UMIK-1 a third of its bits), two channels or as many as the channel kept needs, and a rate of the device's
own: the first `-ar` is `alsa.NativeRate` (the recording's rate when the device has it, else the nearest above),
read from the `Rates:` the kernel lists in `/proc/asound/card<N>/stream<D>`, so that the plug layer, which would
resample with whatever converter the system has (a linear one without ALSA's plugins), converts no rate, and ffmpeg
resamples to the second `-ar` as on macOS. The plug layer's other conversions (24 bits into 32, mono onto two
channels) lose nothing. The limit: only USB audio cards have that file. For any other card the device is asked
for the recording's rate, and if it lacks it ALSA resamples unseen. The UMIK-1 runs at the 48 kHz the gateway
records at. The device is opened directly, so while another program records from it
(or a sound server does on its behalf) ALSA answers "busy": that and "permission denied" are `ErrPermission` with
Linux's own advice (the `audio` group, and that a service takes it up only when the user's service manager
restarts; the other program), and exact zeros are `ErrSilent` with the capture switch
and level as the first suspects. Any other system gets `ErrUnsupported` (503) instead of an ffmpeg error. **None of
this has recorded from a real microphone on Linux**: it is tested against a stand-in ffmpeg and hand-written
`/proc/asound` files, and real ffmpeg 5.1 was only checked to take the arguments (on ALSA's `null` device).

**Microphone permission.** macOS grants the microphone per *responsible* process: ffmpeg is the gateway's child, so
what counts is the gateway's permission (run by hand, the terminal app's; as the launchd agent, the `odx` binary's).
A process without it gets digital silence (or avfoundation refuses the device): a recording of exact zeros is
`ErrSilent`, avfoundation's "Failed to create AV capture input device …" is `ErrPermission`, both 503 with what to do.
Granting it to the launchd agent: an unbundled binary may never be shown a prompt, so (1) run `odx capture test`
against the installed gateway (`POST /api/capture/test`): if macOS prompts, allow it; (2) otherwise add `odx` in
System Settings › Privacy & Security › Microphone (the + button, `~/.local/bin/odx`), or (3) run the gateway once from
Terminal and grant Terminal. Which of these a given macOS version needs for a launchd agent is **not yet verified
live**; like Local Network access, it may need granting again after `make install` builds a new binary. `GET
/api/capture/devices` and `POST /api/capture/test {seconds?, device?}` (peak and RMS dBFS) are the check; an opt-in
test records from the real microphone: `ODX_CAPTURE_TEST=1 go test ./internal/capture -run Real -v`.

**Automatic measurement** (`automeasure.go`, `POST /api/measure/auto {side: L|R|both, levelDb?, name?, cal?, device?,
sweep?, purpose?, tag?, subject?, compare?}`). Checks everything first (side; level under the sweep cap, default the
cap less 10 dB; the sweep; the calibration; the microphone present), then per side: open the capture and wait for its
first samples, have the streamer play the sweep on that side only (`sweep.Params.Stereo`), read the context while it
plays (input streaming, Master at the sweep level, profile, EQ), wait for the stream to end plus 1.5 s, and analyse
with `sweep.Analyse` (the sweep is found anywhere in the recording, so the streamer's latency does not matter;
calibration applied). Stored exactly as a browser recording (origin `recording`, method `farina`, distortion), with
`recording.via: "streamer"` and the device. Both sides run in one session (the DEQX stays on the streamer between
them); a failure on the right keeps the left (named in the error). The session ends and restores before the answer;
the work is detached from the request, so a client that gives up does not leave the unit at the sweep level. A name
given for one side is the measurement's; with both sides " L"/" R" is appended. 422 for no sweep found or clipping,
503 for no streamer, no microphone or no permission, 409 when the streamer is busy. CLI `odx measure auto L|R|both
[--level] [--cal] …`, MCP `odx_measure_auto`.

**Validate now** (`POST /api/validate/now {levelDb?, cal?, tag?, name?, device?}`): the same for both sides with
purpose validation and subject seat, tagged `validate-YYYYMMDD-HHMM` unless given, the only 90° calibration when none
is named, and the report's query and page (`/validate.html?left=…&right=…`). CLI `odx validate now`, MCP
`odx_validate_now`.

**Live transfer function with music** (`internal/live`, `livehub.go`, `live.html`). `POST /api/live {path, side:
L|R|both, volumeDb?, cal?, mic?, device?, compare?, name?}` decodes the track (`internal/media`; ffmpeg for anything but a
48 kHz WAV; at most 15 minutes, held in memory as float32), opens the capture, starts the streamer, and feeds every
captured block to the engine:
- *Side L or R*: that speaker plays the track's mono mix and the other is silent; one input (the mix). *Both*: stereo
  as recorded; two inputs.
- *Alignment*: the latest 2.7 s of recording is matched against the track ±15 s around it by GCC-PHAT (100 Hz–10 kHz,
  so room modes and a bass-heavy mix do not blur the peak; a match stands ≥ 25 dB above the correlation's RMS, noise
  ~15 dB). Then every second the latest 0.68 s is checked within ±200 samples of the prediction, iterating the
  sub-sample lag (a parabola through a PHAT peak is biased by tenths of a sample; re-correlating against the shifted
  prediction measures a residual near zero), quality ≥ 18 dB. Four bad checks in a row while the track is not quiet
  (a skip, a stall, a seek) drop the lock and the wide search runs again, as do 30 checks in a row that find the
  track quiet or not playing (a long pause: the streamer may have moved on). Blocks wait for analysis at most 10 s
  of recording (a quiet passage gives the alignment nothing to check); older ones are given up, so the held recording
  stays bounded.
- *Clock drift*: each check is a point (recording sample → track position); a least-squares line through the last
  120 s is the mapping and its slope the drift (`driftPpm`: how much faster the microphone's clock runs; ±500 ppm at
  most), fitted once points span 3 s. The coarse first point is dropped once fine ones exist.
- *Spectra*: 16384-point Hann blocks (2.9 Hz), 50 % overlap; the track is read at the mapped fractional positions
  through a 32-tap Blackman-windowed sinc (2048 phases), so a block lines up to a fraction of a sample even at
  50 ppm. A block is analysed only once an alignment point lies past its end (interpolated, never extrapolated), so
  the live view runs about 2 s behind. Blocks where the track is below −60 dBFS RMS are skipped. With one input:
  Sxx, Syy, Sxy; H = Sxy/Sxx, γ² = |Sxy|²/(Sxx·Syy). With two: the per-bin two-input least-squares solution of
  [S11 S12; S21 S22]·[HL HR]ᵀ = [S1y S2y]ᵀ, the multiple coherence, and a per-side trust = multiple coherence ×
  (1 − γ²₁₂), so where left and right carry the same signal (mono bass, centred vocals) a side is faint; "sum" is
  L+R as one input and always readable.
- *Averages*: the live view is exponential (time constant 4 s) and restarts with each state; every **state** keeps a
  cumulative average of all its blocks. A state is what the DEQX plays through: profile, bypass and EQ (the saved set
  matching the bands, or a hash of custom bands), or during a comparison the option playing (`compare:<id>:<label>`,
  never its identity). Blocks within 1.5 s after a change are left out (the switch and the room's decay of what played
  before). The gateway follows its own snapshot to mark changes, and volume moves of ≥ 0.5 dB as events (not during a
  blind test, where Master carries the offset).
- *Curves*: 20 Hz–20 kHz, 24 points per octave, 1/12-octave bands; magnitude is the power average of |H| weighted by
  the input's power and trust, phase the complex average, trust power-weighted.
- *Stored at the end* (track ended, `POST /api/live/stop`, `POST /api/play/stop`, or a failure): every state with at
  least 10 s of music (`LiveMinStoreSeconds`), per side, as a measurement: origin `live`, method `transfer-function`,
  channel −1/−2, purpose validation, subject seat, tag `live:<id>`, the context read when the state began (so a
  comparison's `compare` and `compareLabel`), and `live` (session, track, state, seconds, drift, inputs, device,
  calibration). The impulse is the inverse FFT of the per-bin H with unexcited bins (and, with two inputs,
  inseparable ones) set to zero, turned so its peak is 3 ms in, mic calibration removed: Library, analysis and
  validation take it like any sweep (16384 samples, 341 ms).
  With both speakers playing (two inputs), each state also stores **both together**: the "sum" curve's impulse
  (`live.SideSum`, L+R as one input, bins with trust under 0.2 left out as for a side), channel −3, ID `…-chLR`, named
  "<name> <state> Both" (see "Both speakers together" under Validation): the headline result, since a side's bass
  does not read with mono music. Each stored measurement records `live.usableFromHz`–`usableToHz`, where its own curve
  read (below), the sum's included; Validate notes a live measurement whose usable range starts above the scored
  range.
- *Blind masking*: during a blind comparison a state's label is "Contender A" and its context is hidden (`hide`), as
  every measurement context is; after the reveal the same session shows what played. The verdict follows the hidden
  context: default target, no prediction, and its sentences never name a profile, set or EQ.

**Live verdict** (`internal/gateway/liveverdict.go`; each state's `verdict`, the session's `lock` and `effects`; the
panel under the graph on live.html). Three questions, recomputed with the view every second:

1. *Measurement quality* (`verdict.quality`). Coherence thresholds: **≥ 0.7 trusted**, **0.5–0.7 indicative**,
   **< 0.5 unusable**. 0.5 is the plot's existing solid/dashed line (plots/live.js `TRUST`), so "usable" in words and
   solid on the plot are the same thing; unusable points are left out of every verdict. The *usable range* per curve
   is the widest run of usable points, holes under ½ octave bridged (holes of ⅙ octave or more named as gaps: a room
   null, or a gap in the music). The summary says where it reads and why it stops ("below 40 Hz the music had too
   little energy against the room's noise", "the music has nothing above …" when there is no signal at all).
   With two inputs a note says when a side reads apart only from well above the sum (≥ 1.5×): its bass is mono in the
   music. *Lock* (`lock`): steady if scatter ≤ 1 sample, ≤ 10 % of the alignment checks refused and the lock never
   lost to failing checks (`live.Status` `checks`, `losses`; a quiet passage dropping it is not a loss); unsteady if
   scatter > 3 samples, > 30 % refused or lost 3 times or more; else fair. *Grade*: wait under `LiveMinStoreSeconds`;
   poor if nothing reads, less than 3 octaves read or the lock is unsteady; good if the main curve (sum, else the one
   side) reads from ≤ 63 Hz to ≥ 5 kHz, ≥ 70 % of it trusted, lock steady; else fair.
2. *Distance from the target* (`verdict.target`, `verdict.checks[curve]`). The target is the state's EQ set's
   (saved with it, or read from its name, as Validate's "target from set"); a state with EQ off or custom bands is read
   against the target of the first named set played in the session, so off and on read against one curve; else the
   default. The rule is Validate's, unchanged: level = the curve's median over the target's reference band
   (300–600 Hz), third-octave means of measured − target over **25–500 Hz at ±3 dB** (`validate.DefaultTolerances`,
   `validate.Compare`, `validate.ScoreLine`), scored from the speakers' roll-off up (the newest 1 m speaker sweeps,
   else the state's own curve with its EQ taken out: Validate's two sources). Only usable points count; a band reads
   when at least half its points do. **Pass** needs ≥ 75 % of the scored bands read (and at least 3) and all of them
   within tolerance; any band read and out of tolerance is a **fail**; otherwise not judged. Worst band, RMS of the
   read bands' deviations. Per side (L/R) the same check, but a side whose bass does not read is "per-side bass needs
   a sweep" (link to Validate). The page draws the target (dashed) and the ±3 dB band over the scored range on the
   main curve only.
3. *What the EQ does* (`effects`). Every pair of states with `LiveMinStoreSeconds` of music, at most 6, on the main
   curve; an EQ-off state is the "from". The level difference where nothing was designed to change (|designed| <
   0.25 dB, 100 Hz–5 kHz, median) is taken out (Master moved). Where only the EQ changed (same profile and bypass,
   both contexts known and not hidden), the designed change is the bands' own response as the unit runs them
   (`analysis.Peaking` at 48 kHz; for the sum the mean of the two sides), and each band centre (near ones within ⅙
   octave as one; designed change ≥ 1 dB) is judged on the grid point nearest it: within max(1.5 dB, ¼ of the design)
   **did it**, within max(3 dB, ½) **partly**, else **did not**; unread where the coherence fails there. The 1/12-octave
   smoothing reads a narrow band (Q ≥ 5) a few tenths short. Where the profile changed too, only the measured change
   is given (largest third-octave change); Validate predicts a profile. The panel's "Switch the EQ off/back on" is the
   unit's own EQ switch (`POST /api/peq/off`/`on`), not offered during a blind test.

API: `GET /api/live` (`{capture, music, streamer, session}`: the running or last session with status, states,
events and the live curves), `GET /api/live/events` (SSE `live` every second while it runs, once more at the end;
the view is built once per second and shared by every client and GET, rebuilt early when a blind comparison starts
or ends; an ended session reads its frozen results, its engine and track released),
`GET /api/live/snapshots` (every state's curves), `POST /api/live/stop`. Tests: `internal/live` on synthetic music
with known filters and ±50 ppm drift (drift read to ±1 ppm, magnitude to ±0.5 dB, coherence ≥ 0.95 to 12 kHz; the
control without drift tracking loses the treble's coherence), two partly correlated inputs separated, identical ones
distrusted, silence never locks; the gateway end to end with a fake Volumio that fetches and plays our files into a
fake room heard by the fake microphone, a blind comparison included. Those fakes play on a test clock
(`musicClock`, gateway tests) that stands still while the live engine is more than 0.5 s behind its microphone: under
a loaded `-race` run the engine falls to a fraction of real time, and against the wall clock the track ended with the
music a test needed still queued (they failed under `make test`, never alone).

*The microphone on the device viewing the page* (`livemic.go`, `capture.Pipe`). With `"mic": "browser"` the gateway's
capture is not used (none need be configured); `device` is the browser input's label, recorded as
`browser: <label>`. The answer (only that one: never `GET /api/live` or the events) carries a one-time `micToken`,
and the session waits, stage "waiting for the browser's microphone", up to 10 s for its first samples. The page
opens `GET /api/live/mic?token=…` as a WebSocket and sends binary messages of little-endian float32 mono samples at
48 kHz (at most 1 s each); its AudioContext runs at 48 kHz, so the browser resamples the device, and a browser that
cannot is refused on the page before anything starts. The origin policy (`internal/origin`) is applied to the
upgrade itself, since a GET passes `sameOriginJSON`: a page on another origin, or a rebinding one, gets 403 whatever
its token; a wrong or spent token 403, a second connection 409. The samples feed a `capture.Pipe` (bounded at 10 s:
an engine that falls that far behind ends the session with `ErrOverrun` rather than dropping samples, which would
shift the recording against the track). The session ending closes the socket normally (1000).

*A microphone that goes away does not end the measurement* (seen live 2026-11-14: moving to another page and
reloading each lost the session). Once the microphone has sent anything, the socket closing (the page left
or reloaded, the phone locked, the connection lost) leaves it *away*: the session runs on and the view says `mic:
"browser"`, `micAway` (when it went) and `micGraceSeconds` (`Config.BrowserMicGrace`, 2 min). Meanwhile a gateway
goroutine pushes exact zeros into the pipe at real time in 100 ms blocks, counted against the clock, so the
recording's sample clock keeps pace with what plays (the reference, file or streamer, moves on; a gap without samples
would shift the recording against it). The zeros make the recording as long as the music since its first sample, not
merely as long as the socket has been gone: a page suspended before its connection closes (a locked phone) stops
sending first, and that stretch is filled too (left out, it would shift the recording by its length). The
silence and the grace are both counted on `Config.MusicClock` (the wall clock; tests pace it to the engine). `POST /api/live/mic/resume` (same-origin JSON, no body needed) answers the
session view with a fresh one-time `micToken` (the old one spent) while the microphone is away; 409 while one is
connected (a second page must not cut off the one measuring), before the first one ever connected, or with no running
browser-mic session. A socket opened with it takes over from the silence at its first samples (the filler catches up
to that moment and stops, so there is neither gap nor overlap) and feeds the same pipe; a resumed socket that closes
before sending leaves the first absence's grace counting. No microphone within the grace and the pipe ends with "the
browser's microphone disconnected … and did not come back": states with enough music are stored, the DEQX is put
back. A socket that closes before the microphone ever sent anything ends the session at once, as before: there is no
recording to keep on time. The engine (`internal/live`) never learns from the zeros: a block holding 10 ms of exact
zeros (a real microphone's noise never does) is not analysed, not matched by the wide search, and an alignment check
on one drops the lock at once. Whatever microphone comes back records at its own latency (a new AudioContext, new
buffers), so the old alignment is worth nothing: the wide search finds the music again once a whole block of real
recording has arrived, and the drift fit starts afresh. The stored measurement's `device` stays the first
microphone's label. Tested: `TestDigitalSilenceInTheRecordingIsNotAnalysed` (10 s of zeros leave the averages
bit-identical, the lock drops, and it relocks at a new 0.2 s offset with the curve within 0.5 dB), and end to end
`TestBrowserMicrophoneResumesTheSameSession` (the recording's length matches the wall time across the absence),
`…DisconnectEndsTheSessionAfterTheGrace`, `…ThatNeverSentEndsAtOnce`.

The page (`live.html`) offers the Microphone list Measure has: this device's inputs (after permission, the UMIK
preferred) and the gateway computer's (`GET /api/capture/devices`), the latter the default when it has a measurement
mic; the browser mic is opened (echo cancellation, noise suppression and gain control off) only while a session runs,
through `record-worklet.js`. While it streams, leaving the page asks first (`beforeunload`). When a running session's
browser mic is away, the status area says "This device's microphone is away: the measurement waits N s for it." (a
countdown from `micAway` + `micGraceSeconds`; "lost its connection to the gateway" when this page saw its own socket
drop; "The microphone is away" on a page of a browser that did not stream it) with **Resume microphone**: it opens
the mic on that click (getUserMedia and the AudioContext want the gesture), the same device as before when this
browser remembers it (`localStorage` `odx.live.mic`: the session and the device id) else the UMIK, then asks for the
token and streams. A running browser-mic session whose mic is connected elsewhere reads "The measurement's
microphone is on another page." (or "… page or device." from another browser), and offers nothing.

**Live response page** (`live.html`, `live.js`, `plots/live.js`; Listen in the navigation, linked from Listen's now
playing, Compare's head and Measure's Automatic panel). The music folder as a browsable list, which speakers play
(both, left only, right only), volume (left as it is by default; off during a comparison), calibration (90° by
default). While it runs: the status ("Locked, 43 s into So What. Clock drift +23.4 ppm."), one large graph (level or
phase; left, right or both with two inputs) with the live curve bold in the side's colour and readings under the
trust threshold (0.5) faint and dashed, a pointer readout, "Line up levels at 300–600 Hz" (overlays compare shape, not
the Master each state had), a timeline strip coloured by state with volume marks, and "What played": each state with
its seconds of music and a swatch that lays its average over the plot (the state just left stays laid over); after the
end its stored measurements, linked into the Library. The rows are updated in place by state, so the pushes every
second keep focus and clicks; during a comparison the volume field is disabled, not cleared, while "for the
comparison" is ticked. The plot is sized to its box, so its labels stay legible on a
phone. `plots/live.js` is pure and node-tested.

| Method | Path | Body / result |
|---|---|---|
| GET | `/api/play` | `{streamer, music, capture, maxSweepDb, maxNoiseDb, maxVolumeDb, active?, last?}` (a session: id, owner, kind, title, side, stage, url, seconds, error, restore) |
| POST | `/api/play` | `{kind: sweep\|noise\|tone\|music, side?, levelDb (signals), volumeDb? (music), sweep?\|noise?\|tone?, path? (music), compare?}` → the session, once the streamer plays it |
| POST | `/api/play/stop` | ends whatever runs (playback, automatic or live) and restores → `{stopped, session?}` |
| GET | `/api/play/stream/{token}.wav` | the session's file, for the streamer |
| GET | `/api/noise.wav`, `/api/tone.wav` | `?seconds, level, from, to` / `?hz, seconds, level`, `fs`, `ch=L\|R\|LR` |
| GET | `/api/music` | `?path=` (a folder, relative) → `{dir, parent, entries: [{name, path, dir?, size?}], ffmpeg}`; 400 for a path outside the folder |
| GET · POST | `/api/capture/devices` · `/api/capture/test` | the inputs and the chosen one (or `problem`) · `{seconds?, device?}` → `{device, rate, peakDbfs, rmsDbfs, clipped}` |
| POST | `/api/measure/auto` · `/api/validate/now` | see above → `{measurements: [views], tag?, cal?, report?, page?}` |
| GET · POST | `/api/live`, `/api/live/events`, `/api/live/snapshots` · `/api/live`, `/api/live/stop` | see above |
| GET (WebSocket) | `/api/live/mic?token=` | the browser's microphone for a `"mic": "browser"` session: binary float32 LE mono, 48 kHz |
| POST | `/api/live/mic/resume` | while the running session's browser microphone is away: the session view with a fresh `micToken`; 409 while one is connected, or with nothing to resume |
| GET | `/api/streamer` | the gateway as a network player (docs/STREAMER.md has the shape): `{name, enabled, frontends, session, output, volume, deqxInput}` |
| POST | `/api/streamer/output` · `/control` · `/volume-mode` · `/frontend` · `/test` | `{output: "wired"\|"wireless"\|"", device?}` · `{action, positionMs?}` (409 when the source cannot) · `{mode: "fixed"\|"down"}` · `{id, on}` · `{signal: "pink"\|"sine", seconds?}` (−30 dBFS, fixed); each answers with the full state |
| GET | `/api/streamer/live.flac`, `/api/streamer/live.wav` · `/api/streamer/art` | the endless stream of what the hub plays (silent when nothing does) · the current track's artwork, proxied; 404 unless it is an image |
| POST | `/api/live` with `{"source": "streamer", cal?, mic?, device?, name?}` | a live measurement of what a network player is playing through the hub: the reference is the hub's ring, nothing is played, switched or set |

CLI: `odx play noise|tone|sweep [L|R|both] --level DB`, `odx play music PATH [--volume DB]`, `odx play stop`,
`odx music [PATH]`, `odx capture [devices|test]`, `odx measure auto`, `odx validate now`, `odx live start PATH
[L|R|both]`, `odx live`, `odx live stop`. MCP: `odx_measure_auto`, `odx_validate_now`, `odx_play*`,
`odx_music_list`, `odx_capture_*`, `odx_live_*`. The streamer: `odx streamer [status]`, `odx streamer output wired
DEVICE | wireless | none`, `odx streamer test [pink|sine] [SECONDS]`, `odx streamer stop`, `odx streamer volume
fixed|down`, `odx streamer frontend ID on|off` (no MCP tools yet). The snapshot carries `streamer` (`{source, state,
title, artist}` while a session plays) and `streamerRev` (counts changes to the output, the volume mode and the front
ends).

## Validation after a fix (`internal/validate`, `/api/validate`, `/api/measurements`, `validate.html`, `sessions.html`)
Checks the room once a correction profile and/or room EQ is installed, with a microphone, and lets measurements be
reviewed later by the playback context they were taken in (e.g. around a blind A/B).

**Measurement context.** Every new unit sweep and recording stores `context` (`gateway.MeasureContext`): `purpose`
(`design`, the default, or `validation`; `validate.Purposes`), `tag` (free text, ≤ `validate.MaxTagLen` = 128
characters, trimmed, no control characters; a compare session's ID fits), the active `profile` and `bypassed`,
`eqSet` (the saved set whose bands equal the unit's, order-insensitive; else `custom`; `off` for no bands), the
unit's `bands` always (a set can be edited later), `volumeDb` (Master; for a unit sweep the sweep level), and how the
sweep reached the speakers: `chain` `profile` (a recording: the normal playback chain, `eq: applied`), `driver`
(setup sweep, measurement filter wiped), `flat` (setup sweep, pass-through filter) or `profile-fir` (setup sweep with
a profile's filter loaded, `filterProfile`, and `filterBypassed` when its bypass form was loaded), with `outputs` the measurement filter went on; setup sweeps carry
`eq: unverified`. With the unit offline: `offline: true` and no profile/EQ/volume. Imports and older measurements
have no context. Listings (`GET /api/measure`, CLI `measure`, Library › Measurements and the pickers)
show it. Sweep and recording requests take `purpose`, `tag` and `subject` (400 before anything reaches the unit). `subject` is what was measured, as the Measure page asks it: `speaker` (about 1 m), `driver` (near-field) or `seat` (`validate.Subjects`); optional, kept in the context when given, and pages infer it for measurements without one (`web/static/measlib.js`). They also take `target` (`{id, name?,
set?}`: a preset's id, its name filled in, or `custom` with a name; the EQ set it was read from), kept as
`context.target`: the curve a validation run is checked against, which Validate's history shows and reopens with.

**Both speakers together (channel −3).** A measurement's `channel` says what played: an output 0–5, the
left (−1) or right (−2) side, or **both speakers together** (−3, `analysis.Both`, ID suffix `-chLR`, side `LR`, shown
"Both" / "L+R"). Only a live measurement of music with both speakers playing stores one (Live transfer function,
below): music's bass is the same in both channels, so per side the two-input estimator cannot tell left from right
there (coherence near zero below ~150 Hz) while the sum, L+R as one input, reads 0.8–1.0. It is the
headline result of such a measurement. Why a channel value and not a flag beside −1/−2: every consumer already reads
`channel` to decide the side; a `sides: "both"` field on a −1 measurement would be read as the left side by
everything that does not know the field, silently. −3 is outside every range a request accepts (sweeps, recordings
and imports take 0–7 and −1/−2, so 400), old files never carry it and load unchanged, and `analysis.Side(−3)` is
`"LR"`, which no `"L"`/`"R"` comparison matches. Each consumer handles it explicitly:
- *Refused, it needs one side* (400, "… measured both speakers together (L+R); … needs one side"): a group's
  positions (`PUT /api/measure-groups`), room EQ's `left`/`right` (`/api/roomeq/preview`, `/apply`), a comparison's
  seat sweeps (the newest whole-side default never picks it), and Validate's `left`, `right`, `group`, `designLeft`,
  `designRight`.
- *Refused when it cannot be done to both* (422): EQ in an analysis view (`?eq=`) unless every band is for both sides
  (`analysis.BothBands`: what a left-only band did to the left speaker cannot be put into, or taken out of, the two
  heard together); a profile's filter (`?profile=` on `detail`), which is per side.
- *Shown as itself*: every analysis view, the WAV export (the only export; named by its name, "… Both"), Library
  (marked `L+R`, playedText "Both speakers together (L+R)", no counterpart side to swap to, no Retake; the overlay
  preset "Left and right" on a live measurement draws its session state's L, R and Both), runs (sweep `side: "LR"`, a
  third column of takes), sessions (`both`, `validationBoth`), CLI (`L+R (both together)`, `odx validate --both`), MCP
  (`odx_validate_report` `both`), and Validate as a part of its own (below). Pickers for one side never offer it
  (`measlib.pick({side})`; `sideOf` is `'LR'`).

**Two validation paths.**
1. **Any mic through the normal chain (primary).** Measure (`measure.html`), the seat by any mic, purpose validation: says what the unit
   plays through now, then for N positions (3–9, default 5, the averaging session's seat plan) plays the left sweep
   then the right through whatever playback the page uses (it must go through the unit), stores each as
   `purpose: validation` with the tag, and saves the positions as a measurement group, linking to
   `validate.html?group=…`. Positions can be skipped; a cancelled side leaves the position to do. `measure.html?tag=ID&purpose=validation`
   prefills the tag and the validation purpose (the A/B page's "measure this contender").
2. **The DEQX mic (setup mode).** A whole-side sweep plays through `fir-measure`, not the active profile. `filter:
   "profile"` (Measure, DEQX mic, "through the active profile's filter", seat positions likewise, CLI
   `measure sweep L --on 2 --profile-filter [--filter-profile P]`) exports the profile (its bypass filter when
   bypassed), takes its filter for `filterChannels` (all must carry the identical filter, non-silent; refused
   otherwise, since `fir-measure` is one filter for every output it goes on), checks it against the upload rules and
   writes it as `hInv`, as the stock setup app does with a speaker's correction filter (a `fir-measure` write, made
   only in setup mode). **Whether the unit applies its parametric EQ to setup-mode sweeps is unverified**; the UI says
   so and the report can apply the EQ to such measurements by simulation (RBJ, `analysis.ApplyEQ`), labelled
   `simulated`.

**The report (`GET /api/validate`).** Query: `group` | `left`,`right` (comma IDs) = validation positions; `both`
(comma IDs, beside either) = positions of both speakers together (channel −3), checked as a part of their own;
`designGroup` | `designLeft`,`designRight` = what the fix was designed from (optional); `profile` (default: the one
the validation measurements played through, by context; else the active one; `none`), `bypassed`; `eq` =
`context` (default: the bands recorded with the validation measurements) | `unit` | `off` | a set; `simulateEq`;
`speakerLeft`/`speakerRight` (pre-ringing); `tol`, the **scored** ranges (band centre in [low, high), the last range
inclusive; ≤ 8 ranges, ±0–20 dB, 10 Hz–20 kHz), default `25-500:3`; `fullTol`, the **full range** shown beside it,
default `20-500:3,500-10000:4,10000-20000:6`; the target: `target` (a preset id, aliases accepted) or `targetSet` (an
EQ set's name: the target it records, else the one its name implies, noted as inferred; a set with neither checks
against the default, noted; 404 for no such set; not both, 400), plus `roomGainDb`, `kneeHz` (the default target only,
400 with a curve or flat), `tiltDbPerOct`; without any, the parametric default; `rollOff` = `auto` (default) | `off` | a frequency (below).
It is `roomeq.Target`, the one
function the designer and Tune's target matching use, so a curve preset (Harman's treble slope, B&K's) is read as
designed. **Alignment**: the measured average is relative to its median over the reference band, 300–600 Hz, and every
target is 0 dB over that band (a curve shifted by its log-frequency mean there), exactly as `/api/roomeq/preview` lines
them up for the design; the level is therefore not fitted per check, and a wrong overall level shows as an offset
across the band. `smooth` (default 1/6 oct); `preRingLimitDb` (default −25), `preRingGuardMs` (0.5). Unknown keys 400.
**Why 25–500 Hz**: room EQ acts up to 300–500 Hz (`TARGET_TOP_HZ`); above it
the seat hears the speakers and the room's reflections (side-wall comb notches). An earlier default that scored
200 Hz–10 kHz to ±2 dB against a flat-topped target left most checks at 50–80 % within tolerance: a Harman-designed
set "failed" its own treble slope and notches EQ cannot touch. The verdict scores what the fix controls; the full range is
reported, labelled "not what the room EQ changes", and never decides `pass`.
**From the speakers' roll-off** (without it the worst misses sit at 25 Hz, below where the speakers play, which
no room EQ should fill): the scored range starts at the speakers' low-frequency roll-off, rounded to the nearest
third-octave band (`validate.NearestBand`); the asked ranges are cut there (`validate.SplitBelow`) and the part under
it is reported per side as `belowBands` (`belowTolerances`), described in the summary ("Left, below the speakers'
range (they roll off at 37 Hz; not scored): 25–31.5 Hz, biggest deviation …") and never scored, nor in `lr`. The
roll-off (`validate.RollOff`) is the −6 dB point against the median over 300–600 Hz of a 1/3-octave-smoothed response
under which the response stays below that line down to the curve's lowest point (20 Hz): the lowest crossing,
interpolated in log frequency. It may ripple on the way down, but a response that comes back over the line further
down was a room dip, however broad, not the roll-off (otherwise a 10 dB half-octave dip at 80 Hz over
a 30 Hz roll-off reads 93 Hz and moves most of the room EQ's range to "below"). No roll-off is believed above 100 Hz
(`validate.RollOffMaxHz`: a dip running into the roll-off, or a speaker so small that most of what a room EQ works
on would go unscored): the side then has none (`aboveMaxHz` says where the crossing was, and a note). Per side it is
read from the newest whole-side 1 m speaker sweep, else from the validation positions themselves with the EQ they
played through taken out by its model (the seat's EQ-off response); the report scores from the higher of the two
sides, so both sides and L − R share one range. **A 1 m speaker sweep** is an uncorrected design sweep of the speaker
as read: purpose `design`, chain `flat` (setup mode through the pass-through measurement filter; the normal chain
and a profile's filter in the measurement filter both correct, and how an import was played is not known), and
subject `speaker` after the reading corrections (or no subject and a `speaker` run); not archived, not mostly noise,
not from a blind comparison in progress. The seat loop's takes, stored as `subject: speaker` but whole sides at the
seat through the profile and its EQ for validation, are not (a report that takes one as its
"speaker" source finds no roll-off in it and scores from 25 Hz). `rollOff` in the report: `{hz, fromHz, source:
speaker|seat|given|off|none, sides: {L|R: {hz, aboveMaxHz?, source, ids}}}`; `source` says where `hz` comes from, and
is `none` whenever no roll-off was found (`hz` null, the ranges scored as asked, a note saying so, `sides` still
saying what was read); `fromHz` is null when nothing was cut (no roll-off, or one at or under the range's start).
Per side:
- **Measured**: the positions' power average (`average`, matched over 300–600 Hz) on a 1/24-octave grid, relative to
  its median over the reference band (`levelDb`), with min/max/std and each position.
- **Predicted**: each design position convolved with the profile's filter for the side (`dsp.Convolve`; the one
  filter the side's outputs carry, from the design measurements' `outputs` or the side's non-silent non-tweeter
  outputs; a multi-way side, or a silent one, leaves the filter out with a note) unless it already played through a
  profile, then the EQ applied after taking out any EQ it was measured with (an RBJ peak with the gain negated is the
  exact inverse). Setup-mode design sweeps are assumed EQ-free (noted). Averaged like the measured.
- **Before**: the design positions as measured. **Bands**: `validate.Compare` per third octave (nominal centres,
  exact base-2 edges): measured, target, deviation, pass, predicted and measured − predicted; `bands`/`pass` over the
  scored ranges, `fullBands`/`fullPass` over the full range.
- **Decay** (`analysis.Decay`, octaves 31.5–8k) of the first design position (before) and the first validation
  position (after).
- **Pre-ringing** (`validate.PreRinging`): of the speaker measurement, convolved with the profile's filter when it
  did not play through it (`source: predicted`), else as measured (its record starts ~3 ms before the peak, noted):
  energy from the record's start to the guard before the main peak, noise subtracted, against the direct sound
  (guard to 5 ms after the peak); plus the largest excursion ahead and the step response. The −25 dB default is a
  judgement (Dirac's −60 dB envelope is for a design; measured data has a −40…−60 dB noise floor).

**Both together** (`both`): a part with `channel: "LR"` after the sides, checked like a side against the target (bands,
full range, below the roll-off, positions, decay after), with no prediction or before (the design measurements are
per side; noted when given), no pre-ringing, and never in `lr`; its EQ, to simulate on unverified measurements, must be
bands for both sides only (else noted, not simulated). The roll-off of a side with no positions of its own is read
from that side's 1 m speaker sweep all the same, else from the both measurements with their EQ taken out (bands for
both sides only; one through one-sided EQ is left out, noted once). The summary names it "Both speakers: …", and
`pass` includes it. `validation.both` lists its IDs. A live measurement (any part) whose `live.usableFromHz` is above
the scored range's start is noted: below it the stored impulse holds little but noise ("Both speakers together …
read lower" on a side of a two-input session).

Both sides: `lr` per band (left − right, absolute, the scored tolerances) and `lrLevelDb`. `target` names what was
checked against (`id`, `name`, `set`, `inferred`, and the parametric fields); `tolerances` and `fullTolerances`.
`summary` (plain sentences, `validate.Summarise`): the verdict first, naming the range and tolerance it scored ("Not
yet: … (scored: third octaves 25–500 Hz within ±3 dB of the target; below)"), per side "Left: 93% of third-octave
bands 25–500 Hz within ±3 dB (13 of 14); biggest miss +4.4 dB at 40 Hz", then each side's full range ("Left, full range
20 Hz–20 kHz (not what the room EQ changes): …"). `pass` (every scored band, L/R and pre-ringing within limits), `notes` (every
assumption: simulated or unverified EQ, flat-filter validation sweeps, missing design, unreadable profile). A
profile named in the query must be readable (else the error); one picked from the context that cannot be read
(deleted, no bypass form, not 8 outputs at 48 kHz) is left out with a note, as is the filter for a measurement not at
48 kHz. The profile's filter needs the unit; offline, the prediction and pre-ringing go without it (noted). Read-only.

**Sessions (`GET /api/measurements`).** `?profile, eqSet, purpose, tag, since, until` (RFC 3339), `gap` (minutes,
default 30, ≤ a week) → `measurements` (newest first, no impulses) and `sessions`: runs in one context (profile,
bypass, EQ set, tag) with no pause over the gap: `id` (`s-` + first ID), `from`, `to`, the context, `purposes`,
`count`, `ids`, `left`, `right`, `both` (channel −3), `validated`, and `validationLeft`/`validationRight`/`validationBoth`
(its whole-side validation measurements: what "Check these" and the CLI hint validate; design and driver sweeps in the session are left out). A filter on any context field skips measurements without one.

**Pages (`validate.html`, `sessions.html`; `verify.html` redirects).** Report: inputs (group or IDs, design group or IDs, profile, EQ, simulate, tolerance,
speakers), the verdict, the screen with the target's tolerance corridor and five overlays (against target,
predicted vs measured, before vs after, left vs right on one scale, positions with their min–max), one lamp per
band (amber within, red outside), the band table with L − R, decay before/after, step response with the pre-ringing
stretch shaded. Sessions: filters and the session list, each linking its measurements into the Measurements page,
"Check these" (opens Validate on a validated session's L/R), and "Measure again with this tag" (`measure.html?tag=`).
The address carries the state: `validate.html?group=G&designGroup=D`, `sessions.html?tag=<compare id>` (the
sessions with that tag: the A/B page's "review measurements"), `sessions.html?profile=X`. Linked from the main
page, the Measurements page (header, and "Measured in the same context" under a measurement) and the Microphone page.
CLI: `odx validate …`, `odx measure ls [--profile] [--eq-set] [--purpose] [--tag] [--since] [--until]
[--sessions] [--gap]`; MCP: `odx_measurements_find`, `odx_validate_report` (read-only; bounds from `validate`,
`roomeq`).

Measurements persist as JSON files in `--data-dir` (default `~/Library/Application Support/odx/measurements` on macOS
and `~/.local/share/odx/measurements` on Linux, or `$ODX_DATA`). `--measure-url` overrides `wss://UNIT:9000`; `--max-sweep` (default −20) must not exceed `--max-volume` (default −30; left
unset, `--max-sweep` follows a lower `--max-volume` down).
Level meters (the unit's `:9002` stream) are served at `GET /api/levels` (HTTP API, above).

## Runs (`/api/runs`, Library › Runs)
Why runs, not sweeps: listed by sweep or by context, one Auto run of 14 sweeps shows as three sessions (its context
changes: the EQ that played, EQ off, the target rounds), and two days of tuning are some 150 sweeps under a handful
of headings. A **run** is one go at something, and is what the
Library browses: the run, its sweeps by position, the set it made, its score.

**Run identity** (`MeasureContext.run`, sent by the client that ran it on `POST /api/measure/sweep`, `/recording`,
`/auto`, `/api/import/measurement`; `/api/validate/now` makes its own): `{id, kind, pos, take, step?}`. `kind` ∈ `auto`
(Tune › Room Auto) | `validate` | `speaker` | `manual` | `loop` (unattended repeats at one position) | `compare`
(measured during a comparison) | `live` | `import`; `id` = `<kind>-YYYYMMDD-HHMMSS`, the run's start in local time
(the prefix must equal `kind`); `pos` the seat position 1…64 (0 for a speaker or none); `take` 1…999 at that position
and side (omitted: 1); `step` optional, lower-case letters, digits and dashes ≤ 32 (`eq-off`, `target-2`, `level`).
Anything else is 400 before the unit is touched. An import that says anything (purpose, tag, subject, target, run)
gets a context with `chain: "import"`, `eq: "unverified"`; one that says nothing still has none.

**Older measurements: inferred, deterministically** (`inferRuns`, `internal/gateway/runs.go`, tested against fixtures
shaped like the real data), marked `inferred: true` with `inferredFrom`; nothing is written back. In order: a stored
run; the auto name stamp (`auto 2026-11-11 18:28 …`: takes, EQ-off pair, target rounds and level probes, whatever
the context did); a `seat-loop-*` tag (one `loop` run per tag), a `validate-…`/`validate …` tag, a `live:` tag;
membership of a measurement group (an `auto <stamp>` group is that auto run; any other spanning ≤ 2 h is a manual or
speaker run, positions by the group's order); a comparison ID as tag (`compare`); imports (≤ 5 min apart); any other
tag (reused after 30 min: a new run); else time: sweeps of one purpose and subject ≤ 5 minutes apart. Inferred
positions: `pos N` in the name, the group's order, 1 for auto/loop/seat, 0 for speakers; takes in time order per
position, side and step; steps from the name (`EQ off`, `target N`, `level`). IDs from the kind and the first sweep's
local time (an inferred run never takes a stored run's ID). On the development system's store: an Auto run of 14
sweeps whose context changed three times is one `auto` run; five Auto runs in one afternoon are five runs;
`seat-loop-1111` (48 takes) is one `loop` run; comparison-tagged bursts are their auto runs; `live:…` singles are
`live` runs.

**Reading right what was stored wrong.** The seat loop sent `subject: speaker` for seat takes: a context whose tag
starts `seat-loop-` reads as `subject: seat` with `subjectFrom: "tag"` everywhere clients see it (listings, views,
runs, filters); the files keep what was sent, and `PATCH /api/measure/{id} {context: {subject}}` puts it right for
good: a subject set that way is stored with `subjectSet: true` and is never corrected when reading, whatever the tag.

**`GET /api/runs`** → `{runs: [{id, kind, label ("Auto run · 11 Nov 18:28", gateway-local), at, end, inferred,
inferredFrom?, count, positions, purpose, subject, tags, groups, profile?, eqSet? (what played at its first sweep),
sweeps: [{id, name, side (L, R, or LR for both together), channel, pos, take, step?, at, purpose, subject,
archived?}] (by position, step, take, L, R then LR), set?: {name, target, created, inferred?}, score?, validates?, archived?, notes}]}`. **The set it made**: the
set storing the run's ID, which always wins, else (auto runs) the set whose `created` was read from its name's stamp
(`createdFrom: "name"`) and falls from the run's start to 10 minutes after its end, marked inferred (e.g. the 18:28
run made "target B&K 1974 2026-11-11 18:35"). No other time links a set: a stored `created` says when a set was
saved, by whatever page, and a set named `before …` is the copy of the EQ a run replaced (after an Auto run that was
not kept, Compare saved the new set and then the previous EQ as `before …`, and the later one took the run). **The score**: validate, loop and manual runs with whole-side validation sweeps (a loop's newest
8 per side) are scored by the validation report (`profile=none`, `eq=off`: the band scores read only the measured
response against the target) against the target they recorded, else the target of the EQ set that played, else the
default: `{pct (every scored part's third octaves within tolerance), pass, left/right/both {pct, within, of} (both:
the run's sweeps of both speakers together, scored as the report's `both`), target {id,
name, set?}, tolerance ("±3 dB, 25–500 Hz"), run (whose sweeps), query (validate.html's)}`. Sweeps with different EQ
are not scored (a note says so). An auto run takes the score of the newest Validate run (else other validation) of
the set it made, which says `validates`. Scores are cached by what they read (sweeps, target), and only while the measurements, the EQ sets and the blind
comparison in progress stand as they were: any measurement stored, changed (archived, renamed, its subject put
right) or deleted and any change to the sets empties the cache, since a score also depends on the 1 m speaker sweeps
its roll-off is read from. A score's `tolerance` names the range it scored (from the roll-off), not the one asked.

**EQ sets: `created` and `run`.** Every save stores `created` (now) and the `run` sent (or none). Older sets read
`created` from the stamp their name ends with (`createdFrom: "name"`, local time); a set with no stamp has only
`createdBefore` = the sets file's time at load (`createdFrom: "file"`), kept apart so no label shows a file time as
when the set was made. `run` is stored, or linked as above (`runInferred: true`). Rename moves both (a time read
from the old name is kept as stored); delete drops them. Stored names are never rewritten.

**Library › Runs** (`runs.html`, `runs.js`, `runs.css`; tests `web/test/runs.test.mjs`): the runs under their day, as
cards: `runLabel` ("Auto run · 11 Nov 18:28") with the score at the right, `runSummary` ("14 sweeps · 1 position ·
made B&K · 11 Nov 18:35 · scored 93%"), and `runDetails` (ID, tags, groups, how it was inferred) in small type. Open,
a row per position or step ("Pos 1", "EQ off", "Target round 2"; "Takes" for a speaker run) with the left takes as
amber pips and the right as blue ones (each a link into Measurements, titled by `measurementLabel`), then the set it
made by `setLabel` with its stored name under it and "Open in Room EQ" (`roomeq.html?set=`), then the score per side,
the target and tolerance, which run scored it and "Open in Validate" (`validate.html?` + `score.query`), notes, and
"Open in Measurements". Chips All / Auto / Validate / Speaker / Loop / Manual with counts (`?kind=`); `?run=ID` opens
one; `?tag, profile, eqSet, purpose, since, until` filter on the gateway with "Show all runs". `sessions.html` (and
`verify.html?view=sessions` / `?tag=`) redirect here with the query kept.

**Readable labels** (`format.js`): `runLabel(run)`, `runSummary(run)`, `runDetails(run)`, `measurementLabel(m, run?)`
("Seat · pos 2 · L · take 1 · 11 Nov 18:29", "Speaker 1 m · L · 11 Nov 15:00", "Seat · pos 1 · R · EQ off · …"; the run's
sweep, else the context's run, places it) and `measurementDetails(m)` (stored name · ID · tag).

## Speaker correction (`internal/correct`, `/api/correct`, `correction.html`)
One FIR per side, designed from a measured impulse response of the speaker (`correct.Design`). odx
designs the filter on the gateway and installs it as an ordinary profile through the unit's profile import
(`docs/API-MAP.md` §4.3). The rules, each with its reason:

- **Window.** The impulse is kept from 3 ms before its peak (fading in over the first 2 ms) to `gateMs` after it
  (fading out over the second half), so the room's first reflection stays out. What the window cannot resolve is
  not corrected: the band starts at 1000/`gateMs` Hz (`Filter.LowHz`; a 3.2 ms gate corrects from 312.5 Hz) and ends
  at `maxHz`. A near-field measurement with a longer gate is what brings the bass into the band.
- **Magnitude.** The windowed response is smoothed (`smoothOctaves`, default 1/12, 1/48 to 1) and inverted towards
  its own level, the mean in dB over 1–10 kHz (`Filter.LevelDB`), within `boostDb` (default 3) and `cutDb` (default
  20). The level comes from the midband because a median over the whole band is pulled about by the low end the
  window barely resolves. Boost is refused above 12 dB (`MaxBoostDB`): the unit's upload rule would refuse the
  filter anyway.
- **Outside the band one gain is held**: the power average of the limited inverse from 20 Hz to `maxHz`. Not 0 dB
  and not the edge's gain: a filter that corrects only part of the range should not change the balance between that
  part and the rest. The gain moves between the hold and the inverse over 1/6 octave above the low edge and 1/12
  octave below `maxHz` (raised cosines in log frequency); a step there rings.
- **Phase.** Over the band the measured phase is undone as well, so the corrected speaker is linear phase there (a
  pure delay); the correction fades in over the octave above the low edge and out above `maxHz`. The phase is
  unwrapped from the first in-band bin, not from DC, so what it does below the band cannot move the band onto
  another 2π branch. `linearPhase: true` corrects the magnitude only.
- **Realisation.** 4096 taps at 48 kHz with the main lobe 240 samples in (5 ms of latency), the shape of the
  profiles the stock app installs. Undoing phase needs the filter to act ahead of its lobe: 200 samples there are
  kept whole and the rest fade in, the phase target limits its slope to what fits, and `Filter.AheadLossDB` reports
  the share of the ideal filter's energy that does not (−42 to −45 dB on the test measurements). The last 1024 taps
  fade out.
- **Into a profile** (`correct.Profile`). Each filter goes on its output (`outputs`, default 2 and 3; never 6 or 7,
  Rules), every other output is silent, and the bypass is a unit impulse on the driven outputs. The two lobes are
  lined up by delaying the earlier one, as the unit does itself when the stock app installs a pair. The WAV is
  written in the layout the unit stores such profiles in (`fir.EncodePCM32`: 32-bit integer PCM normalised to the
  largest coefficient, which travels beside it as `maxCoeff`; `docs/API-MAP.md` §4.3) and goes through
  `/api/profile/import`'s checks like any other. `correct.ProfileWith` packs filters made elsewhere (`/api/import/fir`,
  `docs/FORMATS.md`) and takes their timing as given.

Tested on measured speakers (`fixtures/measure-impulse-2026-11-08.json`): the measurement played through its filter
is flat within 0.5 dB in 1/6 octave wherever the limits leave the correction free
(`TestDesignFlattensTheMeasuredResponse`), its phase is one constant within ±3° from 600 Hz to 10 kHz
(`TestDesignLinearisesThePhaseOverTheBand`), the limits hold at every frequency
(`TestDesignRespectsTheLimitsAndHoldsOutsideTheBand`), and the packed profile has the stored layout byte for byte
(`TestProfilePacksAsTheUnitStoresProfiles`, `fixtures/profile-wav-layout.json`).

`POST /api/correct/preview` designs and returns the curves without touching the unit; `POST /api/correct/install`
(class `profile`) imports the result under a new name. The same routes take `"engine": "room"` for the in-room
correction, next.

## In-room correction (`correct.DesignRoom`, engine `room`)
An FIR room correction in the manner of Acourate's room macros and Audiolense, from seat sweeps, as one more engine
of `/api/correct/preview` and `install`, `odx correct --room`, and the correction editor's "In the room, at the seat"
(`correction.html?mode=room`, Tune step 2).

**The design** (`internal/correct/room.go`, `room_phase.go`, `internal/dsp/fdw.go`):
1. **Frequency-dependent window** (`dsp.FDW`): each frequency sees the impulse from its peak through a half-Hann
   `cycles(f)/f` long (with up to 1 ms before the peak faded in), the count straight in log frequency from 15 at
   20 Hz to 5 at 20 kHz, capped by the record. 15 cycles is the usual in-room magnitude figure (Acourate, REW); the
   taper is Audiolense's and DRC-FIR's: the higher the frequency, the fewer cycles of reflections the ear integrates.
   At 40 Hz that is 350 ms (a room mode's ringing is in it), at 1 kHz 9 ms, at 20 kHz 0.25 ms (the direct sound and
   little else). A test pins it: a reflection 5 ms late combs the raw response by +3.5/−6 dB; through the window the
   comb is gone above 3 kHz (< 1 dB) and still there at 150–400 Hz, and a +10 dB mode at 40 Hz keeps its height.
2. **Positions** (the main seat first, optional others): their windowed levels power-averaged (`average.Average`,
   matched over the target's reference band, the main seat weighing `centreWeight`).
3. **Target**: room EQ's (`roomeq.Target`): the default +4 dB below 60 Hz tapering to 0 at 300 Hz, or a preset or
   curve; 300–600 Hz reads 0 dB.
4. **Gain**: target less measurement, cuts to −20 dB, boosts to +3 dB (at most +6) and only where it is safe: never
   below the speaker's bass extension (where the response first comes within 6 dB of the target) and never past the
   demand's morphological opening over a third of an octave. The opening keeps every dip at least a third of an
   octave wide exactly as it is and removes whatever part of a dip is narrower: a null, a cancellation that moves
   with the seat, gets only what its surroundings get (a −25 dB, Q 30 null gets under 2 dB with the limit at 6), alone
   or inside a broad dip, and is reported (`notFilled`). Outside `lowHz..highHz` (default 20–500 Hz) the gain fades to
   0 dB over a third of an octave.
5. **Minimum phase** (`dsp.MinimumPhaseLog` on a 65 536-point grid), realised as 4096 taps with the lobe at 240,
   where the speaker correction has its own: switching between them does not move the sound in time.

**Why the band stops at 500 Hz by default.** Above it the 1 m speaker correction, which sees the speaker without the
room, has already done the work, and the seat's response there is the speaker's off-axis sound and the room's early
reflections. Correcting that at one seat chases what moves with the head (Toole: the steady-state in-room curve above
the transition is a result, not a target). The band goes to 21.6 kHz for whoever wants Acourate's full-range way.

**What 4096 taps do to 30–60 Hz modes** (85 ms of filter, bins 11.7 Hz apart; a mode of quality Q at f rings for
Q/(πf)). Two things take from a +10 dB mode's cut: the window (14 cycles at 40 Hz hold a Q 4 mode's ringing, not all
of a Q 16 one's, so the design sees a narrow mode lower than its steady state) and the taps (a cut whose ringing
outlasts the filter is realised shallower). Pinned by `TestRoomLowFrequencyResolutionOf4096Taps`:

| Mode (+10 dB) | τ | designed | realised | lost |
|---|---|---|---|---|
| 40 Hz Q 4 | 32 ms | −9.4 | −9.3 | 0.1 dB |
| 60 Hz Q 8 | 42 ms | −8.2 | −8.2 | 0 |
| 40 Hz Q 8 | 64 ms | −8.3 | −7.3 | 1.0 |
| 30 Hz Q 8 | 85 ms | −8.3 | −6.3 | 2.0 |
| 25 Hz Q 16 | 204 ms | −6.1 | −3.2 | 2.9 |

So the FIR handles the broad modes from 40 Hz up; narrow modes below 40 Hz keep half their peak or more and belong in
the PEQ (an IIR band has no length limit). Room EQ on top of an installed room correction, for those residual narrow
modes, is not built: the room correction refuses sweeps taken with the EQ on, and a new profile
starts without EQ.

**Excess phase** (`phase.on`, off by default). What the minimum-phase filter leaves is the excess phase: a passive
crossover's all-pass turn (the woofer-to-midrange one sits below the 1 m correction's band), the room's late arrivals,
the delay. It is read from each position through a short window of its own (5 cycles at 20 Hz to 3 at 20 kHz,
Audiolense's "5-3"), less the minimum phase of that windowed magnitude, less the best straight line (delay, offset).
The correction undoes its slope (the excess group delay) over `phase.lowHz..highHz` (default 100 Hz–1 kHz) from 0 at
the band's bottom (a fade there, in log frequency only a few Hz wide, would itself ask for more anticipation than the
correction) and fades out over the octave above. With several positions the slope is their weighted median, trusted
as far as their phases agree (full at a resultant of 0.95, about ±18°, none at 0.8): a seat-specific rotation is not
imposed on the others (pinned: a 600 Hz rotation at one of three seats leaves the other two at 0.22 ms of group-delay
spread, against 2.9 ms from a design at that seat alone), Dirac's "common factors" at their simplest. Three limits:
the anticipation never exceeds the 200 samples (4.2 ms) the filter keeps whole ahead of its lobe, and two pre-ringing
checks (`validate.PreRinging`, default −25 dB after a 0.5 ms guard) must each pass 3 dB under the limit: the main seat's
predicted response (its sweep from the guard on, through the filter: `preRing`) and the room filter alone
(`filterPreRing`). Both are needed: the seat's own excess phase takes up much of the filter's anticipation, so
the seat check alone would pass a filter that rings ahead plainly wherever that excess phase differs; the filter-alone
check bounds what any seat hears. The share corrected (`strength`) is the most that satisfies all three, by bisection.
The sweep before the guard is set aside (`correct.FromGuard`): a record's own start (the development system's has a decaying offset at
−14 dB of the peak, −17 dB of "pre-ringing" by itself) and the speaker correction's own anticipation are not the room
filter's doing. A crossover's all-pass at 250 Hz: its full inverse rings ahead at about −16 dB on its own, so at the
default limit the filter-alone check holds the strength to 0.36 (group-delay spread at the seat 1.9 → 1.2 ms, the
filter alone at −28 dB); at a −10 dB limit it is straightened fully (to 0.1 ms). An all-pass at 60 Hz, Q 2 (10 ms of
group delay) is corrected only as far as the 4.2 ms allows (20 %), less for a stricter limit. Off by default because one seat cannot tell a shared excess phase from its own, and correcting its
own makes every other seat worse; with three or more positions it is worth trying.

**Decision: the room correction is designed through the speaker correction, and installed as their product** (the
`base`). Reasoning:
- The unit has one FIR per output and no second stage. "Stacking" can only mean one 4096-tap filter that does both.
- The seat is measured through what plays, normally the speaker-correction profile P. The room filter R is designed
  against exactly what P leaves at the seat, and the filter installed is P × R (P's spectrum with its 240-sample delay
  taken out, times R's, realised the same way: lobe at 240, the same fades). Designing R from an uncorrected seat sweep
  and multiplying by P would correct twice what P already fixed.
- The context says what played (`ChainProfile` with its profile and bypass, `ChainProfileFIR` with its filter
  profile). The base is that profile's filter on the output R goes to (the bypass form when bypassed). A pass-through
  (a bypass's unit impulse, `ChainFlat`, `ChainDriver`) means no base: R alone corrects speaker and room together and
  replaces any speaker correction (Acourate's single in-room correction; the band default then still leaves above
  500 Hz alone, so for that use widen it). An import's chain is not known: it is refused unless `base: "none"` says
  the sweep is of the uncorrected speaker. Sweeps taken through different things are refused together.
- What a base may be. The room correction's profile carries the two outputs alone, full range,
  with a pass-through bypass (`correct.Profile`). So a base profile that drives any other output (an active speaker's
  drivers, a subwoofer) is refused, since installing would silence them; and so is one whose filter on the output is
  not full range (`correct.FullRange`, the bypass rule's test: a crossover branch), since the product would carry its
  band limit and the pass-through bypass would give that driver the full band. The base's lobe must sit within 0.5 ms
  of the 240 samples (5 ms) that every correction of ours, and every one made by the stock setup app, has: the product is
  centred on the base's own largest tap (a stock-app filter's can sit at 239) and realised with its lobe at 240; a lobe far from there (a linear-phase
  filter's, mid-file) has response ahead of it that 240 samples of lead cannot hold. The base is the unit's 48 kHz
  filter resampled to the sweeps' rate (`resample.FIR`), for the design, the preview and the audition's prediction
  alike; a design from a sweep at another rate previews and auditions, and its install is refused by the upload rules
  (the unit's filters run at 48 kHz), as a speaker correction's from such a sweep is.
- Room EQ: a new profile starts without EQ (the unit keeps EQ per profile), and R is meant to take its place below
  500 Hz, so a seat sweep measured with the EQ on is refused (R would assume an EQ the new profile does not have).
- Cost, measured on the development system's seat sweeps (`fixtures/room-impulse-2026-11-08.json`) through a speaker
  correction made by the stock app: the product loses −54/−55 dB of its energy ahead of
  the lobe (−38/−49 with the phase correction on); on a synthetic seat the product's gain is within 0.07 dB of the two
  gains' sum. The preview's `gain` is the installed product's change against P, read exactly at each frequency, so
  what is drawn is what the unit will play.
- Safety is the install path's: `correct.Profile` (outputs 0–5 only; the tweeter outputs never), the pass-through
  bypass, `unit.ValidateImport` with `fir.DefaultRules` (≤ 4096 taps, no channel above +12 dB, 6/7 high-passed), then
  the profile import. No new route to the unit.

**On the development system** (the seat sweeps of `fixtures/room-impulse-2026-11-08.json`, defaults, on a speaker
correction made by the stock app): 20–500 Hz, the seat is 6.19
dB RMS off the default target on the left and 5.80 on the right; corrected, 1.23 and 2.14. The filter's gain runs
−15.3 to +2.6 dB (left) and −17.9 to +0.7 dB (right); the extension is 20 Hz on both; nulls left alone: left 105,
131 and 440 Hz (3.3, 4.8, 4.3 dB under the target), right 53 and 123 Hz (8.7 and 12.2 dB), which is most of the
right's remaining error. With the phase correction on (one position each): strength 0.35 on the left (set by the
filter-alone pre-ringing check; the anticipation would allow 0.79) and 0.58 on the right (set by the 4.2 ms
anticipation), excess group delay over 100 Hz–1 kHz 1.91 → 1.35 ms RMS (left) and 1.52 → 0.80 (right); the seat's
predicted pre-ringing is under the record's floor.

## Filter audition (hear a correction before installing it; `internal/audition`, `internal/gateway/audition.go`)
The listener hears a candidate correction on real music, A/B against the installed profile, without the candidate
being written to the unit. It works only on music the gateway streams (Play: Roon, AirPlay, Spotify, UPnP) into the
DEQX input its output feeds (USB for wired, Streaming for wireless); with the DEQX on another input it is refused.

**How.** For the whole audition the unit plays the active profile's **bypass form** and the gateway convolves the
stream: with the profile's own filter for the two corrected outputs (**A, installed**) or with the candidate (**B**).
Both branches live in the gateway, so A/B is a 40 ms raised-cosine crossfade there: click-free, no write to the
unit, the same latency on both sides, and exactly level-matched. (The first plan switched the unit's bypass on every
A/B; a profile switch is slow, not click-free, reloads the variant's PEQ, and made "installed" one unit-filter and
"candidate" another path. Running both in software costs nothing extra: the convolver keeps the input's history, so
the branch not playing is not computed.) The unit is written twice: bypass on at the start, off at the end.

- **What the bypass may change.** Started only when, in the profile's export, the bypass of each corrected output
  is a plain pass-through and every other output's bypass equals its filter. So a band-limited output (whose bypass
  keeps its crossover, `correct.ProfileWith`) or a correction on an output the candidate does not cover is refused
  before anything is written: in bypass it would play uncorrected. The candidate is what installing would write: the
  design run through `correct.Profile` (lobe alignment, 32-bit packing) and read back. Both sides must be designed
  (a one-side profile leaves the other output silent).
- **Room EQ.** The unit keeps EQ per variant. If the bypass form has the profile's bands, the unit runs them; if it
  has none, the gateway runs the profile's bands (RBJ peaking, `analysis.Peaking`) on both branches; if it has bands
  of its own, the start is refused and the unit switched back.
- **Headroom.** The candidate may boost up to +12 dB (`audition.MaxBoostDB`; more is 422). Both filtered branches
  share one attenuation: the larger peak gain of the two (room EQ included) taken off, never a make-up gain, so
  nothing plays above 0 dB net and A and B stay level with each other. The output is clamped, not wrapped.
- **Order.** Start: unit to bypass, then the gateway fades from the plain music to A. End: the gateway fades to the
  plain music, stops filtering, waits for the output's own delay to play out (whenever the filter ever ran, paused or
  not), then switches the unit back. The unit's filter and the gateway's never run on the same audio. As the gateway
  stops, the filter goes at once and the wait covers the restore's own timeout.
- **The end** comes when the listener stops; when no keepalive or switch arrives for the lease (2 min; the page sends
  one every quarter while visible); when the gateway has played nothing for 5 s; when the DEQX leaves the gateway's
  input; when the gateway's output changes; when the unit's connection drops; when the gateway stops (put back while
  the connection is still open); when the snapshot says the profile changed elsewhere. Every end reads the unit
  first and switches back only if it still plays that bypass, so a stale snapshot cannot leave it there, nor can the
  gateway undo someone else's choice. A record (`serve --audition-record`, beside eq-sets.json; without one no
  audition starts) names the profile while its bypass is the gateway's; a restore that fails is tried again every
  second while the unit is reachable, and by the next connection. While an audition runs, every write that switches
  the variant, replaces a profile, changes the bypass's outputs or measures through the unit is 409: profile select,
  bypass, rename, duplicate, delete, import, correction install, FIR import, trim, delay, EQ writes, undo, room-EQ
  apply, setup mode, sweeps, Auto, validate, live, playback, the streamer test, restore points and comparisons. It
  does not start over a pending restore point or a running activity, and the restore-point watchdog waits for it.
  The Speaker correction page blocks its installs meanwhile.
- **DSP** (`internal/audition`). Zero-latency uniformly partitioned overlap-save: the first 128 taps direct-form, the
  rest in 256-point FFTs one block behind, left and right packed into one complex FFT, the input's spectra shared by
  every kernel. Filters are resampled to the stream's rate (`internal/resample`) the first time a rate plays.
  `BenchmarkEngine` (M2 Pro, one core, 4096 taps at 48 kHz and five EQ bands): 44.1 kHz 104× real time (60× while
  crossfading), 96 kHz 39× (22×), 192 kHz 14× (7.7×). The hub's `Processor` hook runs it in the pump, before volume
  mode "down"; the reference keeps what was sent, and `bitPerfect` is false (`output.processed`).
- **Predicted response.** Each side: the measurement, the measurement through the candidate and through the installed
  filter (`correct.Evaluate`), and the design's target (its level, flat over the corrected band). Speaker
  correction's plot draws the target with the measured and predicted curves.

| Method | Path | Does |
|---|---|---|
| GET | `/api/audition` | `{state: off\|running\|ending, playing?: installed\|candidate, profile?, outputs?: {left, right}, gainDb?, peaks?: {installedDb, candidateDb}, eq?: none\|unit\|gateway, eqBands, sides?: [{side, measurement, output, lowHz, levelDb, measured, target, candidate, installed}], leaseMs, startedAt?, expiresAt?, last?: {reason, at, restored, error?}, pending?, ready: {ok, why?}}` |
| POST | `/api/audition` | the `/api/correct/preview` body (both sides) → the view; 409 with why (nothing playing, another input, bypassed, no bypass, an output the bypass would leave uncorrected, the bypass's own EQ, a comparison), 422 over +12 dB |
| POST | `/api/audition/select` | `{play: installed\|candidate}` → view; renews the lease |
| POST | `/api/audition/keepalive` | `{}` → view |
| POST | `/api/audition/stop` | `{}` → view once the unit is back; with none running, tries a pending restore again |

The snapshot carries `audition: {state, playing?, profile}`; the status strip shows "profile · audition, A|B".
**UI**: Speaker correction › **Listen before installing**: after a preview, "Listen to it", then two large keys
(**A** Installed · profile, **B** New filter, as Compare's), keys A/B and Space, the attenuation and where the room
EQ runs, Stop; a reason with its one-tap fix while it cannot start. **CLI**: `odx audition start --left ID --right ID
[correct's flags] [--detach]` (a, b, Enter toggles, q stops), `odx audition [status] | a | b | keepalive | stop`.

**Not yet verified live**: that the DEQX's bypass switch itself is acceptable at the start and end (a
mute or click there is the unit's), that A at the gateway sounds as the profile does on the unit, and the wireless
output's ~3 s delay before a fade is heard.

## Comparisons (level-matched, optionally blind)
Why: a louder version of the same music is heard as better well under 1 dB of difference, so an A/B that is not
level-matched mostly measures level. A **contender** is a profile, normal or
bypass, with an EQ: a saved set, `off` (none), or nothing ("as stored": the bands the profile variant had when the
comparison first selected it, written back when needed, since a set written for another contender overwrites them on
the unit). A comparison has 2–4 contenders.

**Prediction** (`compare.Predict`, at creation). Per contender and side: the seat measurement (whole side, channel
−1/−2; default the newest, or named) times the contender's filter (the profile's main FIR read through the export,
cached per profile until a profile operation changes the name list; a side is the sum of its outputs' filters, so
one output per side is that output, an active crossover its electrical sum; bypass = flat) times its EQ bands for
that side (RBJ peaking, as `internal/analysis`). Power only: |M|²·|F|²·|EQ|² on the measurement's 65536-point FFT
bins (from 2 ms before the peak, ungated: the room is part of the seat), no smoothing, so a filter's delay changes
nothing. The loudness is pink noise (power ∝ 1/f) from 20 Hz to 20 kHz through that and the **K-weighting** of
ITU-R BS.1770-4 Annex 1 (pre-filter Table 1: b = 1.53512485958697, −2.69169618940638, 1.19839281085285, a =
−1.69065929318241, 0.73248077421585; RLB Table 2: b = 1, −2, 1, a = −1.99004745483398, 0.99007225036621; 48 kHz, so
measurements must be at 48 kHz), power-summed over L and R. Offset = −(loudness − the quietest's): 0 for the
quietest, negative for the rest, so the match only ever trims down. Tests: +3 dB broadband → −3 dB; a +6 dB bass band
at 50 Hz → −0.37 dB K-weighted (−1.09 unweighted), against an independent log-grid integration. "As stored" is
predicted from the export's PEQ, or the unit's bands when that variant is active; a bypass variant's stored EQ is not
in the export, so "as stored" on an inactive bypass contender is refused (409): give it a set or `off`. Not modelled:
the profile's per-output Gain trims (mixer state in the export); the manual trim covers what the prediction misses.

**Switching** (`POST /api/compare/{id}/select {label}`). The listener's **base** volume is Master less the offset in
effect (`applied`, which includes the unit's 0.5 dB steps), read at every switch, so a volume change between switches
carries over and the steps never accumulate. Target = quantise(base + offset + trim); above the ceiling it is refused
before anything changes (422, saying how far to turn down), never clipped. Going to a quieter target the volume is
written first, so a louder filter is never heard too loud. Then the profile variant is selected under the profile lock
and the unit is re-read until it reports it (≤ 5 s), the EQ is applied (skipped when the bands are already there; a
write drops that variant's EQ off stash, as any EQ write does), and Master is read back from the mixer
(`getElementState`) and written until it matches, at most twice: the unit has been seen to drop a volume write sent
just after a profile switch. If it still does not match, 502 "not level-matched" and nothing is said to be playing.
Matching is to ±0.25 dB (the unit's 0.5 dB volume steps). One comparison is active at a time; the last 10 are kept.

**Kept across restarts** (a gateway restarted in the middle of a blind test would otherwise answer the next key
press with `no comparison`). Every change (create, each step of a switch, trim, rate, ABX start, answer, end, abandon) is
written to `--compare-store` (default `compare-store.bin` beside `prefs.json`, refused inside `--data-dir`; empty
keeps them in memory only): `compare.Saved` per comparison, the blind secret included (the order behind the numbers,
every trial's X), plus the offset in effect (`applied`) and each variant's bands as first found. Because of the
secret the file is sealed: a magic line (`compareMagic`, `internal/gateway/compare_store.go`), AES-256-GCM, key in the login
keychain as service `odx`, account `compare-key` (`internal/secret`, created on first save, never on a command line),
0600, temp file and
rename. `--compare-key plain` writes it as JSON, 0600, and exists only for systems without a keychain: it is refused on
macOS, and the keychain is refused elsewhere. On Linux plain is therefore the default and the only choice: the file
is readable by the gateway's user alone, in a 0700 directory (`serve` closes the data directory to other users
when it starts, `closeAppDir`, the other stores having made it 0755; on Linux only), and the blind secret is as safe as that user's files
are. No keyring is used (a service without a desktop session has none to count on), and a key in a file beside the
one it locks would add nothing to the file's mode. On startup the active comparison resumes exactly: labels, what is
playing, trims, ratings, ABX progress, the blind mask, and the base (Master − `applied`, the unit having kept
playing). **Nothing is sent to the unit on restore**; the next switch works as usual. A file that cannot be read
(garbage, another key, no key, plain where sealed is expected, a newer version) or does not add up (`compare.Restore`
checks the order is a permutation, answers form a prefix, labels exist…; one active comparison, the one not ended) is
refused whole: logged, reported as `storeError` by `GET /api/compare`, comparisons cannot start (500) and the file is
never overwritten; fix or remove it. **One record** that is not one a session could have reached (a trim out of
range, a rating of 9…) costs only that comparison: the rest are restored, the file as it was found is first copied to
`<file>.unreadable-<UTC time>` (sealed as the store is, 0600; if the copy cannot be made the file is refused
instead), the record is logged, `GET /api/compare` reports it as `storeWarning`, and the store is written without it.
If it was the comparison in progress, nothing is resumed (the unit keeps playing what it last switched to). A
labelled comparison turned into an ABX test drops its preference (an ABX test is scored by its answers); records
from before that, which hold both, restore without the preference (read strictly, such a record would make the
whole store unreadable at the next restart). A save that fails after a change is a 500 saying a restart would lose it.

If the gateway still answers 404 `no comparison` (a lost or removed store), `compare.html` does not show the raw
error: it says the comparison was lost when the gateway restarted, lists its results so far (ratings, ABX trials
answered, the session log; not which number was which, nor whether answers were right) and offers to start again
with the same mode, contenders, seat and trials. The page keeps the options it started a comparison with in
`localStorage` (`odx.compare.setup`; contenders only, never the order), since a blind view names none until the end; one started
elsewhere and blind can only be set up again.

**Blind modes.** `blind`: neutral labels 1–n in an order shuffled server-side (Fisher–Yates on a runtime-seeded
source); the listener rates 1–5; the end reveals. `abx`: exactly two contenders (or `POST …/abx` on a labelled pair),
N trials (default 10, 5–50), each X drawn server-side; A, B and X may be played freely; the answer is "X is A/B"; the
score and each trial's truth appear only at the end (after the last answer it ends itself), with the exact one-sided
binomial p = P(≥ k right of n | p = ½). While a blind or ABX comparison is active the snapshot sets `blind`, and every
client copy of it (`/api/state`, SSE, profile-operation replies, `GET /api/peq/sets`'s `off`, and so the MCP state,
profile and EQ tools) hides `profile`, `bypassed`, `peq`, `peqOff`, `delays` and `trims` (listed in `masked`) and
shows the base as `volumeDb` (Master carries the offset). An absolute `POST /api/volume` is then a base too, and its
answer is the base. Writes that would spoil or reveal the test answer 409 (profile select/bypass/rename/duplicate/
delete/import, trim, delay, every PEQ and EQ-set write, room EQ apply, correction install, FIR import), as does an
analysis with `?eq=unit`. The comparison views (`compare.View`) show identities and offsets only when labelled (ABX
shows A's and B's identity, never X's or the offsets), everything once ended.

**Measuring during a comparison.** A measurement's context records the comparison in progress (`compare`) and the
label playing (`compareLabel`), and takes the comparison's ID as its `tag` unless one was given; the stored context
keeps what really played. While that comparison is blind and running, every client copy of such a context
(`/api/measure` listing and views, the recording, sweep and import replies, `/api/measurements` with its filters and
sessions, and so the MCP measurement tools) has `hidden: true` and no profile, bypass, EQ set, bands, Master or loaded
filter; a profile or EQ-set filter cannot find it. `/api/validate` refuses (409) a report naming one, refuses
`eq=unit`, and does not fall back to the unit's live profile or EQ during a blind test. After the end the full context
shows, so `sessions.html?tag=<id>` tells exactly which contender each measurement heard. On `compare.html`, "Measure
this" on a label plays it, then opens `measure.html?tag=<id>&purpose=validation` in a new tab (closed again if the
switch is refused); the results link to `sessions.html?tag=<id>`.

**What to expect (curves).** `compare.CurvesOf` reads the same bins as the loudness prediction (seat measurement ×
the profile's side filter × the contender's EQ) and returns, per contender, the response at the seat and the filter's
own ("the change only", no room), per side and L+R (power average), 1/6-octave smoothed (power) on a 1/24-octave grid
20 Hz–20 kHz, rounded to 0.01 dB, **each moved by its offset**, so curves and deltas are as heard after level
matching. The seat curves share one arbitrary reference (contender A's L+R mean 200 Hz–2 kHz before its offset).
The preview returns them for A, B…; a stored comparison's are computed on request (`GET …/curves`) from what it names
now: its seat measurement IDs, the profiles' filters as the unit holds them, the EQ sets as they now stand (an edited
set is drawn edited), and for a contender "as stored" the bands the comparison switched to for that variant (recorded
on its first switch to it, so the unit having moved on since does not change the picture), falling back, if it never
played that variant, to the preview's rule (the active variant's bands, else the profile export's). The setup screen
draws them once the preview returns and the results draw them for a labelled comparison any time and a blind one
after the reveal: every option (2–4) at the seat in its label colour, a delta panel of every other option minus the
reference ("Difference from: A | B | C | D", A by default) with a 0 dB line, an "At the seat | The change only"
toggle, and a caption of one line per non-reference option ("B has 4.2 dB more bass (below 120 Hz) … than A, at matched
loudness": mean deltas below 120 Hz, 120 Hz–3 kHz and above 3 kHz). Drawn by `web/static/plots/compare.js` on the live
plot's scale and grid.

| Method | Path | Body / result |
|---|---|---|
| GET | `/api/compare` | `{active, comparisons, storeError?, storeWarning?}` (views, newest first; `storeError` when the store file could not be read; `storeWarning` when records of it were left out at startup) |
| POST | `/api/compare` | `{mode?: ab\|blind\|abx, contenders: [{profile, bypass?, eq?}], seat?: {left, right}, trials?}` → view |
| POST | `/api/compare/preview` | `{contenders, seat?}` → `{loudnessDb, offsetDb, seat, curves}`: the same prediction without starting anything, so the page shows the offsets, their seat sweeps and what each option will sound like up front; 409 while a comparison runs |
| GET | `/api/compare/{id}` | view |
| GET | `/api/compare/{id}/curves` | curves (below) under the comparison's labels, at its offsets with trims; labelled any time, blind/ABX only once ended (409 before); none at all (409) while a blind or ABX test is in progress, an earlier comparison's included, since they are computed from what the unit holds now and could show what the test plays; 404 naming a seat measurement, EQ set or profile deleted since |
| POST | `/api/compare/{id}/select` | `{label}` → `{comparison, baseDb, masterDb?, offsetDb?}` (the last two only when labelled) |
| POST | `/api/compare/{id}/trim` | `{label, db}` (±6 dB, not X) → view |
| POST | `/api/compare/{id}/rate` | `{label, rating}` (1–5, 0 clears; not ABX) → view |
| POST | `/api/compare/{id}/prefer` | `{label}`: the option the listener prefers, `none` for no preference, `""` to take it back → view (`preference`: that label or `none`). Not ABX; a labelled comparison takes it after its end too, a blind one only before the reveal (409 after). Stored by contender (`compare.Saved.preference`, −1 for none), shown by label, so a blind one gives nothing away |
| POST | `/api/compare/{id}/abx` | `{trials?}` → view |
| POST | `/api/compare/{id}/answer` | `{answer: A\|B}` → view |
| POST | `/api/compare/{id}/end` | → the revealed view |
| DELETE | `/api/compare/{id}` | abandon: dropped without a reveal |

Page `compare.html` (Compare in the navigation; Listen and Library › Sound & unit show a banner and hide the profile,
outputs and EQ while a blind test runs): setup (mode as three radio cards; options from the profiles and sets,
favourites first; the first two rows are the first two profiles in that order: starred ones, then the listener's own,
then the unit's built-in ones, each in the unit's order, with a starred EQ set, when there is one, on both rows
(`defaultRows`, `web/static/compare.js`); trials;
the seat sweeps the levels come from, named up front with a Change), and each option's **level match shown before
starting** (`POST /api/compare/preview`, re-run a moment after any change), the pads (one tap or one key switches:
A–D, 1–4 in a blind test, X; Space goes back to the one played before), the base volume ± buttons, trims, blind
ratings, ABX pips and answers, in a labelled comparison "I prefer A / B … / No preference" (a second tap takes it back) and optional 1–5 ratings, a running log of what was played, rated and answered, results with the p-value read
out plainly, the preference ("You preferred B: …", askable in a labelled comparison's results when none was given) and notes, and
earlier results as a table (when, options, result: the ABX p-value, or the preference and ratings). Every EQ set is named by
`format.setLabel` ("Harman · 11 Nov 18:21"), in the pickers, the pads, the curves' legend, the history and what plays now. CLI:
`odx compare new --a PROFILE[:bypass][@EQSET] --b … [--blind | --abx [--trials N]] [--seat L,R]`, `play`, `trim`,
`rate`, `abx ID` (interactive), `end`, `abandon`. MCP: `odx_compare_*`.

## Favourites, notes and input names (`internal/prefs`, `/api/prefs`)
The listener's own annotations, kept on the gateway so the phone, the Mac, the CLI and MCP share them, in **one** JSON
file, `--prefs` (default `<UserConfigDir>/odx/prefs.json`, beside `eq-sets.json`; `serve` refuses a path inside
`--data-dir`, like `--eq-sets`, `--groups` and `--mic-cal`). Writes are atomic (temporary file, rename). A file that
cannot be read, is of a newer version, or names a kind this version does not know is reported (log, and `GET
/api/prefs` answers 500 with the reason) and never overwritten: every prefs write fails (500) until it is fixed, and
operations on the items themselves go ahead without filing anything.

- **Favourites**: profiles and EQ sets. The UI lists them first and marks them ★ (Listen's pickers, Library › Sound & unit's
  profile list and set buttons, the compare page's pickers, the EQ designer's "start from", the Measurements page's EQ choice, the
  validation filters).
- **Notes**: per profile, EQ set, comparison (by ID) and measurement (by ID): `{id, text (1–500 characters, line
  breaks allowed), at, edited?, author?}` (author: a device label ≤ 40 characters; the pages send the device kind,
  the CLI `$ODX_AUTHOR` or `--author`). At most 200 per item. The item must exist when a note or favourite is added
  (404; 503 for a profile while the profile list is not known yet).
- **Keeping in step.** Notes are filed by name, so the gateway follows the items: a profile rename (after the unit's
  list is reloaded, as the EQ off stashes are) and an EQ set rename move them. When an item goes away (a profile we
  delete, a profile gone from the unit's list without us, e.g. the vendor app, an EQ set deleted, a measurement
  deleted, a comparison abandoned) its notes become an **orphan** `{id, kind, name, favourite, notes, removed,
  reason}` and its favourite is dropped. Orphans rather than dropping because notes are the one thing here that cannot
  be recreated, and a profile can vanish from the list without anyone meaning to delete its notes (a rename in the
  vendor app reads as a delete plus a new name); the orphan list makes that visible and recoverable (restore onto an
  existing item of the same kind, or clear). A name a new item takes (a new profile or set, a duplicate, a rename onto
  it, a measurement ID reused within a second of a delete) starts clean: anything still filed under it is orphaned
  first, so nothing is ever inherited silently. Saving over an existing set keeps its notes (it is the same set,
  edited). The session's own profile reloads orphan names missing from a non-empty list only when no profile
  operation of ours is running (that one reconciles itself, rename included). Comparisons that age out of memory keep
  their notes (they are the record of the test).
- **Blind tests.** Nothing here says what plays: the answers of `/api/prefs` and the snapshot's `sourceLabels` and
  `prefsRev` are identical whichever contender plays (tested), and notes or favourites may be written during a test.
  Renaming a set is refused during a blind test, as every EQ-set write is.
- **Input names.** The unit keeps its own name per input button (Optical 1 may be `tv`). The gateway reads `GET
  :4321/sourceButtonNames` (keys `opt1`→optical1, `opt2`→optical2, `stream`→streaming, `aes`, `coax`, `phono`,
  `rca`, `xlr`, `usb`; GET only, `docs/API-MAP.md` §10a) when a session starts and every 30 s; a
  failure keeps the last names and is logged once (and once more when it recovers). A name equal to the unit's stock
  one (`opt 1`, `stream`, `AES-3`, …) counts as unchanged. The snapshot's `sourceLabels` gives every source `{label,
  origin: local|unit|default, unit?}`: a local name (stored in the prefs file) if set, else the unit's changed name,
  else our default (`Optical 1`, …); clearing the local name falls back. Every client shows inputs by it (Listen's
  input tiles and its "Rename an input", `odx source`/`status`, MCP state, the compare page's "now playing", the contexts on the Measurements
  and Validation pages: a recording's context now records the input it came in on, `source`). Names are aliases for
  `POST /api/source`, case-insensitive; a name that fits two inputs (two alike on the unit, or one equal to another
  input's own name) is refused as ambiguous, and a local name another input answers to is refused when set.
  **Open: writing names to the unit.** No write path is known (the stock UI only reads `/sourceButtonNames`; the
  status RPC has `getSourceButtonNames` but no setter), so local names stay on the gateway; the unit's front panel
  keeps its own.

| Method | Path | Body / result |
|---|---|---|
| GET | `/api/prefs` | `{version, favourites: {profile: [], eqset: []}, notes: {profile\|eqset\|compare\|measurement: {name: [note]}}, orphans: [], sourceLabels: {source: local name}}`; 500 with the reason when the file is unreadable |
| PUT | `/api/prefs/favourite` | `{kind: profile\|eqset, name, on}` → `{favourites}` |
| POST | `/api/prefs/notes` | `{kind, name, text, author?}` → the note with `kind`, `name` |
| PUT · DELETE | `/api/prefs/notes/{id}` | `{text}` → the note (`edited` set) · `{deleted}` |
| DELETE | `/api/prefs/orphans`, `/api/prefs/orphans/{id}` | clear all, or one |
| POST | `/api/prefs/orphans/{id}/restore` | `{name?}` (default its old name; must exist, same kind) → everything |
| PUT | `/api/prefs/source-label` | `{source (canonical, alias or name), label: string\|null}`; null or "" clears → `{source, sourceLabels}` |

The snapshot's `prefsRev` counts prefs changes, so pages re-read `/api/prefs` when it moves. Pages share
`web/static/prefs.js` (load, favourites order and stars, the notes panel, input names). CLI: `odx fav [ls|add|rm] profile|eq NAME`, `odx note ls|add|edit|rm|orphans …`, `odx source rename
SOURCE NAME|--reset`, `odx peq rename OLD NEW`. MCP: `odx_prefs_get`, `odx_favourite_set`, `odx_note_*`,
`odx_notes_orphans_clear`, `odx_notes_orphan_restore`, `odx_source_rename`, `odx_eq_sets_rename` (bounds from
`internal/prefs`).

## Network players
With `--frontends`, the gateway is itself a network player named "odx": AirPlay 1, UPnP/DLNA, Squeezebox (Roon,
Lyrion) and Spotify Connect front ends feed one hub, which plays to a device of this computer (wired into the unit)
or, with `--wireless-out` and the `stream` write class, through the DEQX's own streamer. `docs/STREAMER.md` is its
design: the hub, the outputs, the safety rules for volume, each front end. `docs/ROON.md` is the read-only Roon
extension that supplies titles and artwork for what Roon plays to it. `GET /api/streamer` and the routes beside it
are in the closed loop's table above.

## MCP (AI clients)
`internal/mcpserver` exposes the API to Model Context Protocol clients, on the official Go SDK
(`github.com/modelcontextprotocol/go-sdk` v1.8.0). Usage, client config and the tool list: `docs/MCP.md`.
- **Tools are thin wrappers over this HTTP API**, never over `internal/unit` directly: on `/mcp` they call the
  gateway's own handler in-process (`mcpserver.InProcess`, a streaming in-memory `http.RoundTripper`), and `odx mcp`
  (stdio) calls a running gateway over HTTP. So the ceiling, the sweep rules, the import checks and the write guard
  apply to every tool exactly as to the UI and the CLI, and there is one implementation of each operation.
- **`/mcp`** (Streamable HTTP, stateless, JSON responses) is mounted beside the API, outside `sameOriginJSON`: the
  in-process calls carry no browser headers, so the guard could not judge them; `/mcp` applies the same origin rule
  itself (see Rules), answering 403 with a JSON-RPC error, as the transport spec asks (2025-11-25, "Security Warning":
  validate `Origin`, 403 when present and invalid). The SDK also refuses a non-loopback `Host` arriving on a loopback
  address.
- **Access: `--mcp off|read|full`, default `read`**, on `serve` (for `/mcp`) and on `odx
  mcp`. `read` registers only the read-only tools, so the write tools are neither listed nor callable. `full` adds the
  write tools of the classes the gateway allows (`mcpserver.WithWrites`, `toolClasses`: each write tool has the class
  of the route it calls, or `""` for the gateway's own files, which `full` always offers): `/mcp` takes them from
  `--writes`, `odx mcp` asks the gateway's `GET /api/info` and, when it cannot tell, offers none and says so on
  stderr. The gateway refuses a tool of an off class anyway (the tool's error is the 403's reason); not listing it
  keeps a model from planning with a tool that can only fail. Browsers are kept out by the Origin check. A login, if
  the gateway ever gets one, belongs in front of `/api` and `/mcp` together.
- Annotations: `readOnlyHint` on reads (previews and analysis included), `destructiveHint` on anything that
  overwrites EQ, installs, renames or deletes a profile, or deletes data; `idempotentHint` where repeating changes
  nothing. Large results (analysis grids, preview curves, logs) are thinned and rounded to 4 significant digits by
  default, with parameters to get more (whole numbers and index/count fields are never rounded); impulses and
  profile documents come as resource links unless asked inline. A profile export is kept per profile for 2 minutes
  so the summary and its linked resource cost the unit one export; concurrent requests share it, and it is dropped
  after any write tool runs or when the snapshot's `updatedAt` moves (a change by any client).
- Schema bounds come from the packages that enforce them (`correct`, `roomeq`, `average`, `sweep`,
  `measure`'s distortion options), never from literals in the tool code; a test probes each bound against the validator.
- Resources: `odx://state`, `odx://measurements`, the docs, and templates for an impulse WAV and a profile export.
  Prompts: `room-eq-review`, `speaker-correction-review`.

## Config
Flags, then env (`ODX_UNIT`, `ODX_STREAMER`, `ODX_LISTEN`), then defaults: unit `deqxy3.local`, streamer
`deqx-gen-4.local`, listen `:7341`. These are DEQX's factory names for the two hosts. Names, not IPs: the hosts' DHCP addresses
change across power cycles. The gateway resolves the names on every dial, IPv4 only (`internal/netx`), because an
unqualified .local lookup on macOS waits ~5 s for an IPv6 answer. Per-service URL overrides (`--rpc-url` etc.) exist so the gateway can be pointed at a
local forwarder (`tools/probe/forward.py`), for a binary macOS has not granted Local Network access.
`--max-volume` (default −30 dB) is the Master ceiling; `--max-sweep` (default −20) and `--max-noise` (default −25)
are the ceilings for sweeps and for noise and tones, never above it: left unset they follow a lower `--max-volume`
down, given above it they are an error (`serveCeilings`).
`--writes none|all|level,stream,tone,profile,measure` (env `ODX_WRITES`, default none) names the classes of writes
the gateway makes (Write classes); `--mcp off|read|full` (default read) what `/mcp` offers.
`--frontends off|slimproto,upnp,airplay,spotify` (env `ODX_FRONTENDS`, default off) names the network-player front ends
to run (docs/STREAMER.md); `--streamer` stays the DEQX's own Volumio host.
`--compare-store` (default `compare-store.bin` beside `eq-sets.json`; empty: memory only) and `--compare-key
keychain|plain` (default keychain on macOS, plain elsewhere; see Comparisons, "Kept across restarts").
`--restore-point` (default `restore-point.json` beside `eq-sets.json`; empty: memory only) holds the pending restore
point of a measurement run (see The restore point). `--restore-idle DURATION` (env `ODX_RESTORE_IDLE`; `90s`, `5m`)
is how long a run may stay silent before the gateway puts its restore point back by itself: 0 (the default) is 3
minutes, a negative duration means never (the watchdog only offers the point, and the banner asks).
`--music-dir` (default `~/Music`, `$ODX_MUSIC`; empty disables), `--ffmpeg` (`$ODX_FFMPEG`), `--capture-device`
(default `umik`), `--max-noise` (default −25 dB) and `--playback-url` (`$ODX_PLAYBACK_URL`) configure the closed loop.
Always-on: a launchd agent at `~/Library/LaunchAgents/io.odx.gateway.plist` on macOS, a systemd user service at
`~/.config/systemd/user/odx.service` on Linux.

**Where the files are.** Everything the gateway keeps sits in one per-user directory (`appDir`, `cmd/odx/main.go`),
the measurements in `measurements` inside it and the other stores beside that. On macOS it is
`~/Library/Application Support/odx` (`os.UserConfigDir`). On Linux it is `$XDG_DATA_HOME/odx`, or
`~/.local/share/odx` without one (a relative `$XDG_DATA_HOME` is ignored, as the XDG Base Directory Specification
says): what odx keeps is data, not configuration. The one configuration file is the installer's serve-flags, which on
Linux is in `$XDG_CONFIG_HOME/odx` (`~/.config/odx`).

**Installing** (`make install`, `deploy/install.sh`) restarts the gateway, which would cut off whatever it is in the
middle of, so the installer asks the running gateway first and refuses (exit 3, saying what) while `GET /api/state`
names an `activity` (a playback, an automatic run, a live measurement), `GET /api/compare` has an active comparison,
`GET /api/play` an active playback, `GET /api/streamer` a session (music playing to the gateway), `GET /api/measure`
says `running` (a sweep a page started) or `GET /api/live` has a session still running. It fails closed: a gateway
that holds its port and does not answer within the timeout (3 s per request), or answers an error, refuses the
install too, since no answer is not "nothing in progress"; only nothing listening on the port at all (a first
install, a stopped gateway) and a 404 for an endpoint an older gateway lacks let it through. The guards run before
the build and again after it, immediately before the restart (a build is long enough for a comparison to start);
the binary is built beside the installed one and moved into place only then, so a refused install leaves the
running binary the installed one. `ODX_FORCE_INSTALL=1` skips the guards; `deploy/install.sh --check` runs them
alone. Tested against a fake gateway, with `go` and `launchctl` replaced by stand-ins (`deploy/install_guard_test.go`).

**On Linux** the same script (it asks `uname`) installs a systemd user service from `deploy/odx.service` in place
of the launchd agent: `Restart=always` with `RestartSec=5` for the agent's `KeepAlive` and `ThrottleInterval`,
`WantedBy=default.target` for `RunAtLoad`, the journal (`journalctl --user -u odx`) for the log file. The guards,
the build beside the installed binary and the warnings are the same code. It runs `systemctl --user daemon-reload`,
`enable` and `restart`, and where lingering is off it says that the service runs only while its user is logged in
and names `loginctl enable-linger`, without running it. The after-install check reads `connected` without python,
and takes "no route to host" for what it says (there is no Local Network permission to name). Tested with
`systemctl` and `loginctl` replaced by stand-ins (`deploy/install_systemd_test.go`), on macOS and in a Linux
container; real systemd 252 was asked only to verify a unit the installer wrote. **It has not installed a service on
a real Linux system.**

**Extra serve arguments** live in `~/Library/Application Support/odx/serve-flags` (Linux:
`~/.config/odx/serve-flags`), one argument per line (blank lines
and `#` lines skipped); every install appends them to the agent's `ProgramArguments` (through `plutil`, so spaces and
XML's special characters arrive whole; on Linux to the unit's `ExecStart`, each argument in double quotes with `\`
and `"` escaped and `%` and `$` doubled, so systemd expands nothing in them). The repo's plist template stays the same for everyone; a machine's own
choices (`--writes`, `--wireless-out`, `--live-dump DIR`, …) live beside its data, not in the repo. Without
`--writes` there the installed gateway is read-only, and the installer says so (Write classes).

## Systems

odx runs on macOS and Linux. What differs between them is behind four seams, each chosen at run time from
`runtime.GOOS` (or `uname` in the installer) rather than by build tags, so the code for one system is compiled and
tested on the other:

| | macOS | Linux |
|---|---|---|
| Microphone on the gateway's computer | ffmpeg `-f avfoundation` | ffmpeg `-f alsa` on `plughw:`, devices from `/proc/asound` |
| Wired output | ffmpeg `-f audiotoolbox` (shared device, CoreAudio resamples and mixes) | `aplay` on `plughw:` (the device alone; ALSA converts only what the device cannot do) |
| Comparisons at rest | AES-256-GCM, key in the login keychain | JSON, mode 0600 |
| Data | `~/Library/Application Support/odx` | `~/.local/share/odx` (`$XDG_DATA_HOME`) |
| Always-on service | launchd agent, log file | systemd user service, journal |
| Shared UDP ports (mDNS 5353, SSDP 1900) | `SO_REUSEADDR` + `SO_REUSEPORT` | the same, with `golang.org/x/sys/unix`'s constants |

The only build-tagged files are the socket options (`internal/netx/share_unix.go`, and the multicast sockets that
were already per-system) and a test's `dup2`. `make cross` builds and vets all four targets.

**What has and has not been done on Linux.** Cross-compiled and vetted for amd64 and arm64. The whole Go test suite
run in a Linux container (arm64, Debian 12, Go 1.27, no network), which found and fixed one real fault: the Spotify
sidecar's lifeline used `kill -TERM -- -pgid`, which dash (Debian's `/bin/sh`) does not take, so a killed gateway
would have left go-librespot running. The Linux-only paths (ALSA capture, the aplay output, the systemd installer,
the XDG directories) are unit-tested against stand-ins. Real ffmpeg, aplay and systemd were only asked to accept
what odx gives them. **Never run: odx on real Linux hardware, against a real unit, with a real microphone or audio
device.** Not built for Linux: a keyring for the comparison key, PulseAudio or PipeWire as a capture or output path
(ALSA devices are opened directly), and the computer's friendly name (the host name is used).

## HTTPS
`odx serve` also listens on `--tls-listen` (default `:7342`; empty disables) so pages can use the microphone from
another device (browsers allow `getUserMedia` only in a secure context). `internal/tlscert` keeps a local CA
(`ca.pem`, 10 years) and a server certificate signed by it (397 days, the browsers' maximum) in `--tls-dir`
(default `<config>/odx/tls`, keys 0600). The server certificate covers localhost, loopback, every global unicast
address of an up interface, the mDNS name and `--allowed-host` names; it is reissued by the same CA when those
change (DHCP) or within 30 days of expiry, so a CA the user trusted stays trusted. `GET /odx-ca.pem` serves the CA
for trusting on a phone; `GET /api/tls` tells pages the HTTPS port. The origin rule applies unchanged (the Origin's
host:port must equal Host).
