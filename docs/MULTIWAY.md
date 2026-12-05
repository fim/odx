# Multi-way speakers, subwoofers and bass management: scope

**This document is a proposal.** Apart from phase 0 (section 1.4), nothing it describes is built, and nothing in it
should be read as support for multi-way speakers.

Written 2026-11-14, before any of it was built; phase 0 (section 1.4) has landed since. Today odx is built and
tested for one case only: a passive stereo pair, one DEQX output per side (outputs 2 and 3).
The PRE-8 was made for more than that: active two-, three- and four-way speakers across its eight outputs,
subwoofers, and the crossovers between them. This document says what the code does with such a system today, what
would have to be built, what has to be learnt from the unit first, and how a driver gets damaged along the way if the
work is careless.

Three things decide the order of the work:

- **The filter layer can be scoped now.** A profile is one FIR per output in an 8-channel file whose format is known
  byte for byte (`docs/API-MAP.md` §4.3). Designing eight filters instead of two is ordinary DSP.
- **How the unit and DEQX's own app represent a multi-way speaker is not known.** Only a single-driver-per-side
  calibration has been recorded so far (`docs/API-MAP.md` §12). Section 7 lists what must be recorded first, and how.
- **Validation needs real drivers.** Everything up to a designed profile can be built and tested against simulated
  drivers. Whether the acoustic sum is right, and whether the protection rules hold on a real unit, cannot.

Where this document says something exists, it gives the file. Where it says "not known", nothing in the code or
the docs answers the question, and no guess is offered in its place.

Outputs are numbered 0–7 as the unit's FIR file orders them: 0/1 sub L/R, 2/3 bass (or "main") L/R, 4/5 mid L/R,
6/7 high L/R, the same as the mixer's `Gain 0..7` (`docs/API-MAP.md` §3.2 and §4.3, `fir.ChannelNames` in `internal/fir/fir.go`).

## 1. What exists today

### 1.1 What already handles a multi-way profile

- **Reading and writing the file.** `internal/fir` parses and writes all eight channels, float or the
  int32-with-`maxCoeff` form the unit stores for profiles made by DEQX's setup app (`ParseScaled`, `EncodePCM32`).
  Nothing in it assumes how many channels are in use.
- **Export, import, select, bypass, rename, delete** of any profile the unit holds (`internal/unit/profile.go`;
  `Profiles`, `SelectProfile`, `DuplicateProfile`, `RenameProfile`, `DeleteProfile` in `internal/unit/client.go`). A
  stock multi-way profile made in DEQX's app can be selected and exported as it is.
- **Which outputs a profile drives.** `GET /api/profile/outputs` lists the channels that are not silent
  (`getProfileOutputs`, `internal/gateway/profileoutputs.go`); Library › Sound & unit shows it per profile
  (`docs/DESIGN.md`, "Web UI").
- **Per-output state outside the FIR.** Trim (±12 dB), mute and polarity per output (`SetTrim`, `SetTrimMute`,
  `SetTrimInvert` in `unit/client.go`; `Trim` in `unit/state.go`) and a delay per output, 0–48000 samples at 48 kHz
  (`Delays`, `SetDelay`). All were written and restored live on 2026-10-19 (`docs/API-MAP.md` §3.5). Profiles carry
  the trims with them (`docs/API-MAP.md` §3.4, last bullet).
- **Per-output sweeps.** The unit's own engine plays one output at a time (`ChirpRecorderBase.setPlayCh(ch)`), and
  our runner drives it for outputs 0–5 (`Chirper.Sweep`, `internal/measure/chirp.go`). Measurements are stored
  against the output they played on, and "one driver, near-field" is a subject the pages and the store already know
  (`validate.Subjects` in `internal/validate/validate.go`, `SUBJECTS` in `web/static/measlib.js`).
- **Electrical-sum predictions.** `compare.SideFilters` sums a profile's outputs per side (0, 2, 4, 6 and 1, 3, 5, 7)
  into the filter each stereo channel passes through, which for an active crossover is the electrical sum the
  drivers add up from (`internal/compare/loudness.go`). The level-matching of comparisons uses it
  (`docs/DESIGN.md`, "Comparisons"). It is an electrical sum only: it knows nothing of the drivers' own responses, their
  distances or their polarity, so for a multi-way profile it predicts loudness roughly and nothing else.
- **Importing someone else's filters.** `POST /api/import/fir` takes a WAV with any number of channels and a map of
  file channel to output (`postImportFIR`, `internal/gateway/import.go`). In principle that is already the door for a
  crossover designed in rePhase or Acourate. In practice it had two faults for multi-way use, both in section 1.4,
  both closed by phase 0 (2026-11-15).
- **The upload rules.** `fir.Check` is run on both the filter and the bypass filter of anything imported
  (`unit.ValidateImport` in `internal/unit/profile.go`, `fir.Check` in `internal/fir/fir.go`): 48 kHz, eight channels, at most 4096 taps, no
  channel above +12 dB, outputs 6 and 7 high-passed (at most −30 dB up to 0.4×edge, −20 dB from there to the edge;
  the edge is 500 Hz unless the importer raises it with `tweeterProtectHz`). Since phase 0 the tweeter part cannot
  be switched off to reach 6 and 7; only `fullRangeOnHighOutputs`, a statement that 6 and 7 drive full-range
  speakers, lifts it, and that is logged.
- **The live (music) measurement** measures whatever plays, through whatever profile is active
  (the package comment of `internal/live/engine.go`). It needs no change to *run* on a multi-way system; section 4.6 says what it can
  tell.
- **The parametric EQ** is per input channel (`L`, `R` or both), not per output (`docs/API-MAP.md` §5,
  `unit.Band`). Room EQ therefore applies to a multi-way system as it does to a passive one.

### 1.2 What refuses a multi-way profile

Each of these is deliberate: the code noticed that it could not be right and said so.

