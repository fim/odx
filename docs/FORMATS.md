# Measurement and filter formats: what odx accepts, emits, and could

**Status.** Sections A to C are a catalogue (researched November 2026) and stay true whatever odx implements.
Section D is the plan drawn from it, and only part of it is built:

| Built | Where |
|---|---|
| Impulse WAV import, as a measurement or as a filter, any rate and bit depth, resampled to 48 kHz, mapped onto outputs | `internal/wavio`, `internal/resample`, `POST /api/import/measurement`, `POST /api/import/fir` (`odx import`) |
| REW / Equalizer APO / Peace / AutoEQ parametric text, peaking bands only (anything else is refused, not dropped) | `internal/rew`, `POST /api/peq/import` and `/api/peq/import/preview` |
| Measurements out as a REW-importable WAV; the PEQ out as REW text | `GET /api/measure/{id}/wav`, the EQ designer's export |
| Microphone calibration files (UMIK-1 and REW style) | `internal/miccal` |

Not built: rendering shelves and other IIR types into the FIR (B.0), FRD and other frequency-response text, ARTA
`.pir`, Convolver `.cfg` and raw coefficient files, CamillaDSP and miniDSP forms, the export bundle. Section D
describes them as proposals; the package and file names in D.3 are suggestions, not code that exists.

The aim is a catalogue of the formats that room-correction and speaker-measurement tools
produce, each mapped onto what the PRE-8 can actually hold. **Confidence** is marked per format. *Spec* means a
vendor document gives the layout. *Sample* means we read a real file. *Community* means forum posts or third-party
parsers only, so treat it as a hypothesis until we hold a real file.

## 0. What the unit can hold (our side, confirmed in the repo)

| Target | Shape | Limits | Code |
|---|---|---|---|
| Para EQ (IIR) | peaking bands only, `{Fc, dB, Q, channel L/R/ST}` | Fc 10–24000 Hz, ±24 dB, Q 0.1–30 | `internal/rew` (REW text → bands), `PUT /api/peq`, `POST /api/peq/import` |
| Profile FIR | one RIFF WAV: IEEE float32, **8 ch, 48 000 Hz**; ch 0/1 sub, 2/3 bass, 4/5 mid, 6/7 high (L/R) | ≤ 4096 taps, ≤ +12 dB at any frequency, 6/7 high-passed (≤ −30 dB to 200 Hz, ≤ −20 dB to 500 Hz; the edge can be raised with `tweeterProtectHz`) unless `fullRangeOnHighOutputs` states that 6/7 drive full-range speakers | `internal/fir` (Parse, Encode, Response, Check), API-MAP §4.3 |
| Channel delays | samples per output | 0–48000 | `POST /api/delay` |
| Measurement engine | log chirp on any output, mic capture, returns IRs | 48 kHz, 16 000-sample IRs (333 ms) | `internal/measure` (API-MAP §12), `/api/measure` |

Facts that shape every mapping below:
- **The system odx is tested on:** a passive stereo pair wired to the **bass outputs, ch 2/3**. A stereo
  correction FIR goes on ch 2/3. Ch 0/1, 4/5 and 6/7 stay pass-through or muted, and 6/7 keep a high-pass.
- **The PEQ is IIR, so it has no length limit.** It is the right tool for room modes below about 150 Hz (§C.3).
  The FIR is the right tool for crossovers, driver linearisation and broadband tilt.
- **Only peaking bands exist.** `internal/rew` refuses shelves, high-passes and low-passes rather than dropping them.
  The way to accept them is to render the *whole* IIR chain into an FIR and convolve it into the channel's FIR (§B.0).

---

## A. Measurement inputs (frequency and impulse responses)

