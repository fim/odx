# DEQX PRE-8 — API map

What a client of the unit has to know, as observed on one PRE-8 (OS 1.4.177, FW 1.18) in October and November 2026.
odx is not affiliated with DEQX; this is interoperability documentation, written so that an owner's own software
can work with their own unit safely. It names the unit's methods and describes what they were seen to do, in our
own words; it contains none of the vendor's code.
Sources:
- the servers' own method lists, from the jrpc-oo `system.listComponents` handshake;
- recorded responses to getter calls (`fixtures/`, made with `tools/probe/rec.py`);
- reading the web apps the unit serves, and watching the stock UI load in a headless browser;
- live write tests, each done muted and restored (§3.4, §3.5), and one recorded calibration run (§12);
- mDNS records.

This file is the contract a client has to honour. Anything not observed live is marked **(static)** (read from the
stock apps) or **(inferred)**. Dates say when something was observed; firmware may change it.

## 1. Topology

The "unit" is **two Linux hosts** on the LAN:

| Host | Role |
|---|---|
| `deqxy3.local` | DSP and control box: Rockchip (`rk3x-i2c`), buildroot, OS 1.4.177, FW 1.18, model `Pre-8`. Runs every control service below. |
| `deqx-gen-4.local` | Streamer module: **Volumio 3** (3.624 in October 2026, 3.912 on 2026-11-10), `variant: deqx`, hardware `mp1`. Provides AirPlay, Tidal Connect, and the Volumio UI and API. |

### The services on deqxy3 that odx deals with

| Port | Service | Protocol | What odx does with it |
|---|---|---|---|
| 80 | the stock control UI ("DEQX Control") | HTTP | **never contacted** by the gateway; a client that does must send GET only (§10a) |
| 4320 | **DeqxStatus RPC** | jrpc-oo WS | getters only: status, voltages, hardware info (§6.1) |
| 4321 | **Status HTTP API** | HTTP GET | small text/JSON getters and the diagnostic logs; GET only (§6.2, §10a) |
| 5432 | the stock setup app | HTTPS, self-signed | not used: the gateway only gives its address (`setupUrl`, §8) |
| 9001 | **Main RPC** | jrpc-oo WS | Mixer (ALSA), FilterManager (profiles), ParaEQServer |
| 9002 | **IO levels RPC** | jrpc-oo WS | level-meter stream (§7) |
| 9000 | measurement server | jrpc-oo WSS | **closed at rest**; opens in setup mode (§3.6, §12) |