| Where | When | Message |
|---|---|---|
| `internal/gateway/analysis.go`, beside its `sideTaps` call ("Phase & step" with a correction, on a whole-side sweep) | the side's outputs carry different filters | `profile %q has different filters on the %s outputs %v (a multi-way speaker): their acoustic sum after correction needs per-driver measurements, so a whole-side sweep cannot show it; pick a measurement of one output` (HTTP 422) |
| `sideFilter` in `internal/gateway/validate.go` (the validation report's prediction) | the same | `the profile has different filters on the %s outputs %v (a multi-way speaker): predicting their acoustic sum needs per-driver measurements, so its filter is left out of the prediction` (the report still runs, without a prediction) |
| `internal/gateway/context.go` (a setup-mode sweep through a profile's filter) | the outputs named for the measurement filter carry different filters | `profile %q has different filters on outputs %d and %d; the measurement filter is one filter for every output it goes on, so sweep them one at a time` (400) |
| `measure.Check` in `internal/measure/chirp.go`, and again in the CLI (`cmd/odx/main.go`) | a sweep of output 6 or 7 | `output %d is a tweeter output and is never swept` |
| `measure.Check` | the measurement filter is asked onto output 6 or 7 | `output %d is a tweeter output and never carries the measurement filter` |
| `measure.Check` | a whole-side sweep with no measurement filter | `a whole-side sweep needs a measurement filter and the outputs it goes on` |
| `internal/correct/profile.go` `profile` | our own correction puts a filter on output 6 or 7 (an import may since phase 0; the tweeter rule judges it) | `output %d is a tweeter output; a full-range correction never goes there` |
| `internal/fir/fir.go` `Check` | an uploaded filter or bypass filter is not high-passed on 6 or 7 | `channel %d (%s) is not high-passed for a tweeter: up to … dB below 200 Hz and … dB from 200 to 500 Hz (need ≤ -30 and ≤ -20 dB)` (the frequencies follow a raised edge) |
| `internal/gateway/import.go` `tweeterRequest.rules` | an import sends `allowFullRangeHigh: true` (phase 0) | `allowFullRangeHigh is no longer taken: a filter on outputs 6 and 7 is accepted when it passes the tweeter high-pass rule, with no flag; …` (400) |

The one place a multi-way profile is detected is `sideTaps` (`internal/gateway/validate.go`): it looks at a
side's non-silent outputs among 0–5 and calls the profile multi-way when two of them hold different taps. It does not
look at output 6 or 7 for that decision; a driven tweeter output only adds a note that it was left out
(`sideFilter` in `validate.go`, and the same in `analysis.go`). So a two-way on bass and high (2 and 6) is not recognised as
multi-way by this function: it is read as a one-output speaker with a tweeter note.

*Phase 0 left this as it is, on purpose.* Counting a driven 6 or 7 with different taps as multi-way would also catch
the factory `tweeter_protected_allpass` (a pass-through on 0–5, a high-pass on 6 and 7), which a unit driving a
passive pair runs with nothing wired to 6 and 7 and which the fake unit starts in (a synthetic stand-in of the same shape,
`internal/fir/firtest`): every prediction and "Phase & step" view through
it would be refused. Without a layout the two cases look the same in the filter. It costs a wrong prediction (with
the note saying the tweeter was left out), never a driver, so it waits for the layout of phase 2, which says what
is wired to 6 and 7.

### 1.3 Where the code assumes one output per side, or outputs 2 and 3

- **The correction design takes one measurement and one output per side.** `correctRequest` has `Left`, `Right` and
  `Outputs {Left, Right}`, defaulting to 2 and 3 (`correctRequest` and `designSides` in
  `internal/gateway/correct.go`). The CLI's `--outputs` defaults to `2,3` (`cmd/odx/main.go`), as do the forms
  (`#corr-outputs` in `web/static/correction.html`; `#sp-outputs` in `web/static/measure.html`) and Tune's speaker
  flow (`web/static/tunespeaker.js`).
- **`correct.Profile` leaves every other output silent and makes the bypass a pass-through** on the outputs it fills
  (`internal/correct/profile.go`). That is what a profile installed by DEQX's setup app for a passive pair holds
  (`docs/API-MAP.md` §4.3). For a driver that needs a crossover a pass-through bypass is the wrong thing; see 6.2.
  Since phase 0 only our own (full-range) corrections get it unconditionally; an import (`ProfileWith`) gets it only
  on full-range outputs.
- **`correct.Profile` lines up the filters' largest taps** (`lobeAlignment` in `profile.go`). For left and right
  copies of one speaker that is right. Between a woofer and a tweeter it would erase the time alignment the design
  put there.
- **The correction's level and out-of-band rules are full-range rules.** The target level is the mean over
  1–10 kHz (`levelLowHz`, `levelHighHz` in `internal/correct/correct.go`), and outside the corrected band the
  filter *holds a gain*, the power average of the limited inverse, about +1.6 dB on the pair it was developed on
  (`hold` in `correct.Design`). A woofer has
  no 1–10 kHz band to level against, and a held gain below a tweeter's band is exactly the energy it must never get.
- **The realised filter is 4096 taps with the lobe 240 samples in**, as constants (`DefaultTaps`, `DefaultDelay`).
- **"Tweeter" means output 6 or 7, by number.** `measure.Check`, `correct.profile`,
  `fir.DefaultRules().HighChannels`, the CLI, the MCP text (the server instructions in
  `internal/mcpserver/mcpserver.go`, the sweep tool in `tools_measure.go`) and the Measure page (the output picker
  in `web/static/measure.js`, `OUTPUTS` in `measlib.js`) all carry the two numbers. Nothing knows what is actually
  wired to an output. A two-way with its tweeter on a "mid" output (4 or 5) has no protection from any rule.
- **The tweeter rule's frequencies default** to 200 and 500 Hz (`fir.DefaultRules`). They were read off the factory
  `tweeter_protected_allpass` profile. A filter that is flat from 500 Hz passes, which protects a tweeter crossed at
  3 kHz only weakly, and the rule says nothing for a midrange or a compression driver. Since phase 0 an importer can
  raise the edge (`tweeterProtectHz`, never below 500 Hz); the default is unchanged, and the per-driver `minHz` of
  the layout is what should replace it.
- **A whole-side setup sweep carries one measurement filter.** `measure.Request` has one `Filter` and a list of
  outputs it goes on (`FilterChannels`), written as a one-channel blob (`Chirper.play`). Tune writes it on
  `UNIT_OUTPUTS = [2, 3]` (`web/static/tuneflow.js`); the Measure page defaults to the same.
- **Side is output parity everywhere**: `analysis.Side` (`internal/analysis/eq.go`), `sideOf` (`measlib.js`),
  measurement groups (L: 0/2/4 and −1; R: 1/3/5 and −2; `docs/DESIGN.md`, "Measurement groups"). That matches the
  unit's pairing and is fine for stereo subs. A single mono subwoofer has no side; nothing models that.
- **Validation, the tolerance bands, room EQ, the seat session and comparisons work per side.** They read a whole
  side's response at the mic, which is the right view of a finished multi-way system too. They do not need a model
  of the drivers; they need the prediction that 1.2 refuses.
- **"Uncorrected" is taken to mean the profile's bypass** (Tune's speaker step turns the bypass on to measure the
  speaker bare: `TuneRun.uncorrect` in `web/static/tuneflow.js`; `docs/DESIGN.md`, "The way back from a run"). For an active speaker the bypass must
  still be a crossover.

### 1.4 Two faults in the import that mattered here (closed by phase 0)

Both were in the import as it stood when this was written, and were fixed before anything else was built, because
the import is the one path by which a multi-way filter set can reach the unit today.

1. **The only way onto outputs 6 and 7 switched the tweeter rule off.** `ProfileWith` refused 6 and 7 unless a flag
   (`allowHigh`) was set, and the same flag became `rules.AllowFullRangeHigh`, which skipped the high-pass check
   altogether. A properly high-passed tweeter filter therefore could not be imported with the check on. The flag
   was meant for full-range speakers on the high outputs; it should not have been the door for tweeters.
2. **The bypass it built was a unit impulse on every driven output**, tweeter outputs included once the flag was
   set, and with the flag set the check on `firBypass` was skipped too. Selecting that profile's bypass sent the
   full-range signal to the tweeter.

**Phase 0, done 2026-11-15: the rules now, and why.**

1. *The rule stays on; the door is separate.* `correct.ProfileWith` now takes the upload rules instead of a flag
   and accepts a filter on any output, 6 and 7 included; `unit.ValidateImport` then judges the filter and the
   bypass with the tweeter rule on. The rule is the old one generalised by its edge: on 6 and 7, at most −20 dB
   anywhere from 0.4×edge to the edge and at most −30 dB anywhere below 0.4×edge. The edge is 500 Hz by default
   (exactly the old −20 dB to 500 Hz, −30 dB to 200 Hz). The importer may state a higher one, its tweeters' real
   protection frequency (`tweeterProtectHz`, 500–20000 Hz; `fir.Rules.WithTweeterEdge`); a lower one is refused, so
   a stated edge only ever tightens the rule. `allowFullRangeHigh` is refused by name (400, CLI usage error) when
   true, so no client keeps sending it believing it still works; the one override left is
   `fullRangeOnHighOutputs` (`--full-range-on-high-outputs`, `fir.Rules.FullRangeOnHighOutputs`), a statement
   that 6 and 7 drive full-range speakers, not tweeters. It lifts the rule for 6 and 7 only, cannot be combined
   with `tweeterProtectHz`, and the gateway logs a warning ("tweeter high-pass rule lifted") for every import that
   uses it. It was kept rather than dropped so that a profile exported from a unit wired that way (or a stock
   profile whose 6/7 content is not known, such as `headphones`) can still be restored.
2. *The bypass keeps band limits.* `ProfileWith` writes the unit impulse only on an output whose filter is full
   range; a band-limited output, and every tweeter output the rules protect whatever its filter, gets its main
   filter again in the bypass, so the bypass is never looser than the filter the rules judged. "Full range" means
   neither the 20–50 Hz band nor the 10–20 kHz band lies wholly more than 15 dB below the filter's peak (the best
   gain in each band is compared, so a notch does not count; a silent filter is not full range). A crossover
   branch fails that at once; a room or speaker correction passes. An error is one-sided: a full-range filter
   taken for band-limited only gets a bypass that is not uncorrected. Copying the main filter, rather than
   silence or a crossover-only part, was chosen because an imported filter cannot be split into crossover and
   correction, and silence would take the driver out of an "uncorrected" measurement altogether. The cost: on such
   an output Tune's "uncorrected" take is the corrected one. `correct.Profile` (our own corrections, full range by
   design, never on 6 or 7) keeps the unit impulse exactly as before, packed as the unit stores
   such profiles (`TestProfilePacksAsTheUnitStoresProfiles`), and a full-range one-output-per-side import gets the same
   bypass (`TestAFullRangeImportKeepsAUnitImpulseBypass`).