### A.1 REW: `.mdat`, text export, IR WAV export (REW by John Mulcahy)
- **`.mdat`** is binary and **undocumented**. REW's help only says measurements are saved "in a binary format with
  the extension '.mdat'" ([REW File menu](https://www.roomeqwizard.com/help/help_en-GB/html/file.html)). A corrupt-file
  report shows a Java `StreamCorruptedException`, which points to Java object serialisation, and loading has broken
  between REW versions ([avnirvana](https://avnirvana.com/threads/cannot-load-recent-mdat-files.3729)). No open
  parser exists. **Verdict: do not parse.** We would chase REW's private class layout. Ask users for the text or WAV
  export instead.
- **"Export measurement as text"** (*Spec*): the data columns are frequency, SPL in dB, and phase in degrees (0.0 if
  the measurement has no phase). REW says it is ".FRD compatible". Comment and header lines start with `*` and carry
  the settings and notes. Resolution is either native (linear FFT bins, can exceed 1 MB, or 96 PPO log) or a custom
  log PPO. Smoothing is optional. The delimiter is selectable, and "use computer's number format" can switch the
  decimal point to a **comma** ([REW File menu](https://www.roomeqwizard.com/help/help_en-GB/html/file.html)).
  ```
  * Measurement: Right seat 1/6 oct
  * Smoothing: 1/6 octave
  * Freq(Hz) SPL(dB) Phase(degrees)
  20.000, 71.402, -112.50
  20.145, 71.650, -115.03
  ```
- **"Export impulse response as WAV"** (*Spec*): 16/24/32-bit PCM or **32-bit float** (recommended); mono or stereo;
  any sample rate (windowed-sinc resampled). Content can be the measured IR, the IR with EQ applied, or the
  **minimum-phase** version. Normalisation to 0 dBFS is optional. The IR window can be applied, and t=0 can sit at a
  chosen sample, otherwise **the peak is placed 1 s after the start** (same page). Mic and soundcard calibration are
  *not* baked into an IR export ([avnirvana](https://www.avnirvana.com/threads/export-impulse-response-as-wav-seems-inaccurate.1844/post-16824)).
- **Mapping:** a text export goes to target/analysis views and PEQ derivation (freq/dB is enough). An IR WAV is a
  full-fidelity measurement we can window and analyse exactly like our own 16 000-sample IRs.
- **Gotchas:** the 1 s pre-delay means a 48 kHz IR is ≥ 48 000 samples, so find the peak and don't assume t=0.
  Normalised exports lose absolute level and inter-driver level. A comma decimal plus a comma delimiter makes the
  file ambiguous, so reject it and say why.

### A.2 FRD / ZMA (speaker-design lingua franca: VituixCAD, XSim, PCD, LspCAD, ARTA, OmniMic)
- **FRD** (*Spec*, ARTA manual): ASCII, an optional `*` comment, then `freq  dB  [phase°]` per line
  ([ARTA manual §target curves](https://artalabs.hr/download/ARTA-user-manual.pdf)). REW's import rules are the
  practical superset. Only lines that start with a number count. Delimiters are comma, tab, space or semicolon.
  Frequency must rise. There must be ≥ 5 points ([REW import](https://www.roomeqwizard.com/help/help/html/dataimport.html)).
- **ZMA**: the same three columns, but the magnitude is **ohms**. REW always treats a `.zma` as impedance (same page).
- Example: `* Woofer 1m on-axis` / `100 86.2 -45.1` / `105 86.4 -47.0`.
- **Mapping:** FRD → frequency-response view, target-curve input, PEQ auto-fit. ZMA → informational only (passive
  crossover design), never something we upload.
- **Gotchas:** phase is often missing or meaningless (minimum-phase computed or zeroed). Some FRDs are
  "excess-phase removed", which breaks driver summation. Units are implicit (dB SPL vs dBV vs dBFS).

### A.3 ARTA `.pir` (ARTA by Ivo Mateljan): binary, fully specified
*Spec*, from the [ARTA manual §4.6.1](https://artalabs.hr/download/ARTA-user-manual.pdf). Little-endian (Win32):

| Offset | Type | Field |
|---|---|---|
| 0 | char[4] | `"PIR\0"` |
| 4 | uint32 | version (≥ 0x0100) |
| 8 | int32 | infosize (bytes of trailing text) |
| 12, 16 | int32 ×2 | reserved (0) |
| 20 | float32 | fskHz (sample rate, kHz) |
| 24 | int32 | samplerate (Hz) |
| 28 | int32 | length (samples) |
| 32 | int32 | inputdevice (0 voltage, 1 mic, 2 accelerometer) |
| 36 | float32 | devicesens (V/V or V/Pa) |
| 40 | int32 | measurement_type (0 recorded signal, 1 IR single-channel, 2 IR dual-channel) |
| 44–64 | int32 ×4, then float32 ×2 | avgtype, numavg, bfiltered, gentype, peakleft, peakright |
| 68 | int32 | gensubtype |
| 72, 76 | int32 ×2 | cursorpos, markerpos (v ≥ 0x0101; earlier versions: two float reserved) |
| 80 | float32[length] | the impulse response |
| 80+4·length | char[infosize] | user text |

- **Mapping:** an IR measurement (accept only `measurement_type` 1/2). Resample to 48 kHz if needed.
- **Gotchas:** ARTA stores the IR **without mic calibration** ([diyaudio](https://www.diyaudio.com/community/goto/post?id=5956118)).
  Dual-channel IRs are referenced to the loopback, so their absolute delay is meaningful. Trivial to *write* too (§D.2).
  ARTA also exports ASCII IRs (`time_s amplitude` pairs) and MLSSA ASCII (manual §4.6).

### A.4 HOLMImpulse (Ask Holm, free)
*Community.* It exports the IR as WAV (32-bit float reported working) or as text in double precision, and the
frequency response as text with frequency, amplitude and phase (PSpice-compatible)
([changelog](https://www.softpedia.com/progChangelog/HOLMImpulse-Changelog-129560.html),
[diyaudio thread](https://diyaudio.com/community/threads/holmimpulse-measuring-frequency-impulse-response.144984/page-4)).
**Mapping:** WAV → generic IR (A.10). Text → FRD-like parser. Abandonware, so low priority.

### A.5 Smaart (Rational Acoustics), ASCII export
*Partial spec.* Right-click a trace, then "Export to ASCII". The columns are **Frequency, Magnitude, Phase,
Coherence**. The export is the trace *as displayed* (smoothing and banding baked in), and squared coherence is
display-only, so it is not exported ([RA target curves](https://support.rationalacoustics.com/support/solutions/articles/150000165955-how-to-create-and-import-target-curve-files),
[RA v7→v8 traces](https://support.rationalacoustics.com/support/solutions/articles/150000094512-can-i-transfer-a-captured-trace-from-v7-v7-di-into-v8-di-v2-)).
Older SIA Smaart files used `;` header lines, then `Frequency (Hz) Magnitude (dB) Phase (degrees)`
([RAM LMS244 manual p.17](https://www.manualslib.com/manual/918417/Ram-Lms-244.html?page=17)). The delimiter is tab.
- **Mapping:** a transfer-function FR (the magnitude is *relative*, not SPL). Use the coherence column, when present,
  to down-weight unreliable bins in PEQ fitting.
- **Gotchas:** live-sound tool with a header block of variable length. Parse "first numeric line onward", as REW does.

### A.6 Klippel (dB-Lab via dB extract) and Audiomatica CLIO
- **Klippel:** dB extract writes every 2D curve to its own text file ([Klippel dB extract](https://klippel.de/manuals/tools/dbextract/dbextract.html)).
  One real sample shows a header (`CurveFormat = 5;`, `SourceDesc …`), a unit line, then rows inside `Curve = [ … ];`
  (*Community*, [diyaudio](https://www.diyaudio.com/community/goto/post?id=5563673)).
- **CLIO:** the text header reads like `Freq [Hz]  dBSPL  Phase [Deg]`, and the body is plain delimited frequency,
  magnitude and phase (*Community*, same thread). Native files are binary ([Audiomatica appnote 027](https://www.audiomatica.com/wp/wp-content/uploads/Appnote_027.pdf)).
- **Mapping:** FR → FRD path. Strip the brackets and `;` rows. Pro-lab data, rare for our users.

### A.7 Dayton OmniMic
*Partial spec.* It saves frequency-response curves as **FRD** through File → Save
([OmniMic help](https://libinst.com/OMforDayton/OnlineHelpDemo/hs40.htm)). An IR export exists, but its format is
undocumented ([diyaudio](https://www.diyaudio.com/community/threads/hypex-dsp-design-software-and-data-files.284646)).
**Mapping:** the FRD path covers it.

### A.8 Sonarworks SoundID Reference
**Closed.** Profile export exists only to partner hardware (e.g. Merging Anubis) and needs a full licence
([Merging FAQ](https://merging.atlassian.net/wiki/spaces/PUBLICDOC/pages/4820015/Sonarworks+SoundID+Reference+FAQ.)).
There is no measurement or filter export to open formats. **Do not support.**

### A.9 Mic calibration files (UMIK-1/2, EMM-6, ECM8000 cal)
These are not measurements, but every user with a USB mic has one. The first line is
`"Sens Factor =-x.xxxdB, SERNO: …"`, followed by log-spaced `freq dB` rows. Separate 0° and 90° files exist, and the
Sens Factor only matters for SPL ([miniDSP forum](https://www.minidsp.com/community/threads/umik-1-calibration-meaning.18595/latest),
[avnirvana](https://www.avnirvana.com/threads/new-umik-1-calibration-files.9308/)). Relevant only if we ever accept
user IRs captured with a third-party mic and want to apply the cal. The FRD parser plus header sniffing covers it.

### A.10 Generic impulse WAV (the universal currency)
REW, ARTA, HOLMImpulse, Acourate, Audiolense, rePhase and REW's filter export all emit it. What REW accepts on
import is a sensible bar for us: mono/stereo/multichannel WAV/AIFF; 16/24/32 PCM, **32/64 float**; the channel is
chosen on load ([REW File menu](https://www.roomeqwizard.com/help/help_en-GB/html/file.html)).
- **Mapping:** a *measurement* IR → analysis and PEQ fitting. A *filter* IR → FIR channel (B.6).
  **The two must be explicit modes in the UI**, because a file cannot tell you which it is.
- **Gotchas:** `internal/fir.Parse` reads only the unit's own profile files (32-bit float, or its 32-bit integer
  form). Imports go through `internal/wavio`, which decodes 16, 24 and 32-bit PCM and 32 and 64-bit float, plain
  or `WAVE_FORMAT_EXTENSIBLE`. Watch for 1 s pre-delay, normalisation, and non-48 k rates.

---

## B. Filter outputs we could import

### B.0 The enabling idea: render IIR into the FIR
Anything biquad-shaped (shelves, high-pass/low-pass, all-pass, notch, or the full REW/APO/AutoEQ vocabulary)
can be evaluated at 48 kHz, turned into an impulse response, and **convolved into the chosen channels' existing
FIR**, followed by a `fir.Check`. The tap cost of the result is `len(crossover) + len(rendered IIR) − 1 ≤ 4096`.
Keep **pure peaking sets on the PEQ** (no taps used, editable afterwards). Render to the FIR only when the file
contains types the PEQ lacks, and tell the user it became part of the profile.

### B.1 REW "Export filter settings as text" (already supported)
*Spec* plus our own fixtures. The file has a header (`Filter Settings file`, version, date, notes, equaliser,
measurement, target level), then `Filter N: ON PK Fc … Hz Gain … dB Q …` lines, with `None` for unused slots
([REW File menu](https://www.roomeqwizard.com/help/help_en-GB/html/file.html)). REW **cannot reload** its own text
(`.req` is the binary round-trip). Equaliser presets other than Generic may write BW instead of Q. Shelves and
high-passes are currently refused; B.0 lifts that. A miniDSP-preset export writes biquads (B.4).

### B.2 Equalizer APO `config.txt` (Windows' de facto EQ syntax, also Peace and AutoEQ output)
*Spec* ([APO configuration reference](https://sourceforge.net/p/equalizerapo/wiki/Configuration%20reference/)):
- `Preamp: -6.5 dB` (several on one channel sum).
- `Filter: ON PK Fc 50 Hz Gain -10 dB Q 2.5`. The `N` after `Filter` is optional. **BW form:** `… BW Oct 0.167`.
  Types: `PK`/`PEQ`/`Modal`, `LP`/`LPQ`, `HP`/`HPQ`, `BP`, `NO`, `AP`, `LS`/`HS` (with optional Q),
  `LSC`/`HSC x dB` (slope), `LS 6dB`/`LS 12dB`/`HS 6dB`/`HS 12dB`.
- `Channel: L R` (or numbers or `all`) scopes the lines that follow. → map to our `channel` L/R/ST.
- `GraphicEQ: 25 6; 40 4.5; 63 3; …`: freq/gain pairs, linearly interpolated on a log-frequency axis and flat
  outside the range.
- `Convolution: file.wav`: any libsndfile file, whose rate **must equal the device rate**. Multichannel files map
  round-robin onto the selected channels. → B.6 path.
- `Include: other.txt`: refuse it (we don't follow paths), or accept a zip.
- **Mapping:** PK → PEQ. Everything else → B.0. GraphicEQ → design a minimum-phase FIR to the interpolated curve
  (B.0 again), or fit PK bands to it. BW Oct → Q via `Q = √(2^BW)/(2^BW − 1)`.
- **Gotchas:** our `rew` regex requires `Filter N:`, so APO's numberless `Filter:` and `BW Oct` need widening.
  Positive Preamp is legal in APO, but we apply it as a trim only after the +12 dB check.

### B.3 AutoEQ (Jaakko Pasanen; autoeq.app): headphone-oriented but widely copied
*Sample* (read from the repo's results). There are three text outputs, all APO syntax:
- `… ParametricEQ.txt`: `Preamp: -6.1 dB`, then about 10 × `Filter n: ON PK|LSC|HSC Fc … Hz Gain … dB Q …`,
  usually with an LSC at ~105 Hz and an HSC at 10 kHz.
- `… FixedBandEQ.txt`: 10 PK bands at 31, 62, 125 … 16000 Hz with **Q 1.41**, plus a Preamp.
- `… GraphicEQ.txt`: one `GraphicEQ:` line of 127 log-spaced points from 20 Hz.
- It also writes convolution WAVs (`--convolution-eq --fs=44100,48000 --bit-depth=32`)
  ([AutoEQ README](https://github.com/jaakkopasanen/AutoEq)). Measurement CSVs use `frequency,raw` headers.
- **Mapping:** identical to B.2 (one parser). FixedBand fits the PEQ directly. ParametricEQ needs B.0 for LSC/HSC.
  **Relevance:** low for loudspeakers. It is a format we get for free once B.2 exists.

### B.4 miniDSP biquad text (and REW exports for miniDSP)
*Community* ([minidsp-rs parser](https://docs.rs/crate/minidsp/latest/source/src/formats/rew.rs),
[miniDSP forum](https://www.minidsp.com/community/threads/biquad-formatting-how-to-minidsp-2x4.18980/latest)):
```
biquad1,
b0=0.99919,
b1=-1.99733,
b2=0.99818,
a1=1.99733,
a2=-0.99738
```
- **Sign convention:** miniDSP's a1/a2 are **negated** relative to the textbook `a0=1` denominator.
- The coefficients are only valid at the **design rate**, which the file does not state (96 kHz for 2x4 HD; others
  vary).
- **Mapping:** compute each biquad's response at its declared rate, then either fit PK bands or render to an FIR (B.0).
  It cannot go to the PEQ directly (we hold Fc/dB/Q, not coefficients). The user must state the rate.
- **Gotchas:** "8 slots per channel, pass-throughs as b0=1" padding; 4x8 vs ADC field-order differences. Medium
  value: miniDSP owners are many, but REW can give them PK text instead.

### B.5 CamillaDSP YAML (Henrik Enquist; RPi/Linux DSP)
*Spec* ([CamillaDSP README](https://github.com/HEnquist/camilladsp/blob/master/README.md)):
- `type: Biquad` with `parameters.type`: `Peaking {freq, gain, q | bandwidth}`, `Highshelf/Lowshelf {freq, gain,
  slope | q}`, `Highpass/Lowpass {freq, q}`, `Free {a1, a2, b0, b1, b2}`, and others. `BiquadCombo` covers
  `LinkwitzRileyHighpass {freq, order}`, Butterworth and similar.
- `type: Conv` with `parameters.type`: `Wav {filename, channel}` (the WAV's **sample rate is ignored**), or
  `Raw {filename, format: TEXT|S16_LE|S24_3_LE|S24_4_RJ_LE|S24_4_LJ_LE|S32_LE|F32_LE|F64_LE, skip_bytes_lines,
  read_bytes_lines}` (single channel only), or `Values [..]`. `$samplerate$` and `$channels$` in a filename expand
  from the config.
- `pipeline` maps filters to channels. `mixers` can split 2 → N, so a CamillaDSP active crossover config is a
  readable description of a multi-way system.
- **Mapping:** biquads → PEQ / B.0. Conv → FIR channel. The mixer gives the way-to-output mapping (our 8 outputs).
  `Free` biquads need the config's `samplerate`.
- **Gotchas:** this is a full YAML graph. Support only filters plus a simple pipeline, and refuse anything with
  `mixers` we can't map. File references need a zip upload.

### B.6 rePhase (Thomas Drugeon; free FIR designer for crossovers and phase linearisation)
*Community* (no official list of export options was found). Impulse settings choose the rate and taps. Output can
be mono or stereo **IEEE float WAV** (32 and 64 bit), raw `.bin` (32-bit IEEE) and `.dbl` (64-bit IEEE, added for
BruteFIR), and text/CSV of 64-bit values. Centering is selectable (incl. "middle"+"float" fractional-sample
centring), and so is the window (Hann, Blackman, …). Clipping causes an automatic level reduction with a warning
([diyaudio 1.1.0](https://www.diyaudio.com/community/goto/post?id=4869909),
[diyaudio](https://www.diyaudio.com/community/goto/post?id=5936180)). CamillaDSP documents `.dbl` = F64_LE
([README](https://github.com/HEnquist/camilladsp/blob/master/README.md)).
- **Mapping:** this is *the* tool for a future active system. It designs one FIR per way, which goes straight onto
  ch 0–7. Linear-phase centred output fits our profile model (the factory profile is linear-phase, centred at 512).
- **Gotchas:** raw `.bin`/`.dbl`/`.txt` carry **no rate and no channel count**, so the user must state the rate.
  The auto level reduction changes the relative levels between ways, so ask for the gain to be re-applied or the
  files normalised together. Taps can exceed 4096 (e.g. 16k defaults), so refuse rather than truncate (§C.2).

### B.7 Acourate (Uli Brüggemann) and Audiolense (Juice HiFi)
- **Acourate:** *Community.* Crossover and correction filters default to **`.dbl`** (64-bit raw mono), with WAV
  optional. Names encode the role, channel and rate, e.g. `Cor1L44.dbl`, `Cor1BC44.dbl`
  ([JRiver forum](https://yabb.jriver.com/interact/index.php/topic,68828.msg491288.html)). It produces per-rate sets
  (44/48/88/96/176/192) and often a convolver `.cfg` (B.8).
- **Audiolense:** *Community.* It writes WAV filter sets plus `.cfg` files per rate, including Roon zips. Filter
  length stays the same across rates, so 192 kHz sets get very long. Exports at non-native rates have been buggy
  ([avnirvana](https://avnirvana.com/posts/106566)).
- **Mapping:** take the **48 kHz** set (Cor…48). Map its correction or crossover channels onto outputs through the
  `.cfg` (B.8). Both tools can design true multi-way crossover-plus-correction sets.
- **Gotchas:** their filters are typically 32k–65k taps at 48 kHz (long low-frequency correction). **They will not
  fit in 4096.** Ask the user to export short filters, or split: low-frequency correction → PEQ fit, rest → FIR.

### B.8 Convolver `.cfg` (shared by Roon, JRiver, Acourate, Audiolense; from the old "Convolver" project)
*Spec* ([Convolver config](https://convolver.sourceforge.net/config.html)):
```
48000 2 2 0          ← filter rate, inputs, outputs, hex output mask (0 = default)
0 0 0 0              ← input delays ms … then output delays ms
Cor1S48.wav          ← path 1: file
0                    ←         channel within file
0.0                  ←         inputs as <ch>.<weight>  (weight 0 = unity; "0.0" = ch0 at 1.0)
0.0                  ←         outputs as <ch>.<weight>
Cor1S48.wav
1
1.0
1.0
```
- `<ch>.<weight>` is not a decimal number. Negative weights invert. Outputs with no path get silence.
- **Roon:** zip the directory with one `.cfg` per rate/layout. Paths must be relative. A cfg that lists other cfgs
  is unsupported. IRs can be `.wav/.flac/.aiff/.m4a(ALAC)/.pcm(f32)/.dbl(f64)`. Roon resamples when no rate matches
  ([Roon convolution](https://help.roonlabs.com/portal/en/kb/articles/dsp-engine-convolution)).
- **JRiver:** the same cfg. Auto rate selection is by filename (`Name2.0_48`)
  ([JRiver forum](https://yabb.jriver.com/interact/index.php/topic,98639.0.html)).
- **Mapping:** this is the best *routing* description in the industry. Its output channels map onto our 8 outputs.
  A 2-in/2-out stereo correction goes to ch 2/3 (today) or is convolved into every way per side (active). A
  2-in/8-out set maps 1:1 if the user tells us the order of the ways.
- **Gotchas:** pick the 48000 header. Combining several paths into one output means summing filters, which we can
  do offline. Input and output delays → our `firDelays`/channel delays. Unit = ms, so convert to samples at 48k.

### B.9 BruteFIR, HQPlayer, JRiver (convolution hosts, not designers)
- **BruteFIR:** `coeff "name" { filename: "…"; format: "text" | "FLOAT_LE" | "FLOAT64_LE" | "S16_LE" …;
  attenuation: dB; blocks: n; skip: bytes; }`. Text is one value per line. `filter_length: N,P` = N×P taps
  ([BruteFIR docs](https://torger.se/anders/brutefir.html)). A config is a readable routing map, and its coefficient
  files are raw (B.6 rules).
- **HQPlayer:** mono WAV per channel, entered in the Matrix pipeline. The author recommends designing at
  352.8/384 kHz with 64-bit float, and HQPlayer rescales to the source rate
  ([HQPlayer manual](https://sonore.us/HQPlayer-manual.pdf),
  [audiophilestyle](https://audiophilestyle.com/forums/topic/19715-hq-player/page/362/)). **Gotcha:** users will
  hand us 384 kHz filters, which need decimation by 8 (§C.1). Their taps shrink by 8, so a 32k-tap 384 kHz filter
  becomes a 4k-tap 48 kHz one, which is a nice fit.
- **JRiver:** the `.cfg` above, or a single WAV.

### B.10 Closed systems (no usable export)
| System | Status |
|---|---|
| **Dirac Live** | Mixed-phase, proprietary structure. No FIR/WAV export; filters are stored in device slots ([miniDSP](https://www.minidsp.com/applications/digital-room-correction/dirac-live-vs-rew), [Denon](https://manuals.denon.com/DiracLiveRC/ALL/EN/GFNFSYzosngwdk.php)). The only route is to *record* the processor's impulse through a loopback ([Roon community](https://community.roonlabs.com/t/roon-dirac-integration-again/20433?page=8)), and that file is then a generic IR (A.10). |
| **Anthem ARC Genesis** | Proprietary. The only export is a **PDF report** of settings and curves ([press release](https://hometheaterhifi.com/press-releases/anthem-launches-arc-genesis-the-next-generation-of-anthems-critically-acclaimed-room-correction-software/)). |
| **Trinnov** | No public filter export found ([avnirvana](https://www.avnirvana.com/threads/export-import-and-compare.5317/latest) is the closest thread). Treat as closed. |
| **Sonarworks** | Partner-hardware export only (A.8). |
| **Wavelet (Android), Poweramp** | Consumers of AutoEQ `GraphicEQ` files, not producers ([XDA](https://www.xda-developers.com/wavelet-latest-update-more-features-headphones-sound-better/)). Nothing to import from them. |
| **Apple (AirPods/Headphone Accommodations)** | No file format. |
| **DEQX's own calibration** | The filters live on the unit as a profile, which odx exports: the profile JSON/WAV (API-MAP §4.3). |

---

## C. Getting foreign FIRs onto a 48 kHz, 4096-tap, 8-output unit

### C.1 Resampling a FIR to 48 kHz
- **Preferred:** don't. Every designer we found can export at 48 kHz (REW, rePhase, Acourate, Audiolense, AutoEQ).
  Ask for 48 kHz first and resample only as a fallback.
- **When we must:** use a band-limited (windowed-sinc / polyphase) resampler. REW uses windowed sinc for its own
  exports ([REW File menu](https://www.roomeqwizard.com/help/help_en-GB/html/file.html)).
  - 96 → 48 and 192/384 → 48 are integer decimation: anti-alias low-pass at about 0.45·48 kHz, then keep every Mth
    sample.
  - 44.1 → 48 is a rational ratio of **160/147**: polyphase, or a direct sinc evaluation at the new instants (this
    is cheap for ≤ 65k taps, offline).
  - **Scale the coefficients by `fs_old / fs_new`.** DC gain is Σh, so halving the sample count halves it. A 96 → 48
    conversion without ×2 loses 6 dB. Check with `fir.MagnitudeDB` against the source's response at 1 kHz.
  - Content above 24 kHz is discarded, and that is fine. Content designed between 20 and 22.05 kHz at 44.1 is
    preserved.
  - A linear-phase filter stays linear-phase only if the centre maps exactly. 44.1 → 48 puts the centre on a
    fractional sample, so resample the *centred* window symmetrically, or re-centre to an integer tap and accept a
    sub-sample delay. Apply the same treatment to every channel so their relative timing survives.
- **Better alternative for minimum-phase or correction filters:** take the source's magnitude response (FFT),
  interpolate it onto a 48 kHz grid, and **re-design** at 48 kHz (min-phase via cepstrum, or linear phase via
  windowed IFFT). This avoids resampling artefacts and lets us design to the tap budget directly.

### C.2 Tap budget: 4096 taps at 48 kHz = 85.3 ms
- Bin spacing is fs/N = **11.7 Hz**. After windowing, the usable resolution is about 2–4 bins, so **~25–50 Hz**
  absolute.
- A correction feature of relative width w (as a fraction of f) is resolvable when `w·f ≳ 35 Hz`:
  - 1-octave or wider (tilt, shelf, baffle step, w ≈ 0.7): down to **~50 Hz**
  - 1/3-octave (w ≈ 0.23): down to **~150 Hz**
  - 1/6-octave (w ≈ 0.12): down to **~300 Hz**
- **Linear phase halves it.** The centred peak leaves 42.7 ms either side, and latency is **42.7 ms** (2048
  samples). This is fine for music, and borderline for video lip-sync without compensation.
- **Conclusion:** narrow room modes (e.g. 30–90 Hz, Q 4–6, +15 dB) belong on the **PEQ** (IIR, minimum-phase, zero
  taps). The FIR budget goes to the crossover, driver and phase linearisation, and to broadband shaping above
  ~100 Hz. That is the same split DEQX itself uses (Para EQ for room, FIR for speaker).
- **Over budget:** refuse with the number. Don't silently truncate. Offer either (a) re-export shorter, or
  (b) "fit": derive PK bands below ~150 Hz from the filter's response, then re-design the remainder as a 4096-tap
  min-phase FIR at 48 kHz. The DEQX's own crossovers use N=4096 (`fir.DefaultRules`), and the factory profile uses
  1025.

### C.3 Minimum vs linear phase
- **Room correction (below ~300 Hz):** minimum phase. Modes are minimum-phase in a region, so min-phase EQ cancels
  them without pre-ringing. **This is exactly what PEQ biquads are.**
- **Crossovers:** linear-phase crossovers (DEQX-style, rePhase-style) sum flat in phase. Every way of a speaker must
  then carry the **same bulk delay** (same centre tap), or the summation breaks.
- **Mixing them:** convolving a min-phase correction into a linear-phase crossover channel is fine. Apply it
  identically to every way of one side, and the result length is N1+N2−1, which must be ≤ 4096.
- **Pre-ringing:** linear-phase filters with steep low-frequency slopes ring *before* the transient (audible
  below ~100–200 Hz). That is another reason to keep low-frequency work in IIR.

### C.4 Stereo vs per-driver multichannel sets → 8 outputs
| Source set | Today (passive pair on outputs 2 and 3) | Future active (sub/bass/mid/high × L/R) |
|---|---|---|
| Stereo correction (1 IR per side; REW, AutoEQ, Acourate "Cor") | L → ch 2, R → ch 3, other channels unchanged | convolve the L IR into ch 0/2/4/6 and the R IR into ch 1/3/5/7 (each way's crossover × side correction) |
| Per-way crossover set (rePhase, Acourate XO, CamillaDSP Conv per channel) | n/a (passive) | 1:1 onto sub/bass/mid/high per side; user confirms the order |
| Crossover + correction combined (Audiolense, Acourate "2-in/8-out" `.cfg`) | n/a | `.cfg` output index → our channel; inputs must be L/R only |
| Mono IR | apply to both sides | apply to every way, then let the per-way crossovers do the rest |
- **Always enforce:** ch 6/7 high-pass unless the user states 6/7 drive full-range speakers (`fullRangeOnHighOutputs`), ≤ +12 dB, equal taps per
  channel, 48 kHz. The `.cfg`/YAML delays go to `firDelays`/channel delays in samples at 48 kHz.

---

## D. Recommendation

### D.1 The six worth implementing, in order (see Status for which are built)
| # | Format | Dir | Effort | Why |
|---|---|---|---|---|
| 1 | **Generic impulse WAV import** (PCM16/24/32, float32/64, mono/stereo/multi, any rate → 48k), with an explicit *measurement* vs *filter* mode, plus the stereo-correction → ch 2/3 mapping | in | **M** | Universal currency. Covers REW IR and filter exports, rePhase WAV, AutoEQ conv, Acourate/Audiolense WAV, HOLMImpulse, and Dirac recordings. Needs a wider `fir.Parse`, a resampler (C.1) and the channel mapper (C.4). |
| 2 | **Equalizer APO text** (superset of REW and AutoEQ): `Filter:` with PK/LS/HS/LSC/HSC/HP/LP/AP/NO/BP, `BW Oct`, `Preamp`, `Channel`, `GraphicEQ` | in | **M** | One parser covers REW (all equaliser presets), APO/Peace, and all three AutoEQ files. PK goes to the PEQ. The rest are rendered into the FIR (B.0), which removes today's "shelves refused" wall. |
| 3 | **Measurement export: REW-importable IR WAV + FRD text** from our captures (§D.2) | out | **S** | Lets users analyse DEQX captures in REW, VituixCAD, ARTA or rePhase today, which is the honest path to better corrections. |
| 4 | **FRD / REW-text / Smaart / CLIO frequency-response import** (first numeric line onward, freq/dB/[phase]/[coherence], auto delimiter, `.zma` = impedance) | in | **S** | One forgiving parser for every FR text in the industry. Feeds overlays, target curves and PEQ auto-fit. |
| 5 | **Convolver `.cfg` + zip** (Roon/JRiver/Acourate/Audiolense) and **raw `.dbl`/`.pcm`/`.bin`/text coefficient files** with a user-declared rate | in | **M** | The routing layer for multi-way sets, and the native output of Acourate, Audiolense and rePhase. It is what makes the *active* future work, and it also needs #1. |
| 6 | **ARTA `.pir`** read and write | in/out | **S** | Fully specified 80-byte header. It is the main speaker-DIY measurement format (VituixCAD workflows), so write support costs about 30 lines. |

Not in the top 6: CamillaDSP YAML (M–L, niche, and the Conv part is already covered by #1/#5); miniDSP biquads
(M, needs a stated design rate, and REW gives these users PK text anyway); REW `.mdat` (undocumented, don't);
Dirac, ARC, Trinnov and Sonarworks (closed).

### D.2 What we should EXPORT
1. **Our measurement IRs as WAV:** mono or stereo, **float32, 48 kHz**, the full 16 000 samples, **not normalised**
   (keep absolute level and L/R ratio). Put a `LIST/INFO` comment with channel, output, mic distance and date. REW
   pads anything under 1 s with zeros, which is harmless ([REW import](https://www.roomeqwizard.com/help/help/html/dataimport.html)).
   Keep t=0 at sample 0 with the loopback-referenced delay intact, so REW's "IR start" timing is meaningful. Also
   offer one multichannel file per session (one channel per measured output).
2. **Frequency response as FRD/REW text:** `freq dB phase` at 96 PPO log, dot decimal, space-delimited, `*` header
   with source and smoothing. VituixCAD, XSim, ARTA, REW and Smaart (with a header tweak) all read it.
3. **ARTA `.pir`:** same IR, header per §A.3 (`measurement_type` 2 if loopback-referenced, `inputdevice` 1).
4. **Our profile FIR in neutral forms:** the 8-channel 48 kHz float WAV (we have it), plus a Convolver `.cfg` naming
   the outputs, so it opens in Roon or JRiver for comparison. The PEQ goes out as APO/REW text (`Filter n: ON PK …`,
   `Channel: L`), which re-imports through #2.
5. **REW-ready bundle:** a zip with IR WAVs, FRD, the PEQ text and a README naming each file, so it can be dragged
   straight into REW.

### D.3 Implementation notes
- New parsers (FRD, `.pir`, `.cfg`) belong beside `internal/rew` and `internal/wavio`, one package per family.
- `internal/resample` has the resampler and `internal/dsp` the primitives, convolution and cepstral minimum phase
  among them; still to add there: biquad → IR rendering (RBJ cookbook, matching APO and REW definitions).
  All of it is offline and pure Go, and testable against REW-exported
  fixtures. Fixture plan: export each format from REW, rePhase and AutoEQ once, check the files in, and assert
  response parity within 0.1 dB.
- Every import path ends in the same place: `fir.Check`, then a response preview, then a named new profile. The
  current profile is never overwritten (matching the existing import flow).