The streamer is reached at `deqx-gen-4.local:3000` (Volumio's REST API, §9, §13). mDNS: `_deqxbox._tcp` on deqxy3,
`_Volumio._tcp` → :3000 (`volumioName=DEQX Gen-4`) on deqx-gen-4.

Both hosts take their addresses from DHCP, and they change across power cycles: reach them by name.

## 2. Transport: jrpc-oo over WebSocket (ports 9001, 9002, 4320)

The server is flatmax's **jrpc-oo** (Node). Its method lists hold far more than a client needs; odx calls only the
methods this document names as used.

- **Request:** `{"jsonrpc":"2.0","method":"Class.method","params":{"args":[...]},"id":N}`. Arguments are always
  passed positionally inside `args`.
- **Handshake** (required before calls). Send `system.listComponents` with `params` set to your own exposed method map,
  e.g. `{"system.listComponents":true,"system.extension.dual-batch":true}`. The server replies with its full method
  map as `result`. It also **calls you** with `system.listComponents` (params `[]`), and you must answer with your map.
- **Server→client pushes:** the server invokes methods the client advertised in its handshake, as JSON-RPC requests
  with `params.args`. The names the stock UI exposes are in §2.1.
- **Framing:** a frame can hold a single object, an **array** batch, or the object form
  `{"responses":[…],"requests":[…]}` (the dual-batch extension). Parse all three.
- **The control API has no login.** odx therefore treats the LAN as trusted, as the unit does, and gates its own
  writes: a gateway makes none unless it was started with the classes it may make (`serve --writes`;
  `docs/DESIGN.md`, "Write classes").
- Unless noted, string results are plain JSON strings that need a second `JSON.parse`. The **4320 `DeqxStatus`
  results are wrapped as `",<stdout>,"`**: strip the leading and trailing comma and trim.

### 2.1 Push methods (server → client)

| Name the client advertises | Payload | Meaning |
|---|---|---|
| `MixerBase.clientSync(json)` | JSON string of one mixer element (same shape as a `getState` entry) | an ALSA control changed (volume, mute, source, gains, IR remote) |
| `FilterManager.refreshProfile(filename)` | `"Name.wav"` or `"Name_bypass.wav"` | active profile switched |
| `ParaEQJRPC.refreshFilters({profileName, filters})` | see §5 | PEQ bands changed |
| `ParaEQJRPC.updatePinkNoise(buf)` | Node Buffer JSON | RTA data during measurement |
| `IOLevel.updateFIRLevels(buf)` (:9002) | Node Buffer JSON `{type:"Buffer",data:[bytes]}` → int32 LE frames | level meters (§7) |

**`MixerBase.clientSync` is confirmed live** (`fixtures/write-volume.json`): a client that advertised it received
pushes after another connection wrote `Master`. Pushes are JSON-RPC **requests with an `id`**, so reply with any
`result`. Their element JSON is compact with sorted keys, unlike the pretty-printed `getState`. One `Master` write
produced 5 pushes within ~300 ms: `Master`, then `DAC 0 1`, `DAC 2 3`, `DAC 4 5`, `DAC 6 7`, each at the same dB.
**Master is applied by mirroring it onto the DAC attenuators.** `FilterManager.refreshProfile` is still inferred.

## 3. Mixer (ALSA) — `ws://deqxy3:9001`, class `Mixer`

**First live write test:** `Mixer.setPlaybackChVolDBJSON("Master", 0, -32)` returned
`"{\"name\":\"Master\",\"channel\":0,\"val\":-32}"`, read back as −32 dB (level 191), and was restored to −32.5 dB,
verified. **No `openCard` or `scanMixer` was needed on a fresh connection.**

The card is `hw:0`, already open server-side. The stock UI still calls `openCard("hw:0")` and `scanMixer()` on every
socket. A client should only need `getState`, but whether a fresh connection needs `openCard` first is **unverified**:
`getState` worked without it in our recordings.

### 3.1 Reads (live, 20–160 ms)

| Method | Args | Result |
|---|---|---|
| `Mixer.getState` | — | JSON string: array of **53** elements (fixture `fixtures/main-9001.json`) |
| `Mixer.getElementState` | `name` | JSON string: one element |

Element shape (live):
```json
{"name":"Master","index":0,"hasCommonVolume":1,"isPlaybackMono":1,"hasPlaybackVolume":1,"hasPlaybackSwitch":0,"isEnum":0,
 "playbackVolMax":255,"playbackVolMin":0,"playbackVolMaxDB":0,"playbackVolMinDB":-127.5,
 "playbackVolumes":[{"channel":0,"level":190,"dB":-32.5}], "captureVolumes":[…]}
{"name":"Master Mute", …, "hasPlaybackSwitch":1, "playbackVolumes":[{"channel":0,"switch":0}]}
{"name":"Mode", …, "isEnum":1, "enums":[{"channel":0,"name":"Digital Receiver","index":"0"},{"channel":1,"name":"Analogue Input","index":"127"},…]}
```
**Enum encoding:** `enums[i].name` is the label of item *i*. `enums[0].index` (a **string**) is the currently selected
item index, and `"127"` in the other entries is padding. The flags `has*` and `is*` are `0`/`1`. Volume is
`dB = (level − 255) × 0.5`.

### 3.2 Controls (all 53, live)

| Control | Kind | Range / items | Meaning |
|---|---|---|---|
| `Master` | volume, mono | 0..255 ↔ −127.5..0 dB, 0.5 dB steps; −127.5 = −∞ | **main volume** |
| `Master Mute` | switch | 1 = muted | **main mute** |
| `Control` | enum (**write = command**) | 0 STREAMING, 1 RCA, 2 OPTICAL2, 3 XLR, 4 USB, 5 COAX, 6 PHONO, 7 OPTICAL1, 8 AES, 9 SPEAKER CALIBRATION, 10 EXIT SPEAKER CALIBRATION | **the only way the UI changes source**; reads back the last command |
| `Mode` | enum (read) | 0 Digital Receiver, 1 Analogue Input, 2 Audio Streaming, 3 USB Audio Input, 4 Speaker Calibration | current mode |
| `Digital Input` | enum (read) | 0 "Ch 1" = Optical 1, 1 "Ch 2" = Optical 2, 2 "Ch 3" = Coax, 3 "Ch 4" = AES | selected digital input |
| `Analogue Input Selection` | enum (read) | 0 RCA, 1 XLR, 2 Mic (calibration), 3 Phono | selected analogue input |
| `Gain 0`..`Gain 7` | volume, mono | 0..48 ↔ −12..+12 dB, 0.5 dB steps | per-output trim; pairs (0,1) SUB, (2,3) BASS/MAIN, (4,5) MID, (6,7) HIGH as L/R |
| `Gain N Mute` / `Gain N Invert` | switch | 1 = muted / inverted | per-output mute and polarity |
| `Sensitivity Gain 0`..`7` | volume | 0..96 ↔ −24..+24 dB | input sensitivity trims (**not used by the stock UI**) |
| `RemoteButton` | enum | `REMOTE_BUTTON_{HOME,MENU,BACK,OK,CURSOR_UP,…}_PRESSED`, `…BUTTON_RELEASED` | IR remote events, pushed via clientSync |
| `TX mute` | switch | | changes trigger a profile resync in the UI; meaning unclear |
| `DAC 0 1`..`DAC 6 7`, `SRC` | volume, stereo | 0..255 ↔ −127.5..0 dB | low-level DAC and SRC attenuators (**not touched by the UI**) |
| `DAC DIT Mute`, `DIT Out Src`, `Port A/B source`, `SRC source`, `SRC mclk source`, `AES Receiver Clock`, `I2S Input Selection` | switch / enum | | low-level routing and clocking (**not touched by the UI; leave alone**) |

**Current source** = Mode index: `0` → the `Digital Input` item, `1` → the `Analogue Input Selection` item,
`2` → Streaming, `3` → USB, `4` → setup. Live at mapping time: Mode 0, Digital Input "Ch 1", so **Optical 1**, with
Master at −32.5 dB, unmuted.

### 3.3 Writes (read from the stock UI; exercised live in §3.4 and §3.5)

| Method | Args | UI use |
|---|---|---|
| `Mixer.setPlaybackChVolDBJSON` | `name, channel, dB` | Master volume (`"Master", 0, dB`), output trims (`"Gain N", 0, dB`) |
| `Mixer.setPlaybackSwitchJSON` | `name, 0\|1` → JSON string of the element | mute (`"Master Mute"`), `Gain N Mute`, `Gain N Invert` |
| `Mixer.setSwitchJSON` | `name, index` | source: `("Control", 0..10)` |

The class has further setters. Neither the stock UI nor odx uses them.

The stock UI's volume buttons step **1 dB, or 2 dB below −40 dB**. Its slider throttles sends to one per 157 ms.

### 3.4 Live write behaviour (2026-10-19)
- **Mute:** `setPlaybackSwitchJSON("Master Mute", 1)` pushes `Master Mute` then `TX mute` (switch 1) within ~250 ms.
- **Source:** `setSwitchJSON("Control", n)` pushes `Control` about 2 s later, then `Digital Input` (or the analogue/
  Mode element) about 1.4 s after that. **About 2.5 s per switch.**
- **A source switch clears the user's mute, but only on the surface.** Muted, switching AES → Optical 1 produced
  `TX mute` 0 and `Master Mute` 0 pushes about 2 s after the Control push, so clients show "unmuted". ALSA's
  `Master Mute` **stays 1**. A later write of 1 changes nothing, fires no event, and the unit stays unmuted. That
  was a silent no-op in our first mute implementation. **Gateway handling (live-verified):**
  - **Kick only the stale case.** When the unit reports "unmuted" and the user asks to mute, the gateway reads
    ALSA, and if it holds 1 it writes 0 and then 1 50 ms later. The final write can't be cancelled by the request.
    A mute while genuinely muted is a single write, so there is no blip. Channel mutes and polarity are never
    kicked.
  - **Hold a mute requested during the settle.** The firmware unmutes again ~2.9 s after a source write, so the
    gateway holds a mute requested within 4 s of a switch until that window ends. It then sticks.
  - The gateway does not re-mute on its own: a source switch unmutes, as on the stock unit.
- **`getElementState("TX mute")` always reads 0**, even while a mute that pushed `TX mute 1` is active. Trust the
  pushes for TX mute, not the readback.
- **Profile switch:** `switchToFilter("headphones.wav")` pushes `ParaEQJRPC.refreshFilters({id:"peq.global",
  filters, profileName})` and `FilterManager.refreshProfile("headphones.wav")` together, after ~0.3 s. `filters` can
  be `{}` (an object) rather than `[]`. **Profiles carry mixer state:** `headphones` set `Gain 2`/`Gain 3` to +6 dB,
  and switching back restored 0 dB.

### 3.5 Remaining write classes, live (2026-10-19)
Everything was done with Master muted, and restored. The snapshot afterwards was identical to the one before.
- **Trims, channel mutes, polarity:** `Gain 2` −1 dB → 0, `Gain 7 Mute` on/off, `Gain 7 Invert` on/off. Each pushed
  `clientSync` and was restored.
- **Delay:** `setCurrentProfileChannelDelay(7, 48)` then `(7, 0)`, both confirmed by `getCurrentProfileFirDelays`.
  Delays are not pushed.
- **PEQ:** `updateFilters("peq.global", [band])` then `[]`, both confirmed by `getFilters`. **Observed:** the
  write created `tweeter_protected_allpass.undefined.json` in the profile directory. It is harmless and left in
  place: our code has no file-delete call.
- **Duplicate:** `duplicateFilter("headphones")` creates `headphones-copy`.
- **Rename:** `renameFilter("headphones-copy", "copy test")` **renames the files and then answers error −2
  "error"**. The stock UI ignores the error (console.warn) and refreshes after 1.8 s. The gateway reloads the profile
  list after every profile operation, success or error.
- **Delete:** `deleteFilter("copy test")` works.
- **Streamer:** Volumio `play` was accepted, but `getState` then reported an empty status for 10 s (the web radio
  station likely didn't start). `stop` restored "stop".

### 3.6 Setup mode, bypass, meters (live, 2026-10-19)
- **Leaving setup can stick (2026-10-20 22:48 UTC).** After a setup session entered from the stock app,
  `Control` 10 was accepted and :9000 closed, but `Mode` stayed 4 ("Speaker Calibration") and Master stayed at −98 dB.
  A second `Control` 10 changed nothing. Selecting a source (`Control` 7 = Optical 1) was followed within a second
  by classServer dropping the connection (EOF, :9001 refused about 5 s, then back), and it came back with Control 7
  and Mode 0, the normal state. Whether the write or the restart cleared it is **unclear**. Master had to be
  restored by hand. An earlier run of the same exit (entered via `odx setup on`, no app session) restored the
  previous input normally.
- **Setup mode:** `Control` 9 → Mode "Speaker Calibration" within ~2 s, and the measurement server **wss :9000 opens**.
  `Control` 10 → back to the previous input, and :9000 closes. **Entering it drops Master to −98 dB without a
  push.** Leaving it does not restore the volume, and announces an unmute while ALSA can keep `Master Mute` = 1.
- **Control can stay stale (2026-11-09).** After an acknowledged `Control` 9 the unit went on reporting `Control` 7
  (the previous input) with Mode 4, so Mode 4 read as Optical 1 and sweeps were refused. The gateway holds its own
  acknowledged write against reports of the value it replaced (`controlHold`, gateway.go) until the unit reports
  another Control value, Mode leaves 4, or the connection is renewed. Mode leaving 4 counts only once Mode 4 has been
  seen since the setup write: the unit's reports lag it by 0.3-0.8 s, so a Mode from before the write can arrive
  after it, and that is not setup ending (a test fake delivering pushes out of order showed it ending the hold, and
  the stale Control 7 then counting). A setup the unit never engages (no Mode 4) stops holding after
  `Config.SetupEngageLimit` (default `unit.CommandHold`, 8 s).
- **Pushes are not reliable after setup mode.** Writes to Master and Master Mute went unpushed to the gateway's
  connection, though another connection saw volume pushes. The gateway therefore applies each write's own answer
  (`setPlaybackChVolDBJSON` / `setPlaybackSwitchJSON`), and re-reads the whole mixer 3 s after a setup-mode change.
- **Bypass:** importing a profile generates `<name>_bypass.wav`; `switchToFilter("<name>_bypass.wav")` selects it,
  and the unit then reports the current filter with the `_bypass` suffix.
- **Meters (:9002):** `IOLevel.updateFIRLevels` pushes one 56-byte frame (4 header ints 0..3, 2 inputs, 8 outputs,
  int32) about 17 times a second, 3.2 KiB/s. Real audio read −24 dBFS on input L.
- **Stored measurements:** `getMeasuredData` / `getVerificationData*` return `null` for both factory profiles; the
  format arrives with the first DEQX calibration.
- **Streamer:** `toggle/pause/next/prev/stop` are accepted (`… Success`). With the queued web radio station,
  Volumio showed an empty state after play/toggle (the station likely doesn't start); `stop` restored it.

## 4. Profiles (FIR filters) — `ws://deqxy3:9001`, class `FilterManager`

Profiles are files in the unit's profile directory: `<name>.wav` (FIR), optionally `<name>_bypass.wav`, plus
`<name>.mixer.alsa`, `<name>.peq.global.json` and `<name>.wav.max`. Built-ins `headphones` and
`tweeter_protected_allpass` are not deletable. Valid names match `^[a-zA-Z0-9 _\-]+$`, are at least 2 characters,
and don't end in `_bypass`.

### 4.1 Reads (live)

| Method | Args | Live result |
|---|---|---|
| `getCurrentFilter` | — | `"tweeter_protected_allpass.wav"` (`_bypass.wav` suffix = bypassed) |
| `getCurrentProfileName` / `getCurrentProfileBaseName` / `getMixerRestoredProfileName` | — | `"tweeter_protected_allpass"` |
| `getFilterFileList` | — | string[] of **every** file in the profile dir (35 files, including settings files). Profiles = `*.wav` minus `*_bypass.wav` |
| `getCurrentProfileFirDelays` | — | `{"res":true,"msg":"ok","profileName":…,"delayMap":[0×8]}`; samples at 48 kHz, 0..48000 |
| `getProfileFirDelays` | `name` | same shape |
| `getZeroPaddingDiagnostics` | `name` | `{"status":true,"correctionDeltas":null,"totalByChannel":[512,512,512,512,512,512,0,0]}` |
| `getMeasurementPEQEnabledState` | — | `{"res":true,"enabled":true,"profile":…,"inferred":true}` |
| `isConvolverRunning` / `isMixerRestoreInFlight` | — | bool |
| `getCurrentMD5` | — | hex string (it is actually 64 hex characters, i.e. SHA-256 length) |
| `getDiagnosticData` | `name` | JSON string; the basis of profile export (§4.3) |
| `getMeasuredData` / `getVerificationData` / `getVerificationDataSize` / `getVerificationDataChunk(name, offset, 131072)` | | room-measurement data (static) |
| `getProfileFirWavWithManualDelays` | `name, bypassed` | `{res, wav: base64, msg}` (static) |

### 4.2 Writes (read from the stock UI; exercised live in §3.4, §3.5 and §4.3)

| Operation | Call |
|---|---|
| select profile | `switchToFilter("<name>.wav")`; confirmed by the `FilterManager.refreshProfile` push |
| bypass / unbypass | `switchToFilter("<name>_bypass.wav")` / `switchToFilter("<name>.wav")` |
| duplicate | `duplicateFilter(name)`; the server picks the new name |
| rename | `renameFilter(old, new)` |
| delete | `deleteFilter(name)` |
| import | `importProfileData(JSON.stringify(profile))` → `{res}` / `{duplicate:true}` / `{msg}` |
| per-channel delay | `setCurrentProfileChannelDelay(channel 0..7, samples 0..48000)` |
| save mixer to profile | `saveCurrentProfileMixerState()` (not offered by the stock UI; not used by odx) |

Export format (client-side, from `getDiagnosticData`): `{schemaVersion:1, exportType:"deqx-profile", profileName,
fir:{wav}, activeRoomMeasurementMode, referenceVerificationData, verificationMeasurementData, …}`, saved as
`<name>.deqx-profile.json`.

**Methods odx refuses to call.** odx never calls `saveFile`, `saveFile3`, `saveStereoFile`, `writeAtomicTextFile`,
`stopConvolver`, `restartConvolver`, `externalToDeqx`, `resyncCloudDeqx` or `pullDeqxFiles`, nor the erase and
factory-reset setters of §6.1. `saveFile2` and `wipeFIRMeasure` are called for the temporary measurement filter
`fir-measure` only, in setup mode (§12.5). Every profile odx installs goes through `importProfileData`, so the
gateway's upload checks apply to it (§4.3).

### 4.3 Profile file format and import (live, 2026-10-19)
**This is the route for our own filters (REW → unit).**
- `getDiagnosticData(name)` returns a JSON string: `{profileName, exportDate, xover, peq, mixerAlsa (alsactl state
  text with the Gain N Volume/Mute/Invert controls), firDelays[8], fir:{wav}, firBypass:{wav, maxCoeff}, …}`.
  `wav` is base64.
- **FIR WAV:** RIFF, `fmt` tag 3 (IEEE float), **8 channels, 48 000 Hz, 32-bit**, plus `fact` and `PEAK` chunks.
  It holds **1025 taps** (21.35 ms), linear phase, centred at tap 512, which matches the zero-padding diagnostic of
  512 (this is the factory `tweeter_protected_allpass`; `internal/fir/firtest` builds a synthetic profile of the
  same shape for tests). There is one channel per output: 0/1 sub L/R, 2/3 bass L/R, 4/5 mid L/R, 6/7 high L/R (= `Gain 0..7`).
- **`tweeter_protected_allpass`:** channels 0–5 are a unit impulse (pass-through). Channels 6–7 are a steep
  linear-phase **high-pass**: −75 dB @ 50 Hz, −52 dB @ 200 Hz, −41 dB @ 500 Hz, +1.2 dB @ 1 kHz, flat above.
  The FIRs implement the crossover; **anything uploaded must keep a high-pass on 6–7.**
- **Import:** `importProfileData(JSON.stringify(profile))`, where `profile` is the export plus
  `schemaVersion: 1` and `exportType: "deqx-profile"` with a new `profileName` (the stock UI transform). The answer
  was `{"res":true,"msg":"Imported profile: X","profileName":"X"}`. The unit wrote `X.wav`, `X.mixer.alsa`,
  `X.peq.global.json`, `X.wav.max` and **generated `X_bypass.wav` itself**: pass-through on 0–5, **with the tweeter
  high-pass kept on 6–7**. Re-export was bit-identical. `deleteFilter` removed every file.
- `getProfileFirWavWithManualDelays` returns a WAVE_FORMAT_EXTENSIBLE float file with a streaming-size header
  (data size 0x7FFFF000). Use the `fir.wav` from `getDiagnosticData` as the canonical form.
- **Profiles installed by the stock setup app are stored differently (live, 2026-11-08):** `fir.wav` is
  WAVE_FORMAT_EXTENSIBLE **32-bit integer PCM** (sub-format PCM, channel mask 0x63f, `fact` chunk, streaming
  sizes), **4096 taps**, normalised so the largest coefficient is full scale, with the real peak in `fir.maxCoeff`
  (the largest |coefficient| over all outputs). The writer's rule,
  exact over all 8192 samples: int32 = **trunc**(float32 coeff × (2³¹−1) / maxCoeff) (rounding misses about 2050).
  Header bytes fixed: RIFF 0x7FFFF048, fmt 40 bytes, fact 0x03FFFF80, data 0x7FFFF000. `fir.ParseScaled` reads it,
  `fir.EncodePCM32` writes it and `correct.Profile` emits it (`fixtures/profile-wav-layout.json` holds the headers
  and a hash of such an export; `TestProfilePacksAsTheUnitStoresProfiles`). `maxCoeff` is what `.wav.max` holds.
- **Channel placement by the unit (`saveStereoFile`, §12.5):** each side's `hInv` (linear phase, peak at 239/240) lands on
  the speaker's `chs` (2 = bass L, 3 = bass R) **unchanged apart from a one-sample shift that aligns the two peaks**
  (`correctionDeltas.lrAlignmentByChannel` [.., 1, 0, ..], `lrAlignmentMeta {offset 1, parity even}`); the right
  matched hInv to int32 quantisation (5e-10), the left matched hInv delayed by one sample. The delay is inside
  `fir.wav`, so `correct.Profile` lines the lobes up the same way (the earlier one is delayed to the latest peak).
  Imported WAVs
  (`ProfileWith`) keep the user's timing. **Every other output is
  all zeros (silent)**, including the tweeter outputs: a stock-app profile for single-driver speakers drives only the measured
  outputs. `firBypass.wav` is a unit impulse at tap 0 on the same two outputs, zeros elsewhere, `maxCoeff 1`.
  `hInvMP` is not used by the unit. Total latency 240 samples = 5 ms.
- So `fir-measure` written by `saveFile2(…, chs)` very likely leaves unlisted outputs silent too (same writer);
  still to confirm live (§12.6).

## 5. Parametric EQ — `ws://deqxy3:9001`, class `ParaEQServer`

| Method | Args | Result |
|---|---|---|
| `ParaEQServer.getFilters` | `"peq.global"` | live: `{"id":"peq.global","filters":[]}` (no bands on the current profile) |
| `ParaEQServer.updateFilters` | `"peq.global", filters[]` | (static) writes `<profile>.peq.global.json` and applies it |
| `ParaEQServer.getFileNames` / `getProfileName` | — | paths and profile name |

Band shape (static, PEQ chunk): `{"type":"BPF","Fc":Hz,"dB":gain,"Q":q,"id":n,"channel"?:"L"|"R"}`. A band with no
`channel` applies to both channels (stereo, `"ST"`). Only `BPF` (peaking) is implemented, and the default Q is 3.
Measurement-PEQ toggle: `FilterManager.get/setMeasurementPEQEnabled`.

## 6. Status — `ws://deqxy3:4320` (`DeqxStatus`) and `http://deqxy3:4321`

### 6.1 `DeqxStatus` RPC (live; results wrapped `",…,"`)

| Method | Live value |
|---|---|
| `getModelNumber` / `getOSRevision` / `getFWRevision` | `Pre-8` / `1.4.177` / `1.18` |
| `readIPAddress` | the unit's address |
| `getOutputSampleRate` / `getOutputFilter` | `192` (kHz) / `40` (DAC filter id) |
| `getSourceButtonNames` | `{"aes":"AES-3","stream":"stream","coax":"coax","phono":"phono","opt1":"opt 1","rca":"RCA","opt2":"opt 2","xlr":"XLR","usb":"USB"}` |
| `getSourceGains` | `OPTICAL1=0\nOPTICAL2=0\n…USB=0` (per-source dB offsets) |
| `readDigiBoardVoltage` | JSON `{SVMB:11.93, SV5D:5.07, SV3V3D:3.31, SV1V8D:1.8, SV12V5A:12.41, SV_12V5A:-12.63, SV5VA:4.98, FANTACH:1419}` |
| `readAnaBoardVoltage` | JSON `{S1V2:1.21, SAVCC:4.42, …, PACH1T:-60.31, PACH2T:-60.31, ZERO:false, FULLSCALE:true}` |
| `getALSACards` / `getGPIOInfo` / `getI2CInfo` / `getFreeSpace` | raw command output (`/proc/asound/cards`, `gpioinfo`, `i2cdetect -l`, `df`) |
| `getScreensaverDelay` / `Type` / `Brightness`, `getClockOffset`, `getDisplayFPSStatus`, `getMeasuringRoom`, `getCloudServerEnv` | `31` / `clock-analogue` / `60`, `0`, `false`, `0`, `prod` |
| setters: `setMeasuringRoom`, `erasePersistentData`, `setFactoryResetFlag` | **odx never calls them** |

### 6.2 HTTP :4321 (GET only, live; the **response is the bare value**)

`/modelNumber` `Pre-8` · `/OSRevision` `1.4.177` · `/getIPAddress` · `/sourceButtonNames` (JSON) ·
`/rebootedAfterFlash` `true` · `/systemUpdated` `true` · `/measuringRoom` `0` · `/displayFPS` `false` ·
`/screensaverDelay` `31` · `/screensaverType` `clock-analogue` · `/screensaverBrightness` `60` · `/clockOffset` `0` ·
`/` "DEQX Status" app · `/diagLogs`, `/diagLog?id=…` (diagnostic logs, used by the status app).
One request at a time answers in 30–350 ms.

## 7. Level meters — `ws://deqxy3:9002`

Setup calls (live-captured): `IOLevels.getFIFOHeaderCnt` (H), `getFIFOOffset` (O), `getInChCnt`, `getOutChCnt`.
Frames arrive as pushes `IOLevel.updateFIRLevels({type:"Buffer",data:[…bytes]})`, laid out as int32 LE blocks
`[O..O+H-1 header][MIn input levels][MOut output levels]`. The meter value is `dBFS = 20·log10(|x|/2^31)`.
One push can hold several frames; each starts with the header marker, the int32 sequence `[O, O+1, …, O+H−1]`.
Decode every whole frame (`internal/levels`). The stock UI's meters show inputs in normal use, and the microphone
against the largest output in setup mode.

## 8. Calibration app — `https://deqxy3:5432` (static)

The stock setup app, served by the unit; it works with the measurement server on :9000, open only in setup mode,
and with the vendor's own service. odx uses neither the app nor that service and holds no client for either. What
odx does: it runs sweeps on the unit's measurement server (§12, `internal/measure`), designs its filters on the
gateway (`internal/correct`), and installs them through the profile import (§4.3). The gateway gives the app's
address (`setupUrl`) so the unit's owner can open it.

## 9. Streamer — Volumio on `deqx-gen-4`

Standard Volumio REST on `:3000` (live, GET): `/api/v1/getState` (status, title, artist, uri, trackType, volume…),
`/getQueue`, `/getSystemVersion`, `/getSystemInfo`, `/getzones`, `/listplaylists`. Transport commands follow
Volumio's documented `/api/v1/commands/?cmd=play|pause|stop|next|prev|volume&volume=N` **(documented, not exercised)**.
Its socket.io API, also on :3000, gives push state. The stock DEQX UI only iframes `http://deqx-gen-4.local/` for
streaming.

## 10. Timing and load: notes for a client (measured)

Measured with single calls, and by watching the stock UI's traffic through a local proxy (passive, headless):
- **Every RPC answered in 10–500 ms.**
- **One connection is enough.** The stock UI opens six WebSockets to :9001 and one to :9002, each with its own
  `openCard → scanMixer → getState`; a single connection per port serves a client (§3).
- **:4321 answers one request at a time**, in 30–350 ms. Requests sent before the previous one is answered queue
  up, and with many in flight the wait reached tens of seconds. (Our proxy adds one TCP connection per request, so
  absolute numbers are indicative.) A client should send them one after another and poll sparingly: the stock UI
  asks for three status values about every 0.8 s and six more every ~3.45 s; the gateway reads the input names
  every 30 s and the logs on request.
- **The stock UI reaches the unit by the host name `deqxy3.local`.** Not every device resolves mDNS names, so a
  client should also take an address (`odx serve --unit`).

## 10a. Rules for the unit's services (2026-10-19)
- **GET only to the unit's web servers** (:80 and :4321). Other methods can stop the server on :80 until the unit
  restarts. The gateway never contacts :80 and sends nothing but GET to :4321.
- **Reconnect and re-read when :9001 drops.** Its server restarted once (exit 134, per the unit's diagnostic log),
  right after two new connections and during our first Master volume write. Its supervisor had it back within
  1 s, with a new server epoch. It did not recur in any later test; the cause is unknown.
- **odx has no way to restart the unit**; that is the rear power switch.
- The unit's diagnostic logs are readable at `http://<unit>:4321/diagLogs` and `/diagLog?id=…` (GET, read-only);
  the gateway serves them at `/api/diag`.

## 11. Open items

1. Whether `Control` writes are idempotent, and whether repeating the current source causes a mute blip.
2. What `fir-measure` carries on outputs its channel list does not name (§12.6).
3. Whether a fresh connection ever needs `Mixer.openCard` before a write: never so far (§3).
4. Everything about multi-way profiles on the wire: only the single-driver stereo form has been recorded
   (`docs/MULTIWAY.md` §7).

## 12. Measurement server — `wss://deqxy3:9000` (live, 2026-11-08)

Open only in setup mode (`Control` 9, §3.6). Self-signed certificate (the same as :5432).
What follows comes from one recorded calibration run with the stock setup app (a single-driver stereo pair on
outputs 2 and 3), cross-read against that app's code. **(live)** was seen in the recording, **(static)** was read
from the app and not exercised, **(inferred)** is a reading neither proves. The gateway's client is
`internal/measure`; its routes are under `/api/measure` (`docs/DESIGN.md`).

### 12.1 Transport (live)

- jrpc-oo, the dialect of §2. A **void method answers `{"jsonrpc":"2.0","id":N}`** with neither `result` nor `error`
  (`logMessage*`, `zeroH`, `saveFile`, `saveFile2`, `wipeFIRMeasure`). Treat that as success.
- The handshake is symmetric: each side calls `system.listComponents` and answers with its own method map.
- The stock app opens seven sockets, one per component, each with its own id counter and each repeating the same
  initialisation. One socket is enough.
- Classes served on :9000: `StatusReport`, `FileWatcher`, `PlayRecordProcessEmbedded` (which also carries a
  verification API the stock app does not call: `prepareVerificationMeasurement`, `computeVerificationMeasurement`,
  `getVerificationResult`, …), `ChirpRecorder`, `ChirpRecorderBase`, `FilterManager`, `FileSHA256`, `DeqxStatus`.

### 12.2 Measurement RPCs

| Method | Args | Result (live) | Notes |
|---|---|---|---|
| `ChirpRecorder.getFS` | — | `48000` | |
| `ChirpRecorder.getMaxPlayCh` | — | `8` | |
| `PlayRecordProcessEmbedded.getDefaultDelay` | — | `0.003` (s) | 144 samples: where the impulse peak is put |
| `ChirpRecorderBase.zeroChannel` | `ch` | `-1302` for every channel on the first connect, later `ch` | meaning of −1302 unknown **(inferred: not initialised)** |
| `PlayRecordProcessEmbedded.zeroH` | `ch` | void | clears `h[ch]`, which otherwise **persists** across later runs |
| `ChirpRecorder.running` | — | `false` | checked before every sweep |
| `ChirpRecorderBase.setPlayCh` | `ch` 0..7, or `-1` all left, `-2` all right | `0` | |
| `ChirpRecorder.getAllLeftChIndex` / `getAllRightChIndex` | — | `-1` / `-2` | |
| `ChirpRecorder.run` | — | `0` | starts the play-and-capture thread |
| `ChirpRecorder.threadRunning` | — | `true` … `false` | true for 11.5–12.5 s; the stock app polls at 1 Hz with no timeout |
| `ChirpRecorder.stop` | — | the channel stopped | (static) |
| `PlayRecordProcessEmbedded.computeAndGetImpulsemodel` | `8` (channels), `16000` (impulse length) | §12.3 | 10.6–11.1 s; the reply is 3–3.7 MB of JSON |
| `ChirpRecorderBase.getPlayCh` | — | the last `setPlayCh` value | |
| `PlayRecordProcessEmbedded.computeTOFWithBandpassFilter` | `ch`, `8000`, crossover Hz, `8` | `{TOFVal (samples), …}` or `{error}` | (static) time of flight between two adjacent ways; the meaning of 8000 and 8 is unknown. Never seen live: §12.6 |
| `StatusReport.getFreeSpace` | — | `df`-style text | (static) the stock app warns below 50 MB |

**One sweep, in order (live):** `running()` → `setPlayCh(ch)` → `run()` → `threadRunning()` until false →
`computeAndGetImpulsemodel(8, 16000)` → `getPlayCh()`. A `{error: "Stopped early"}` answer makes the stock app call
`ChirpRecorder.resetForceStopState` and compute again (static). A client should put a timeout on the poll (about
20 s) and allow 30 s and a 4 MB frame for the compute.

### 12.3 The impulse-model result (live)

`{"error":0, "mics":number[8][48000], "chirp":number[48000], "h":number[8][16000]}`, all JSON doubles.

| Field | Shape | Content |
|---|---|---|
| `error` | int | `0` on success |
| `chirp` | 48000 (1.000 s) | the stimulus, §12.4. Identical in every run |
| `mics[i]` | 8 × 48000 | the capture for **play channel i** (the row is the play channel, not a microphone input); only the row just played is non-zero. For −1 the data is in row 0, for −2 in row 1. Int32-scaled doubles whose ×3 values are whole numbers, so **the mean of 3 captures** (inferred, and it fits the 12 s thread). A large DC offset, about −0.18 FS |
| `h[i]` | 8 × 16000 (0.333 s) | impulse response for play channel i. The scale follows Master (peak 0.0038 at −50 dB, 0.0128 at −38, 0.0240 at −32). Peak at sample 143–145 (`getDefaultDelay`). **`h[0]` is the all-left response and `h[1]` the all-right** after `setPlayCh(-1/-2)`; rows keep earlier results until `zeroH` |

Whether `fir-measure` is in the playback path of a whole-side sweep is only weakly shown: the −1 response
correlates a little better with `h[2]` convolved with the loaded filter than with `h[2]` alone (0.45 against 0.42;
right 0.49 against 0.32), from one recording with a hand-held microphone **(inferred)**.

### 12.4 The sweep, its level, and harmonic distortion

- **The sweep's level is the Master volume.** The setup app has no level call at all; Master is set on :9001, and
  the impulse's amplitude follows it (§12.3). Entering setup mode drops Master to −98 dB (§3.6), so a client sets it.
- **The stimulus cannot be band-limited by an argument.** The only filtering available is whatever `fir-measure`
  holds on the output being played (§12.5).
- **The chirp** (bit-identical in 14 recorded periods): an exponential sine sweep from 20 Hz to 24 kHz in exactly
  one 1.000 s period, a unit sine at int32 full scale with no fade-in or fade-out. ln f is linear in t (fit: f1 =
  19.96 Hz, rate L = 0.1410 s; nominal L = 1/ln 1200). Its phase is not quite the textbook law (it drifts to
  −1.2 rad by 0.9 s, which matters only below about 100 Hz) and it is not a synchronised sweep (f1·L = 2.82), so a
  plain deconvolution leaves each harmonic's impulse with a constant phase rotation. The abrupt 20 Hz start leaves
  real energy below the band (−11.5 dB at 10 Hz relative to 30 Hz); above that the spectrum falls 3 dB per octave.
  The period wraps without a sample-level step.
- **Harmonic distortion can be read from it** (`measure.HarmonicDistortion`, served at
  `GET /api/measure/{id}/distortion`). Circular deconvolution puts harmonic k's impulse L·ln k before the
  fundamental: 97.75 ms for H2, 154.9 for H3, 195.5 for H4, 227.0 for H5. The analysis subtracts the fundamental
  (from 10 ms before its peak to 0.45 s after, re-convolved with the chirp), deconvolves the remainder by the k-th
  Chebyshev polynomial of the normalised chirp (faded out where k·f passes 20 kHz) so harmonic k lands compact at
  the fundamental's time, windows it (80 % of the gap to the next lower harmonic) and reads it at k·f against the
  fundamental at f, in 1/3 octave. The noise floor is the same window 0.5 s after the direct sound. On synthetic
  data it recovers H2 and H3 within 0.5 and 0.7 dB from 40 Hz to 5 kHz. Two pitfalls: a plain chirp deconvolution
  with windowing is 3–6 dB off below 200 Hz (the phase rotation's tail is cut), and subtracting the fundamental
  from only 2 ms before its peak leaves a woofer's onset behind, which reads as false H2 at 20–30 Hz.
- **What such sweeps resolve.** At Master −32 dB at 1 m or at a seat, the floor sits 48–65 dB under the fundamental:
  enough for a woofer's H2 and H3 below about 150 Hz (−43 to −54 dB seen), not for the midband distortion of a good
  speaker, where the reading is the floor and falls as the level rises. The DAC's, the amplifier's and the
  microphone chain's distortion are in the figure too.

### 12.5 FilterManager writes on :9000, and the blob format

**Float blob** (live, byte-exact): a JSON array of uint8 holding the bytes of a little-endian
`Float32Array [nCh, N, fs, ch0[0..N), ch1[0..N), …]`: a 12-byte header of three floats, then the taps. `[0,0,128,63]`
is 1.0 (nCh), `[0,0,128,69]` 4096.0, `[0,128,59,71]` 48000.0. Length 4·(3 + nCh·N) bytes. `internal/measure/blob.go`.

| RPC | Args | Result | Notes |
|---|---|---|---|
| `wipeFIRMeasure` | — | void | resets the measurement-path filter `fir-measure` |
| `saveFile2` | `"fir-measure"`, `JSON.stringify({hSm, hInv})`, `"2"` (a csv string of output channels) | void | puts a filter in the measurement path of those outputs: `hInv` is a blob 1×4096, `hSm` a blob of zeros. The stock app loads the chosen speaker correction this way before an in-room sweep. **The only file the gateway writes here**, and only in setup mode |
| `saveFile` | `"fir-measure.wav"`, base64 WAV, max | void | sent by the stock app before a driver sweep: §12.6. Not used by the gateway |
| `saveStereoFile` | name, `JSON.stringify(speakers)`, `JSON.stringify(xovers)` | `true` | the stock app's install of a two-speaker profile; schema below. Not used by the gateway, which installs through `importProfileData` (§4.3) so the upload checks apply |
| `saveFile2` | profile name, one speaker's data with its crossover profile, channels csv | | (static) the single-speaker install |
| `saveFile3` | `"<name>_bypass"`, `JSON.stringify({hInv: <crossover FIR>})`, channels csv, fs | | (static) the stock app's bypass: **the crossover without the correction** |
| `switchToFilter` | `"<name>.wav"` | `{res:true, msg, settled:true}` | |
| `saveMeasuredData` | name, JSON `{x, y:[…], profile, measurementChannels, xoverFreqs}` | `true` | the sidecar the stock UI overlays; `x` and `y[k]` are typed arrays serialised as objects `{"0":v0,…}`. For the single-driver stereo profile it carried `measurementChannels: [2]` and `xoverFreqs: []` |
| `applyCorrectionDeltasToLocalFIR` | profile, per-band delays in samples (0–1500) | `{res, msg}` | (static) edits a stored FIR in place. Not used by the gateway |

`saveStereoFile`'s `speakers[]` (one per side): `{data: {hInv, hInvMP, hSm, …}, title, speakerSide: 0|1, chs: [2]}`
with `hInv` a linear-phase 1×4096 blob (lobe at tap 239/240), `hInvMP` its minimum-phase form and `hSm` the
smoothed measured impulse (1×32768). `xovers[]`: `{data, title, profile: {title, tw, xf}}`, for a single-driver
speaker a plain 4096-element array holding a unit impulse and the title `singleChannel` (the speaker's own title
then carries the prefix `single`). Only this single-driver form has been seen live. The unit builds the 8-channel
WAV from these itself: `hInv` lands on the speaker's `chs` unchanged but for the one-sample alignment of §4.3, and
`hInvMP` is not used.

### 12.6 What the stock setup app does (static, with what the recording confirmed)

Kept here because a client that drives the measurement server itself must provide its own safeguards and must not
assume any it has not seen work.

- **Three steps.** Measure Drivers: one sweep per driver (§12.2); the correction filter is designed off the unit.
  Create a Crossover: choose or design a crossover (2–6 ways; transition frequencies 20 Hz–20 kHz; slopes of
  12–240 dB/octave, at most 96 below 180 Hz; linear phase or Linkwitz-Riley; stopband 90 dB; 4096 taps). The app
  can also write the crossover to `fir-measure` before a sweep, so that each driver is swept through its own
  band; that option is not shown in its pages (static).
  Create a System: sweep each whole side (`setPlayCh(-1/-2)`) with the corrections loaded into `fir-measure`, then
  install. **The installed profile is built only from the per-speaker corrections**; the whole-side sweeps feed the
  plot and the sidecar (live).
- **Its parameters:** gate ("truncation") 1–60 ms, boost 0–15 dB (default 3), cut 0–40 dB (default 20), a
  correction band from 20–1000 Hz up to 1 kHz–fs/2, smoothing 0–1. None is a setting on the unit: every change is a
  new filter, written and selected. **The gate sets the lowest frequency corrected**, 1/gate: a 3.2 ms gate, chosen
  to keep a 3.25 ms reflection out, corrected from 312.5 Hz up and left the bass alone (live).
- **Time of flight** between ways is meant to come from `computeTOFWithBandpassFilter` per adjacent pair around
  each crossover frequency, chained. In the app as recorded that path was not in use and the values sent were zeros
  (static).
- **Do not count on a protective filter before a driver sweep.** Before each single-driver sweep the app sends a
  `fir-measure.wav` meant to hold a high-pass for the channel being swept. The high-pass it asks for is at 20 Hz
  for every channel, and in the recording the call carried no filter data: `saveFile("fir-measure.wav", "", 1)`
  went out with every driver sweep (live), alongside the sweep rather than ahead of it. Whether the unit protects a
  tweeter by itself is unknown. A client must not rely on either, which is why the gateway never sweeps outputs 6
  and 7 (`docs/DESIGN.md`, Rules).
- **Its other guards:** a sweep is refused while one runs (`running()`); a single High driver cannot be made a
  system; an upload needs a bass or mid channel.
- **What a client should do itself:** wait for each filter write and check its result before selecting the
  profile; put a timeout on the poll for the sweep's end; ask for a bypass only once a profile is selected; take
  the unit's address as well as its host name.
- **Limits seen:** 4096 taps for corrections and crossovers; 48 kHz throughout.

**Still to verify live:** what `fir-measure` carries on outputs that `saveFile2`'s channel list does not name
(silence or pass-through). The profile writer leaves unlisted outputs silent (§4.3), so very likely silence. Read
it back with `FilterManager.getProfileFirWavWithManualDelays("fir-measure")` after a write; until then whole-side
sweeps are run only with explicit filter channels and nothing wired to the others.

## 13. Built-in streamer playback (live, 2026-11-10)

The DEQX's streaming input is a Volumio 3.912 (`variant: deqx`) at `deqx-gen-4.local:3000`.
`POST /api/v1/replaceAndPlay {"item":{"service":"webradio","type":"webradio","title":…,"uri":"http://<gateway>:7341/api/sweep.wav?…"}}`
→ `{"response":"success"}`; the streamer fetched the gateway's 24-bit WAV and played it (`getState`: `status play`,
`service webradio`, `seek` advancing). `GET /api/v1/commands/?cmd=stop` stops it. Playing this way replaces any
AirPlay session on the streamer. Tested with the DEQX on optical1, so nothing was audible.