3. *Every path that writes a filter or a bypass to the unit* was checked: `/api/import/fir` and
   `/api/profile/import` (both above, plus the CLI's `import fir` and `profile import` and the MCP tools
   `odx_import_fir` and `odx_profile_import`); correction installs (`/api/correct/install`, `correct.Profile`,
   refuses 6 and 7, default rules); the setup-mode measurement filter (`measure.Check` refuses 6 and 7, and the
   profile-filter form is checked with the default rules, `gateway/context.go`). Duplicate and rename copy on the
   unit and write no filter.
4. *Not covered, for phase 2:* selecting a bypass, or any profile, made elsewhere (DEQX's app, another client) is not
   checked (6.2, 6.5); a profile document imported without a bypass gets one generated by the unit, which in the one
   case seen kept the tweeter high-pass on 6 and 7 (`docs/API-MAP.md` §4.3) but is not known in general (open
   question 4); a tweeter or midrange on outputs 0–5 has no rule; `sideTaps` still reads a two-way on 2 and 6 as a
   one-output speaker (1.2, and why).

## 2. The model

The missing piece is a description of what is wired to the unit. Today the code has outputs; it needs speakers.

### 2.1 What a layout says

- **Sides**: left and right, and optionally a group that belongs to neither (a mono subwoofer).
- **Drivers** per side, each with a kind (`sub`, `woofer`, `mid`, `tweeter`, or `fullrange` for a passive speaker
  with its own crossover) and the **output** it is wired to. One output drives one amplifier channel; one driver
  entry may stand for several physical drivers behind that amplifier.
- **Per driver, its safe band**: the lowest frequency it may be sent at measurement level (`minHz`), and optionally
  a top (`maxHz`, for a sub or a woofer that breaks up). `minHz` is what the protection rules are built from. Only
  the user can state it; the software asks for it and refuses to guess.
- **Per driver, a maximum sweep level** (Master, dB), never above the gateway's sweep ceiling (`--max-sweep`,
  `Config.MaxSweepDB` in `internal/gateway/gateway.go`: −20 dB, and never above `--max-volume`). A tweeter's should start far below it.
- **Crossover points** between adjacent drivers on a side: frequency, kind (`linear-phase` or a minimum-phase
  family such as Linkwitz-Riley), and slope. DEQX's own crossover editor offers linear phase and Linkwitz-Riley,
  2 to 6 ways, 12–240 dB/octave, at most 96 below 180 Hz, a stopband of 90 dB and N = 4096
  (static reading of the stock app; `docs/API-MAP.md` §12.6).
- **Per driver: delay, level, polarity.** Measured (section 3.3), with the user able to override.
- **Subwoofers**: one per side on 0 and 1 (stereo subs), or one for both sides.
- **Bass management**: whether the mains are high-passed where the sub takes over, and at what frequency and slope.
  With stereo subs this is just the lowest crossover of each side. A mono sub needs the left and right inputs summed
  into one output, and whether the unit can do that is **not known**: the FIR file has one channel per
  output and nothing describes an input-to-output matrix. Until that is known (question 9 in section 9), a mono sub
  can only be modelled as "the same signal on outputs 0 and 1, or one side's bass only".

### 2.2 Proposed data structure

```json
{
  "schema": 1,
  "name": "three-way plus subs",
  "speakers": [
    {
      "side": "L",
      "drivers": [
        {"id": "sub",     "kind": "sub",     "output": 0, "maxHz": 200, "maxSweepDb": -30},
        {"id": "woofer",  "kind": "woofer",  "output": 2, "maxSweepDb": -30},
        {"id": "mid",     "kind": "mid",     "output": 4, "minHz": 200,  "maxSweepDb": -35},
        {"id": "tweeter", "kind": "tweeter", "output": 6, "minHz": 1800, "maxSweepDb": -45}
      ],
      "crossovers": [
        {"between": ["sub", "woofer"],  "hz": 80,   "type": "linear-phase", "slopeDbPerOct": 48},
        {"between": ["woofer", "mid"],  "hz": 350,  "type": "linear-phase", "slopeDbPerOct": 48},
        {"between": ["mid", "tweeter"], "hz": 2500, "type": "linear-phase", "slopeDbPerOct": 96}
      ],
      "alignment": {
        "sub":     {"delaySamples": 0,  "levelDb": 0,    "invert": false, "from": "measured"},
        "woofer":  {"delaySamples": 31, "levelDb": -1.5, "invert": false, "from": "measured"},
        "mid":     {"delaySamples": 40, "levelDb": -4.0, "invert": false, "from": "measured"},
        "tweeter": {"delaySamples": 44, "levelDb": -7.5, "invert": false, "from": "user"}
      }
    },
    {"side": "R", "mirror": "L", "outputsOffset": 1}
  ],
  "confirmed": {"at": "2026-11-20T19:02:11Z", "outputs": [0, 1, 2, 3, 4, 5, 6, 7]}
}
```

Notes on it:

- A passive pair is the degenerate case: one `fullrange` driver per side, no crossovers. Today's behaviour is the
  layout `L: fullrange on 2, R: fullrange on 3`, and with no layout stored the code keeps today's rules exactly,
  including "6 and 7 are tweeters".
- A crossover's frequency must lie inside both drivers' safe bands, and a tweeter's `minHz` must be below its
  crossover by a margin the slope justifies. The layout is refused otherwise, before anything is designed.
- `confirmed` records that the user went through the identification step for those outputs (section 4.1). A layout
  that has not been confirmed can be edited and previewed but not measured or installed.
- `mirror` keeps the right side equal to the left by default; alignment is still measured per side.

### 2.3 Where it is stored

In the gateway's own configuration directory, as its own JSON file beside the EQ sets and the measurement groups
(`<UserConfigDir>/odx/`, the pattern `docs/DESIGN.md` describes under "Measurement groups"): atomic write, never overwritten
when unreadable. Not on the unit. Two reasons:

- The unit's profile document has an `xover` field (`docs/API-MAP.md` §4.3) and DEQX's app sends a crossover
  description with the install (`saveStereoFile(name, speakers, xovers)`, `docs/API-MAP.md` §12.5),
  but its multi-way shape has never been seen. Writing our own structure into a field the firmware reads is not
  something to do blind.
- The layout describes the wiring, which outlives any one profile.

Each profile we install should also record which layout (by content hash) and which design produced it, in the
gateway's store, so the pages can tell "this profile was made for the wiring you have now" from "this one was not".

## 3. Filter design

### 3.1 What the unit gives us to work with

- **One FIR per output, 48 kHz**, whatever the DAC rate (`getOutputSampleRate` reads 192 kHz; the filters and the
  measurement engine run at 48 kHz: `docs/API-MAP.md` §4.3, §6.1; `fir.Check` refuses any other rate).
- **Length.** The factory profile has 1025 taps centred at 512 (10.7 ms of latency). Profiles made by DEQX's setup
  app have 4096 taps with the lobe at 239/240 (5 ms) (`docs/API-MAP.md` §4.3). DEQX's crossovers use N = 4096
  (static reading of the stock app; `docs/API-MAP.md` §12.6). Our rule caps uploads at 4096
  (`fir.DefaultRules().MaxTaps`; `maxFIRTaps` in `gateway/import.go`). **Whether the unit accepts more than 4096 taps is not known** (question 6).
- **A delay per output outside the FIR**, in whole samples at 48 kHz (20.8 µs, about 7 mm of path), up to 48000.
- **A trim per output**, ±12 dB in 0.5 dB steps, plus polarity.

4096 taps at 48 kHz is 85.3 ms, a bin spacing of 11.7 Hz. That sets what a crossover can do at the bottom. As a rule
of thumb (Kaiser's estimate), a linear-phase filter of that length reaching 90 dB of stopband needs a transition
about 67 Hz wide. At 2.5 kHz that is nothing. At 80 Hz it is most of an octave either side, so a sub crossover
cannot be both very steep and deeply attenuating, which agrees with DEQX's own limit of 96 dB/octave below 180 Hz.
The design must compute what the length can deliver and show it, not promise the slope the user typed.

### 3.2 One filter per output

For each driver the target is the product of three things:

1. **Its band-pass**: the crossover's low-pass and high-pass for that driver. The stopband is the protection, so it
   is designed first and checked last.
2. **Its correction, inside its band only.** The driver's measured response is inverted towards the level target
   within boost and cut limits, across the passband and a little into the transition, and nowhere else. Outside the
   band the gain is whatever the crossover says: no hold, no boost.
3. **Its alignment**: gain, polarity and delay (3.3).

The outputs of a side are designed together, because what matters is their sum: the **summed target** is the
system's intended response (flat, or flat with the crossover's all-pass phase for a minimum-phase family). The
design should compute, per side, the predicted acoustic sum Σ (driver measurement × its filter) and report the
deviation from the target through each crossover region. That prediction is what `sideTaps` cannot give today, and
with per-driver measurements it becomes possible (and it removes two of the refusals in 1.2).

**Linear phase or minimum phase.**

- A *linear-phase* crossover sums to a pure delay: no phase rotation through the crossover, which is the reason to
  own a DSP like this. Its cost is latency and pre-ringing. Each driver's filter rings before its main lobe at the
  crossover frequency, for a time that grows as the slope steepens and the frequency drops. On the design axis the
  two drivers' pre-ringing cancels in the sum; off axis, or when the drivers' levels or delays are slightly off, it
  does not, and it can be heard as a pre-echo at low crossover frequencies. Latency is the lobe position: a filter
  symmetric over 4096 taps puts it at 2048 samples, 42.7 ms, on *every* output, since they must share it. Today's
  corrections sit at 5 ms. 42.7 ms matters for video.
- A *minimum-phase* crossover (Linkwitz-Riley) has no pre-ringing and almost no latency, and sums flat in magnitude
  with an all-pass phase rotation, as a passive crossover does. The correction's phase stage could then undo that
  rotation over part of the band, which is itself a linear-phase-like operation with its own pre-ringing.

The lobe position should therefore be a design parameter shared by the side's outputs, chosen from the lowest
linear-phase crossover and its slope, with the latency and the predicted pre-ringing shown before anything is
installed. `validate.PreRinging` (`internal/validate/prering.go`) already measures pre-ringing in an impulse
response and can read it from the predicted and the measured sum.

### 3.3 Time alignment and level

- **Delay** comes from each driver's measured arrival at the design mic position. The existing delay fit (the
  linear-phase fit over a band, `docs/DESIGN.md`, "Phase and step") works on a band-limited driver if its fit band is set to
  the driver's passband. A sub's arrival is poorly defined in time; near the crossover the better measure is the
  relative delay that maximises the two drivers' sum in the crossover region. DEQX's app has a hidden path doing
  just that on the unit (`computeTOFWithBandpassFilter` per adjacent pair; static reading, `docs/API-MAP.md` §12.6); in
  normal use it fills the time of flight with zeros.
- **Where the delay lives.** Whole samples can go in the unit's per-output delay, which costs no taps, or inside the
  FIR. Fractions of a sample can only go inside the FIR. Whether the unit's per-output delay is applied in setup
  mode, and how it interacts with the per-channel zero padding the unit reports
  (`getZeroPaddingDiagnostics`, `docs/API-MAP.md` §4.1), is **not known** (question 5). Until it is, the
  design keeps all alignment inside the FIR, where a readback proves what was installed.
- **Level**: each driver's passband level, from its measurement, matched to the summed target. Attenuation belongs
  in the FIR (or the trim); the most sensitive driver is cut, nothing is boosted to match.
- **Polarity**: read from the measurement (the existing analysis already reports a negative reference sample,
  `docs/DESIGN.md`, "Phase and step") and corrected in the FIR, so the unit's `Invert` switches stay at their defaults and a
  profile switch cannot leave one flipped.

### 3.4 What generalises from `internal/correct`, and what is new

Generalises, mostly by turning constants into parameters:

- Windowing and smoothing a measured impulse (`analyse`, `window` in `correct.go`).
- The limited inverse within a band (`limited` and the per-bin gain in `Design`), with the band becoming the
  driver's passband.
- The phase stage (`phaseTarget`, `phaseWeight`), restricted to the passband.
- Realising a magnitude and phase as taps with a stated lobe position and fades, and reporting the energy that did
  not fit ahead of the lobe (`realise`, `realiseSpectrum`, `AheadLossDB`). The lobe position and length become
  arguments.
- `Evaluate` (a given filter against a measurement), which is what a per-driver preview is.
- Packing: `fir.EncodePCM32`, the document shape, and `ProfileWith`'s "place as given, no lobe alignment" path
  (`correct/profile.go`).
- The whole rules-then-import path (`unit.ValidateImport`, `gateway.profileImport`).

New:

- Crossover target functions (linear-phase complementary pairs; Linkwitz-Riley magnitudes with minimum phase),
  with the achievable slope computed from the tap budget.
- A per-driver level target (the driver's own passband), replacing the 1–10 kHz rule.
- Out-of-band behaviour: the crossover's stopband instead of the hold. This is the one change where reusing today's
  code unchanged would be dangerous.
- The joint design per side: delays, levels, polarity, the predicted sum and its error.
- A bypass that is the crossover without correction (6.2).
- Protection rules derived from the layout (section 6) in place of the fixed 6/7 rule, applied to the filter, the
  bypass and the measurement filter alike.
- Bass management, once question 9 is answered.

`internal/dsp` (FFT, minimum phase, convolution) and `internal/resample` need nothing.

## 4. Measurement flow

### 4.1 Before any sweep: say which output is which

The software cannot see the wiring. A layout that says "tweeter on 6" when the tweeter is on 4 turns every later
protection rule against the wrong driver. So the first step is identification, with a signal that is safe for any
driver whatever is on the output: a narrow band of noise in the middle of the range (a few kHz), far below any
sweep level, one output at a time, and the user confirms which driver sounded. Then, with the mic near the driver,
the measured band is compared with the declared kind: an output declared `tweeter` whose response reaches down to
60 Hz is not a tweeter, and the layout is not confirmed.

How such a signal is played one output at a time is itself a design question (4.3). It is the first thing to test on
unconnected outputs.

### 4.2 Hard rules

These are refusals in the gateway, not advice in the UI. They hold for the HTTP API, the CLI and MCP alike, as the
6/7 rule does today (`measure.Check`).

1. **No driver is sent a sweep, or a measurement filter, that reaches below its `minHz`.** The signal that will
   reach each output is computed (stimulus × the filter on that output) and checked against the driver's band with a
   stated attenuation at and below `minHz`. A sweep that cannot be shown safe is refused.
2. **No output without a declared driver is driven** in a layout system, and an output whose driver is not in the
   test is silent or muted for it.
3. **Level caps per driver**, below the global sweep ceiling, and the first sweep of any driver starts well under
   its cap. The level is a Master setting, not a voltage: the amplifier's gain is unknown to the software, so the
   cap is the user's, and the mic's own reading (`micPeakDbfs`) is used to step up, never to jump.
4. **A layout that is not confirmed is not measured.**
5. **A capacitor in series with a tweeter** is the standard protection in active systems and makes most of
   section 6 survivable. Whether to fit one is the user's decision and the documentation should say so plainly. The
   software must behave as if there is none.

### 4.3 How a band-limited per-driver sweep can be played

There are two routes, and which is safe depends on things only a capture can show.

- **Setup mode, the unit's engine and mic.** The unit's chirp cannot be changed: it is a full-scale exponential
  sweep from 20 Hz to 24 kHz with no fade-in, whose abrupt start leaves energy below 20 Hz, and its level is the
  Master volume (captured live, 2026-11-08, and read from the recorded chirp; `docs/API-MAP.md` §12.4). The only
  band-limiting available is the measurement filter, `fir-measure`. So a tweeter sweep means a high-pass written to
  `fir-measure` on that output before the chirp. Our runner can write one filter to named outputs
  (`Chirper.play`). Open, and each blocks this route for protected drivers: whether `fir-measure` is in the path of
  a *single-output* chirp at all (the evidence that it is in the path of a whole-side chirp is weak: one capture
  with a hand-held mic, `docs/API-MAP.md` §12.3); what a wiped
  `fir-measure` passes; what outputs not named in the write carry (`docs/API-MAP.md` §12, still unverified); and
  whether `saveFile2` takes a different filter per output. All four can be answered by reading `fir-measure` back
  and watching the output meters with nothing connected (section 7).
- **Normal playback through a crossover-only profile.** Install a profile that holds only the layout's crossover
  (band-passes, no correction), select it, mute every output but one with the unit's per-output mutes, and play our
  own sweep through the streamer (`/api/sweep.wav`, `internal/sweep`), recorded with an external mic. The sweep is
  ours, so it has fades and chosen band edges, and the driver is protected twice: by the stimulus's band and by the
  profile's band-pass. Two things in the way: `sweep.Params` refuses a start above 1000 Hz
  (`MaxFromHz` in `internal/sweep/sweep.go`), so a tweeter-band sweep cannot be generated today, and the
  streamer path carries the Volumio quirks (start-up swallowed, its own volume pushes; `docs/STREAMER.md`). It also
  needs a profile before the first measurement, which is the right order anyway: the first thing measured is each
  driver *through its declared band-pass*. DEQX's app has the same idea as a hidden option ("chirp excitation": the
  crossover written to `fir-measure` before the chirp; static reading, `docs/API-MAP.md` §12.6).

The second route is the one to build first. It depends on nothing unknown about setup mode, and every step of it
goes through code that already checks filters before they reach the unit.

### 4.4 The order

1. Layout entered and checked. Identification (4.1). Layout confirmed.
2. A crossover-only profile designed from the layout, checked, imported, read back and compared, selected at low
   volume.
3. **Near-field, per driver**, one output unmuted at a time, mic a few centimetres from the cone: woofers and subs
   first, tweeters last and quietest. Near-field gives each driver's response free of the room down to low
   frequencies, which a gated measurement cannot (a gate of *T* ms resolves nothing below 1000/*T* Hz; in the
   captured calibration a 3.2 ms gate limited DEQX's own correction to 312 Hz and up, `docs/API-MAP.md` §12.6). It
   says nothing reliable about relative level or arrival between drivers.
4. **Gated, per driver, at the design position** (about 1 m, on the design axis, mic not moved between drivers):
   relative level, arrival and polarity, and the response above the gate's limit. The near-field and gated curves
   are joined per driver for the correction.
5. Design (section 3): per-driver correction, alignment, the predicted sum. Preview.
6. Install under a new name, read back, select at low volume.
7. **Summed verification**: all of the side's drivers playing, a full-range sweep at the design position, compared
   with the predicted sum. Then with one driver's polarity flipped in a temporary profile, the classic check: a deep
   notch at the crossover frequency shows the drivers were aligned. A verification that disagrees with the
   prediction stops the flow; it does not adjust itself.
8. **The seat**: the existing seat session, room EQ and validation, unchanged (`docs/DESIGN.md`, "Measurement groups" and
   "Validation after a fix").

Our deconvolution of woofer sweeps already replaces the unit's own when its result is noise (a DC offset in the mic
period broke the unit's impulse model on near-field woofer sweeps). Subs will meet the same thing.

### 4.5 What exists of this

The store, the subjects (`speaker`, `driver`, `seat`), the gate and analysis, sweeps by output, the external-mic
recorder and its calibration files, the run and restore-point machinery (`docs/DESIGN.md`, "Runs" and "The restore
point"). What is missing is everything that ties a measurement to a *driver in a layout* rather than to an output
number, the per-driver band and level rules, per-output mutes as a run step with a guaranteed way back, and the
join of near-field and gated curves.

### 4.6 The live (music) measurement

It compares the music sent with the microphone's signal and estimates the transfer function per input channel
(`internal/live/engine.go`). On a multi-way system:

- It **can** show the summed response of each side at the mic, with coherence, through the crossover regions, for
  whatever profile plays, and compare two profiles or EQ states. A dip at a crossover frequency that moves with mic
  height is visible this way without any test signal.
- It **cannot** separate the drivers. They are all fed from the same input through fixed filters, so no estimator
  can tell the woofer's contribution from the tweeter's; the two-input estimate separates left from right, and only
  where the channels differ (it already cannot at low frequencies, where music is mono, and the
  package comment says so).
- It could measure one driver in its own band if the others were muted at the unit while music plays. Each driver
  still receives only its band, so that is safe, and it may be a gentler verification than a sweep. Its accuracy
  outside the middle of each band, where music has little energy for that driver, would need to be shown. It is not
  a substitute for the per-driver sweeps the design is made from.

## 5. UI

The Tune section today is two tabs: **Speaker** (measure the speaker bare at 1 m, design and install a correction)
and **Room** (seat positions, room EQ), then Validate (`docs/DESIGN.md`, "Web UI"). Multi-way work
belongs inside Speaker, and Room does not change.

- **Layout** (new, first, and the gate to the rest). A picture of the eight outputs in their pairs, each with a
  driver kind or "nothing connected"; per driver the safe band and the level cap; presets for the usual cases
  (passive pair; two-way; three-way; either with stereo subs). The identification step lives here. With the passive
  preset the rest of Speaker is exactly today's page.
- **Crossover** (new). Per side, the crossover points on a log frequency axis as handles, type and slope per point.
  Drawn: each driver's filter, each driver's predicted acoustic response (measurement × filter) once measurements
  exist, and their sum against the target. Beside the plot: latency, predicted pre-ringing, the realised slope
  against the requested one, and each driver's attenuation at its `minHz` (the number the protection rule checks). A
  crossover that breaks a rule is drawn but cannot be installed, with the rule named. The plot code can follow
  `web/static/plots/` and `eqmath.js`, which already keep the browser's maths equal to the gateway's by shared
  reference values (`docs/DESIGN.md`, "EQ designer").
- **Measure drivers** (extends the Measure page's "One driver, near-field" subject). One driver at a time in the
  order of 4.4, with the mic placement shown for that driver, the level it will play at, what is muted, and a
  refusal with its reason where a rule stops it. The output picker is driven by the layout instead of the fixed
  list in `measure.js`.
- **Verify** (new step before Room). The summed sweep against the prediction per side, the reversed-polarity check,
  and a plain verdict per crossover.
- **Library › Sound & unit** already lists the outputs a profile drives; with a layout it can name the drivers and
  mark a profile that does not fit the present wiring.

The UI states refusals in the gateway's words. No rule lives only in the browser.

## 6. Safety

A tweeter wired directly to an amplifier is destroyed by a full-range signal at ordinary listening level in well
under a second. A midrange or a compression driver fares little better with bass. Everything below is a way that
can happen with this unit and this software, what is known about it, and the rule that should stop it. Other
controllers exist (DEQX's own pages, the remote, the front panel) and odx has no say over them: these rules bind
our own code only.

### 6.1 Wrong output assignment
*How:* the layout says woofer, the wire goes to a tweeter. Every rule then protects the wrong output.
*Rule:* identification and the band check of 4.1; a layout must be confirmed before it is measured or installed,
and a change to a driver's output or kind clears the confirmation.

### 6.2 Bypass
*What the unit does:* a profile has an optional `<name>_bypass.wav`, selected like a profile
(`docs/API-MAP.md` §3.6, §4.2). For DEQX's own installs the app writes the bypass as **the crossover without the
correction** (through `saveFile3`, with the speaker's crossover filter as the data; static reading,
`docs/API-MAP.md` §12.5); for a single-driver speaker that crossover is a unit impulse, which is what was seen live
(`docs/API-MAP.md` §4.3). When the factory `tweeter_protected_allpass` was imported under a new name, the unit
generated the bypass itself and it kept the tweeter high-pass on 6 and 7 (`docs/API-MAP.md` §4.3). How the unit
generates a bypass for a document that carries none, in general, is **not known**.
*What our code does:* until phase 0 it wrote a unit impulse on every driven output, and Tune switches the bypass on
by itself to measure a speaker "uncorrected" (`TuneRun.uncorrect`). Since phase 0 (1.4) an import's bypass keeps
the main filter on every band-limited output and every tweeter output; only full-range outputs, and our own
corrections, get the unit impulse.
*What that meant:* bypassing a multi-way profile built by the old packing sent full range to every driver. Now it
sends each driver what its filter does, which is safe but, on those outputs, not uncorrected.
*Rules:* for a layout profile the bypass is the crossover-only filter set, and it passes the same per-driver rules
as the main filter (the import already checks `firBypass`: `unit.ValidateImport`). A layout profile is never imported
without an explicit bypass. The gateway refuses to switch to a bypass whose filters break the layout's rules, as it
would refuse the import.

### 6.3 Setup mode
*What the unit does:* `Control` 9 puts it in "Speaker Calibration" and opens the measurement server; **Master drops
to −98 dB without a push; leaving does not restore the volume**; leaving can stick, with Mode still reading
calibration (`docs/API-MAP.md` §3.6). Sweeps in setup mode play through the temporary measurement filter
`fir-measure`, not through the active profile (`docs/DESIGN.md`, "Validation after a fix"). So **the active profile's crossover does
not protect anything in setup mode.** A chirp on one output plays the full 20 Hz–24 kHz sweep at the Master level
into that output, filtered by `fir-measure` if that filter is in a single output's path at all (4.3); a whole-side
chirp (`setPlayCh(-1)` or `-2`) plays
every output of the side. What `fir-measure` holds on outputs a write did not name is unverified
(`docs/API-MAP.md` §12), as is what it holds after a wipe. DEQX's own "tweeter protection" before each driver chirp
is a 20 Hz high-pass on every channel, and the bytes it sends are empty (static reading of the stock app, and
captured live on 2026-11-08: `saveFile("fir-measure.wav", "", 1)`; `docs/API-MAP.md` §12.6). Whether the unit's
server protects tweeters in some way the client does not show is unclear. What plays on the outputs in setup mode
when no chirp runs (whether any input still passes) is described only as "setup mode mutes the music"
(`docs/DESIGN.md`, "Web UI"); the mechanism is not known.
*What that means for a directly wired tweeter:* in setup mode nothing we know of stands between it and a full-range
chirp. DEQX's stock wizard may well be safe in practice through means we cannot see; we have no evidence either way.
*Rules:* with a layout that has any protected driver, the gateway refuses setup-mode sweeps altogether until the
four unknowns of 4.3 are answered by readback. After that: a per-output band-pass is written, read back and checked
before every chirp; whole-side chirps are refused unless every output's content was read back; the 6/7 refusals of
`chirp.go` become layout-driven and stay as they are when no layout exists. The measurement route of 4.3 that does
not use setup mode is preferred regardless.

### 6.4 A flat "measurement" filter on a protected output
*How:* `filter: "flat"` writes a unit impulse (`postSweep` in `gateway/measure.go`) to the outputs named; today 6
and 7 are refused (`measure.Check`), 4 and 5 are not.
*Rule:* the measurement filter for an output is derived from its driver's band; "flat" exists only for `fullrange`,
`woofer` and `sub` drivers with no `minHz`.

### 6.5 Profile switch, including mid-playback
*What is known:* a switch completes in about 0.3 s and brings the profile's trims with it
(`docs/API-MAP.md` §3.4). What the outputs carry *during* the switch (mute, the old filter, the new one, or a gap
with neither) is **not known**. What profile the unit starts in after power-up is also not recorded.
*How it hurts:* switching to a profile made for other wiring. `tweeter_protected_allpass` passes full range on
outputs 0–5 (`docs/API-MAP.md` §4.3), which is full range into a midrange on 4 or 5, or into a tweeter if a two-way
has it there. A passive-pair profile made by DEQX's setup app is silent on every output it does not use, which is safe. What
`headphones` holds per output is not recorded (it raises the trims of 2 and 3 by 6 dB, `docs/API-MAP.md` §3.4).
*Rules:* with a layout stored, the gateway checks any profile against the layout's per-driver rules before it
selects it, built-ins and bypass forms included, and refuses with the output and the rule named. The check uses the
cached export the gateway already keeps (`cachedProfileFIR`). Every automatic switch (restore points, comparisons,
validation runs, Tune's Auto; `docs/DESIGN.md`, "The restore point") goes through the same check, and a restore point whose
target fails it is reported, not applied. Until the behaviour during a switch is known, the gateway mutes Master
around a switch on a layout system, or lowers it, and says so.

### 6.6 A profile that is wrong inside
*How:* a design bug, a wrong `maxCoeff` (integer profiles are scaled by it, `docs/API-MAP.md` §4.3), a stopband
that is not as deep as intended, a tap-count or channel-order mistake.
*Rules:* the per-driver stopband rule on the realised taps, not on the design target; the gain limit
(`fir.DefaultRules`, +12 dB) tightened per driver; after import the profile is exported again and compared with
what was sent before it may be selected (a re-export was bit-identical in the live test, `docs/API-MAP.md` §4.3).
Import never selects (the import form in `web/static/sound.html` says so today).

### 6.7 Trims, polarity, delays, EQ
- **Trims** reach +12 dB and travel with profiles; the import check allows the whole range
  (`checkCtlValue` in `unit/profile.go`). On top of a filter at its +12 dB limit that is +24 dB. *Rule:* per-driver cap on FIR
  gain plus trim; layout profiles carry trims of 0 unless the design says otherwise.
- **Polarity and delay** errors cancel sound at a crossover; they do not damage drivers. The verification step
  finds them.
- **PEQ** bands may boost up to +24 dB anywhere to 24 kHz (`unit.PEQBandLimits`). That is as true for a passive
  speaker; with a directly driven tweeter the margin is smaller. *Rule:* none new, but the room-EQ design's own
  limits (cuts by default, boosts capped at 6 dB, nothing above 1 kHz: `internal/roomeq`) are the reason to keep
  using it instead of free-hand bands.

### 6.8 Volume
- After setup mode the Master is wherever the last sweep left it, pushes are unreliable and the gateway re-reads
  the mixer 3 s later (`docs/API-MAP.md` §3.6). A sweep sets Master to its own level (`postSweep` in `gateway/measure.go`).
  *Rule:* a run records Master before it starts and restores it through the restore point; playback is refused in
  setup mode already (`gateway/playback.go`).
- The global ceilings stay (`--max-volume`, −30 dB by default; `--max-sweep` −20 and `--max-noise` −25, neither
  ever above `--max-volume`, so with the defaults both sit at −30: `serveCeilings` in `cmd/odx/main.go`, `Config`
  in `gateway.go`). The per-driver caps sit under them.
- The streamer may push its own volume (`docs/STREAMER.md`); the existing holds apply.

### 6.9 Clipping
A filter set whose outputs sum above full scale, or a boosted band, can clip digitally, and clipping makes
harmonics that land on the tweeter. Whether the unit has a limiter or any protection stage is **not
known**; the meter stream reports eight output levels (`docs/API-MAP.md` §7) and could be watched during
verification.

### 6.10 What software cannot cover
Amplifier turn-on thumps, the unit's own boot, a cable moved after confirmation, another controller selecting a
profile, DEQX's setup app run by hand. For all of these the answer is the capacitor of 4.2, and the documentation
should say that an active system without one is run at the owner's risk whatever the software does.

## 7. What must be captured before building

### 7.1 The unknowns

About the unit:

1. What `fir-measure` holds on every output after `wipeFIRMeasure`, and after a write that names only some outputs.
2. Whether `fir-measure` is in the path of a single-output chirp, and whether `saveFile2` accepts a different filter
   per output (a multi-channel blob).
3. What the outputs carry while a profile switch is in progress, and whether the unit mutes around it.
4. What bypass the unit generates on import when the document has none, for filters other than the factory one.
5. Whether per-output delays and trims apply in setup mode, and how the delay relates to the reported zero padding.
6. The longest FIR the unit accepts.
7. Limiter or protection settings of any kind.
8. Whether a mono sub or any bass management exists in the unit: an input-to-output matrix, a sub mode, a sum.
9. The profile the unit selects at power-up.

About DEQX's app and the profile it makes:

10. The speaker and crossover objects for a multi-way speaker: the `speakers[]` and `xovers[]` arguments of
    `saveStereoFile` (`chs` with more than one output, the crossover's `data`, `profile {title, tw, xf}`), and the
    `xover` field of the exported profile. Only their single-driver forms are known
    (`docs/API-MAP.md` §12.5).
11. What the installed FIR looks like per output: band-passes, their slopes, where the lobes sit, the latency, and
    whether correction and crossover are one filter.
12. What the installed **bypass** holds per output.
13. How the stock wizard restricts a sweep per driver: what it writes to `fir-measure` before a tweeter chirp when a
    crossover exists, whether the tweeter is ever chirped alone, and at what level relative to Master.
14. How it names and stores things: the `single` prefix is known for one driver; the multi-driver measurement, the
    speaker item and the system item are not. Which files appear in the profile directory.
15. Trims, delays and polarity after the wizard: what the profile's `mixerAlsa` and `firDelays` hold.
16. Whether the wizard offers subs or bass management at all, and what it then sends.
17. The `measurementChannels` and `xoverFreqs` it writes in `saveMeasuredData` (they were `[2]` and `[]`).

### 7.2 The capture procedure

This needs no multi-way speakers. It follows the method of the first recording (a single-driver-per-side
calibration on 2026-11-08, whose unit-side findings are `docs/API-MAP.md` §12): the owner of a unit uses the stock
setup page by hand while what the page and the unit exchange is recorded. The repository holds no recorder for an
interactive session (`tools/probe/capture.mjs` is passive: it loads a page and clicks nothing), so the record is
the browser's own: developer tools open on the setup page, the network log kept across navigations, WebSocket
frames included, saved as a HAR at the end. What the record must have: binary request and response bodies (not
placeholders), which socket each frame belongs to (the page opens several to :9000 and call ids collide between
them), and a time for each step. A capture holds the owner's login tokens until redacted; it stays in `captures/`,
which git ignores, and is never quoted in documents.

Before starting:

1. Note the active profile, bypass state and Master (`odx status`). Note the trims and delays.
2. **Leave only a passive full-range pair connected** (on outputs 2 and 3). Outputs 0, 1, 4, 5, 6 and 7 have
   nothing plugged in, or their amplifiers are off. The passive speakers on 2 and 3 are full-range and safe with any
   band the wizard sends them.
3. Master low. The wizard's chirp level is the Master volume; the first recording measured well at −32 dB, and for
   this one the acoustic result does not matter, so lower is fine.
4. Do not have the gateway run a measurement or a comparison meanwhile. Leave it running: it sees Mode, Master and
   profile changes on :9001, which happen outside the setup page and so are not in its network log.
5. Start a meter recording for the length of the session (`tools/probe/meters.py <out.json> <seconds> <unit-ip>`,
   read-only on :9002). With
   nothing connected, the eight output levels show which outputs carry signal during each chirp, which answers
   unknowns 1 and 13 without a driver at risk. (That the meters read after the FIRs is assumed from their name,
   `updateFIRLevels`; the first minutes of the recording will show whether it is so.)

The run:

6. Put the unit in setup mode, open DEQX's setup page with the network log recording **before logging in**, log in.
7. Measure Drivers, left side: chirp the bass driver, then the mid, then the high, writing down the time of each.
   Upload under a **new name** (at least four characters; not an existing profile's). If the
   page refuses a chirp, note what it said: the refusal is data.
8. Create a Crossover: choose the measurement, create a three-way crossover with ordinary values, both types if time
   allows (linear phase and Linkwitz-Riley), process, name the speaker, upload.
9. Repeat for the right side, or let the wizard reuse the left if it offers to.
10. Create a System: select the speakers, run the in-room chirp per side, name the system with a **new profile
    name**, upload, and select the item so that the profile is installed. The page switches the unit to it.
11. A two-way run as well if time allows, noting which output groups the wizard uses for a two-way.
12. Look for anything about subwoofers or bass management in the pages and click through it without installing.
13. Save the network log (HAR, with content), then stop recording.

Afterwards, still with only 2 and 3 connected:

14. Leave setup mode; check that Mode left calibration (it has stuck once; selecting a source cleared it,
    `docs/API-MAP.md` §3.6) and set Master by hand.
15. Export the new profile (`odx profile export`), and read its bypass form and its delays. `tools/firdump` prints
    what each output holds. These are reads.
16. Read `fir-measure` back (`getProfileFirWavWithManualDelays("fir-measure")`, `docs/API-MAP.md` §12) once after
    the session.
17. Switch back to the profile noted in step 1, restore Master, trims and delays, and check them. Keep the test
    profile until the analysis is written, then delete it.
18. Move the capture into `captures/`, redact all auth headers and tokens, and add what it shows about the unit to
    `docs/API-MAP.md` §12. Only the unit's side goes there: RPC names, argument shapes, what the installed files
    hold. Nothing of the vendor's cloud or its page's code.

Unknowns 3, 4, 6 and 9 need small experiments of their own rather than the wizard: a profile switch while the meters
record; an import of a harmless band-limited document without a bypass, then a read of the bypass the unit made; an
import of a longer filter under a new name; a power cycle. All can be done with only outputs 2 and 3 connected.
Each is a write to a unit, so it is tried first on a unit whose owner chose to, with the write class enabled on
purpose (`serve --writes`; `docs/DESIGN.md`, "Rules" and "Write classes"): no write reaches a unit by default.

## 8. Phases and effort

Sizes: S is days, M a week or two, L several weeks, for someone who knows the code.

| # | Phase | Done means | Size | Without hardware? |
|---|---|---|---|---|
| 0 | **Close today's holes** (1.4) — **done 2026-11-15**, decisions in 1.4 | 6/7 can carry a filter only if it passes a tweeter rule; the import's bypass is never a pass-through on a protected output; tests for both | S | Yes |
| 1 | **Capture** (section 7) | The findings are in `docs/API-MAP.md` §12; the unknowns of 7.1 are each answered or marked still open with the reason | S for the session at the unit, M for the analysis | Needs the unit, not multi-way speakers |
| 2 | **Model and read-only display** | Layout file, its validation, API and CLI; profiles shown per driver; a stock multi-way profile's filters drawn per output with its electrical sum; rules derived from the layout replace the fixed 6/7 rule everywhere, with no layout meaning today's behaviour exactly | M | Yes |
| 3 | **Design** | Crossover targets, per-driver correction, alignment, predicted sum, crossover-only bypass; previews through the API; checked against simulated drivers and, if the capture gives them, against the crossover filters a stock profile exported from the unit holds | L | Yes |
| 4 | **Measurement** | Identification, per-driver sweeps by the playback route with mutes and a guaranteed way back, near-field and gated joined, summed verification; every hard rule of 4.2 refused in the gateway with tests | L | Mostly: the fake unit and simulated drivers cover the logic; levels, mutes and timing on the real unit do not |
| 5 | **UI** | Layout, Crossover, Measure drivers, Verify inside Tune › Speaker; the passive case unchanged | L | Yes |
| 6 | **Validation with real drivers** | A contributor with an active system (capacitors on the tweeters) runs the whole flow at low level; the prediction and the verification agree within stated tolerances; every rule in section 6 exercised once on purpose | M, and it will send work back to 3 and 4 | No |
| 7 | Subs and bass management beyond stereo subs | Depends on unknown 8 | unknown | — |

**Simulated drivers.** Phases 2 to 5 can be tested without a speaker: a driver is a band-pass with a delay, a
level and a little ripple; a simulated mic sums the drivers through the designed filters. The tests then assert what
matters: the sum meets the target, the delays found equal the delays put in, a flipped driver gives the notch, and
no test signal ever contains energy below a driver's `minHz`. The gateway's fake unit
(`internal/gateway/fakeunit_test.go`) and the measurement fake (`internal/measure/measuretest`) are where that goes.

**What cannot be tested without hardware:** what the unit does during a profile switch; that mutes and trims act
where and when we think; that the level caps are sane for real amplifiers; the acoustic sum off the design axis;
whether pre-ringing at a given slope is audible. Phase 6 cannot be simulated, and nothing before it should be
described as supporting multi-way speakers.

## 9. Open questions

Who can answer: **capture** (section 7.2), **experiment** (a small deliberate test on a unit, no multi-way speakers
needed), **maintainers**, **DEQX**, **contributor** (someone with an active system).

1. What does `fir-measure` hold on unnamed outputs and after a wipe? *Capture (meters and readback).*
2. Is `fir-measure` in the path of single-output chirps, and can it hold a different filter per output? *Capture,
   then experiment.*
3. What do the outputs carry during a profile switch? *Experiment (meters); DEQX for the intended behaviour.*
4. What bypass does the unit generate when an imported document has none? *Experiment.*
5. Do per-output delay and trim apply in setup mode; what is the zero padding the unit reports per channel?
   *Experiment; DEQX.*
6. What is the longest FIR the unit accepts, and does a longer one change latency or load? *Experiment; DEQX.*
7. Does the unit have a limiter or any driver protection, and where is it set? *DEQX; capture if the wizard shows
   one.*
8. How does DEQX's app describe a multi-way speaker to the unit (`speakers`, `xovers`, `xover`, `chs`)? *Capture.*
9. Can the unit sum left and right into one output (mono sub), or route an input to an arbitrary output? *DEQX;
   capture if the wizard offers subs.*
10. What does the stock bypass of a multi-way profile hold per output? *Capture.* (Static reading says the crossover
    alone.)
11. How does the stock wizard protect a tweeter during its own chirp, given that its client-side protection sends
    nothing? *Capture (meters); DEQX.*
12. Which output groups does the wizard use for a two-way: bass and high, or bass and mid? *Capture.*
13. Which profile is active after a power cycle? *Experiment; any owner of a unit may already know.*
14. Are the :9002 output meters after the FIRs, so that they show what each output carries? *Capture (first
    minutes).*
15. Is 42.7 ms of latency acceptable for linear-phase crossovers at sub frequencies, or must the low crossovers be
    minimum phase? *Each user for their own use; contributor for a general default.*
16. At what slopes and frequencies is a linear-phase crossover's pre-ringing audible on real drivers off axis?
    *Contributor.*
17. What default `minHz` margins and level caps per driver kind are sane across real amplifiers and drivers?
    *Contributor; they should stay conservative and user-set.*
18. Does the playback route (4.3) time well enough through the DEQX's streamer for gated per-driver measurements,
    or does it need the wired output? *Experiment with the passive pair.*
19. Should the layout also be written into the profile's `xover` field so DEQX's own pages show it? *After the
    capture; DEQX.*
20. Driving the measurement server and writing profiles for active systems from a published tool: to be confirmed
    with DEQX before multi-way ships. *Maintainers, with DEQX.* (odx contains no client for DEQX's cloud: every
    filter it installs is designed locally.)
