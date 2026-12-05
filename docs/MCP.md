# odx for AI assistants (MCP)

odx has a Model Context Protocol (MCP) server, so an AI assistant such as Claude can work with a DEQX Pre-8 through
the odx gateway: read its state, look at measurements and analyse them, propose a room EQ or a speaker correction,
and, when you allow it, change settings and run measurements.

This guide is for the person connecting an assistant, and for the assistant itself: the server offers it as the
resource `odx://docs/mcp`.

## What it is good for

- "What is my unit doing right now?" (volume, input, profile, EQ, firmware, levels)
- "Look at my seat measurements and tell me what the room does below 300 Hz."
- "Propose a room EQ and show me what it would change", then, after you agree, "apply it".
- "Compare these two profiles blind and keep score."
- "Measure both speakers at the seat and tell me whether the result is within tolerance."

Every tool is a thin wrapper over the gateway's own HTTP API, the same one the web UI and the command line use. So
every safety rule of the gateway applies to an assistant unchanged: the write classes, the volume ceiling, the
sweep rules and the checks on uploaded filters. A refused call comes back as a tool error that names the HTTP
status and the gateway's reason.

## Connecting an assistant

`odx serve` must be running. There are two ways in.

**Over HTTP.** The gateway serves MCP (Streamable HTTP) at `/mcp`, on the same port as the web UI:
`http://<host>:7341/mcp`. Each request stands alone, so a gateway restart needs no reconnect. Start the gateway
with `--mcp off` to remove the endpoint.

**Over stdio.** `odx mcp` is an MCP server on stdin and stdout for clients that start servers as subprocesses. It
calls a running gateway: the one at `$ODX_GATEWAY`, or `--gateway URL`, or `http://127.0.0.1:7341`.

### Claude Code

```sh
# over the network, straight to the gateway
claude mcp add --transport http odx http://192.0.2.20:7341/mcp

# or as a subprocess on the machine that runs the gateway (read-only)
claude mcp add odx -- odx mcp

# with the write tools the gateway allows, against a gateway on another machine
claude mcp add odx-rw --env ODX_GATEWAY=http://192.0.2.20:7341 -- odx mcp --mcp full
```

### Claude Desktop

In `~/Library/Application Support/Claude/claude_desktop_config.json` (macOS):

```json
{
  "mcpServers": {
    "odx": {
      "command": "/full/path/to/odx",
      "args": ["mcp"],
      "env": { "ODX_GATEWAY": "http://127.0.0.1:7341" }
    }
  }
}
```

Write the full path of the `odx` binary (after `make install` it is `.local/bin/odx` in your home directory):
Desktop does not start servers with your shell's `PATH`. Add `"--mcp", "full"` to `args` for the write tools the
gateway allows.

### Any other MCP client

Use the Streamable HTTP URL, or run `odx mcp` as a stdio server. The server's name is `odx`.

## What an assistant may do: `--mcp` and `--writes`

Two settings decide which tools exist. A tool that is not allowed is not listed at all, so an assistant cannot
call it or plan with it.

**`--mcp read` (the default)** offers only the read-only tools: state, meters, logs, measurements, analysis, and
the previews of room EQ and corrections. Nothing can be changed.

**`--mcp full`** adds write tools. Set it on `odx serve` for the `/mcp` endpoint, and on `odx mcp` for the stdio
server; each has its own setting.

**`--writes` on `odx serve`** then limits the write tools to the classes of writes the gateway allows. It defaults
to `none`. A tool is offered only when every class it needs is allowed:

| Class | Tools that need it |
|---|---|
| `level` | `odx_volume_set`, `odx_volume_step`, `odx_mute_set`, `odx_source_set`, `odx_measure_sweep`, `odx_measure_auto`, `odx_validate_now` |
| `stream` | `odx_play`, `odx_play_stop`, `odx_stream_control`, `odx_measure_auto`, `odx_validate_now` |
| `tone` | `odx_eq_set`, `odx_eq_clear`, `odx_eq_sets_use`, `odx_eq_off`, `odx_eq_on`, `odx_undo`, `odx_trim_set`, `odx_polarity_set`, `odx_delay_set`, `odx_roomeq_apply`, `odx_import_eq_text` |
| `profile` | `odx_profile_use`, `odx_profile_bypass`, `odx_profile_rename`, `odx_profile_duplicate`, `odx_profile_delete`, `odx_profile_import`, `odx_correct_install`, `odx_import_fir` |
| `measure` | `odx_setup_mode`, `odx_measure_sweep`, `odx_measure_stop`, `odx_measure_auto`, `odx_validate_now`, `odx_live_start`, `odx_live_stop`, `odx_compare_create`, `odx_compare_select`, `odx_compare_trim` |

Some tools are on more than one row: a sweep on the unit is `measure` and also `level`, because it sets the volume
for the sweep. `odx_play` and `odx_live_start` can need more depending on what they are asked to do (a test signal
is `measure`, a volume for it is `level`); the gateway then refuses the call and names the classes it lacks.

The other write tools change only the gateway's own files (measurements, groups, EQ sets, calibrations, notes and
favourites, a comparison's ratings and answers). They come with `--mcp full` whatever `--writes` says.

Examples:

| Gateway started with | An assistant gets |
|---|---|
| `odx serve` | The read-only tools |
| `odx serve --mcp full` | Also the tools that change only the gateway's own files |
| `odx serve --mcp full --writes level,tone` | Also volume, input and EQ tools; no profile, playback or measuring tool |
| `odx serve --mcp full --writes all` | Every tool |

The stdio server asks the gateway which classes it allows. If it cannot ask, it offers no tool of any class and
says so on stderr.

## The tools, by task

In the "Needs" column: **read** tools are always there. **full** tools need `--mcp full` and change only the
gateway's own files. A class name means `--mcp full` and that class in `--writes`.

Each tool's own description and schema carry the details: units, ranges, defaults.

### See what the unit is doing

| Tool | Needs | What it does |
|---|---|---|
| `odx_state` | read | Volume and its ceiling, mute, input, profile, trims, delays, EQ, and which write classes are on |
| `odx_unit_status` | read | Firmware, sample rate, voltages, temperatures, fan |
| `odx_meters_snapshot` | read | One reading of the input and output level meters |
| `odx_diag_list`, `odx_diag_read` | read | The unit's diagnostic logs: the list, and one log's text |

### Volume and inputs

| Tool | Needs | What it does |
|---|---|---|
| `odx_volume_set` | level | Set the Master volume in dB. Refused above the ceiling |
| `odx_volume_step` | level | Raise or lower the volume by a number of dB |
| `odx_mute_set` | level | Mute or unmute |
| `odx_source_set` | level | Select an input |
| `odx_source_rename` | full | Give an input a name of your own, kept on the gateway |

### Profiles

| Tool | Needs | What it does |
|---|---|---|
| `odx_profile_list` | read | The profiles on the unit and the active one |
| `odx_profile_export` | read | Read a profile from the unit as a file that can be imported again |
| `odx_profile_use` | profile | Make a profile active |
| `odx_profile_bypass` | profile | Switch the active profile between its corrected and bypass versions |
| `odx_profile_duplicate` | profile | Copy a profile |
| `odx_profile_rename` | profile | Rename a profile |
| `odx_profile_delete` | profile | Delete a profile. Permanent |
| `odx_profile_import` | profile | Create a profile from an exported file, after the filter checks |

### Parametric EQ

| Tool | Needs | What it does |
|---|---|---|
| `odx_eq_get` | read | The active profile's EQ bands, and whether the EQ is switched off |
| `odx_peq_limits` | read | The limits every band must stay within |
| `odx_eq_set` | tone | Replace the EQ bands |
| `odx_eq_clear` | tone | Remove every band |
| `odx_eq_off`, `odx_eq_on` | tone | Switch the EQ off (its bands are kept aside) and on again |
| `odx_import_eq_text` | tone | Load bands from a REW or Equalizer APO filter text |
| `odx_undo` | tone | Put back the profile and EQ from before the last EQ or profile-select write. One level |
| `odx_eq_sets_list` | read | The EQ sets saved on the gateway |
| `odx_eq_sets_save` | full | Save bands as a named set |
| `odx_eq_sets_rename`, `odx_eq_sets_forget` | full | Rename or delete a saved set |
| `odx_eq_sets_use` | tone | Write a saved set to the unit |

### Output trims, polarity and delays

| Tool | Needs | What it does |
|---|---|---|
| `odx_trim_set` | tone | One output's trim and mute |
| `odx_polarity_set` | tone | Invert or restore one output's polarity |
| `odx_delay_set` | tone | One output's delay |

### Take a measurement

| Tool | Needs | What it does |
|---|---|---|
| `odx_setup_mode` | measure | Enter or leave the unit's setup mode, which sweeps on the unit need. It mutes the music |
| `odx_measure_sweep` | measure, level | Run a sweep on the unit, recorded by the unit's own microphone |
| `odx_measure_stop` | measure | Stop a running sweep |
| `odx_capture_devices` | read | The audio inputs of the gateway's computer, and the one it records from |
| `odx_capture_test` | read | Record a moment from that microphone and report its level |
| `odx_measure_auto` | measure, stream, level | Play a sweep through the unit's streamer and record it with the gateway's microphone |
| `odx_sweep_info` | read | Describe the sweep file odx generates, for measuring with any microphone and player |
| `odx_measure_recording` | full | Turn a microphone recording of that sweep into a stored measurement |
| `odx_import_measurement` | full | Store an impulse response from a WAV file as a measurement |
| `odx_mic_cal_list` | read | The stored microphone calibration files |
| `odx_mic_cal_add`, `odx_mic_cal_remove` | full | Add or delete a calibration file |

### Find and manage stored measurements

| Tool | Needs | What it does |
|---|---|---|
| `odx_measure_list` | read | Every stored measurement, and whether a sweep is running |
| `odx_measurements_find` | read | Measurements by the profile, EQ set, purpose, tag or time they were taken with |
| `odx_measure_show` | read | One measurement with its frequency response |
| `odx_measure_export` | read | A measurement's impulse response as a WAV file |
| `odx_measure_rename` | full | Rename a measurement |
| `odx_measure_archive` | full | Hide a measurement from lists, or bring it back. Nothing is deleted |
| `odx_measure_delete` | full | Delete a measurement. Permanent |
| `odx_measure_groups_list` | read | Groups of measurements taken at several microphone positions |
| `odx_measure_group_average` | read | A group's average response per side, with how much the positions disagree |
| `odx_measure_group_rename` | full | Rename a group |

### Analyse a measurement

All read-only. Most can simulate an EQ on the measurement first.

| Tool | What it shows |
|---|---|
| `odx_analysis_response` | Frequency response, smoothed |
| `odx_analysis_detail` | Phase, group delay and step response |
| `odx_analysis_waterfall` | How each frequency decays over time |
| `odx_analysis_spectrogram` | Level over time and frequency |
| `odx_analysis_decay` | Decay times per band |
| `odx_measure_distortion` | Harmonic distortion |

### Room EQ

| Tool | Needs | What it does |
|---|---|---|
| `odx_roomeq_preview` | read | Propose EQ cuts for the room's bass modes from sweeps taken at the seat |
| `odx_roomeq_apply` | tone | Write that proposal to the EQ |

### Speaker and in-room correction

| Tool | Needs | What it does |
|---|---|---|
| `odx_correct_preview` | read | Design a correction filter from measurements and show the predicted result |
| `odx_correct_install` | profile | Install that design on the unit as a new profile |
| `odx_import_fir` | profile | Install a filter from a WAV file as a new profile |

### Check the result

| Tool | Needs | What it does |
|---|---|---|
| `odx_validate_now` | measure, stream, level | Measure both sides at the seat through what is playing now |
| `odx_validate_report` | read | Compare such measurements with the target and the prediction, band by band |

### Play test signals and music, and measure while music plays

| Tool | Needs | What it does |
|---|---|---|
| `odx_play_status` | read | What the gateway is playing through the streamer, and the level ceilings |
| `odx_music_list` | read | One folder of the gateway's music folder |
| `odx_play` | stream (and more for a test signal or a volume) | Play a sweep, pink noise, a tone or a track through the unit's streamer |
| `odx_play_stop` | stream | Stop it and put the unit's input and volume back |
| `odx_stream_status` | read | What the unit's streamer is playing |
| `odx_stream_control` | stream | Play, pause, stop, next or previous on the unit's streamer |
| `odx_live_start` | measure (and more to play a track or set a volume) | Measure the room's response while a track plays |
| `odx_live_status` | read | The live measurement's curves, per profile or EQ switched to while it runs |
| `odx_live_stop` | measure | End it and store the results as measurements |

### Listening comparisons

| Tool | Needs | What it does |
|---|---|---|
| `odx_compare_list`, `odx_compare_show` | read | The comparison in progress and recent ones; one comparison |
| `odx_compare_create` | measure | Start a level-matched comparison of two to four options: labelled, blind or ABX |
| `odx_compare_select` | measure | Play one of the options |
| `odx_compare_trim` | measure | Adjust one option's level by hand |
| `odx_compare_rate` | full | Record the listener's rating of an option |
| `odx_compare_abx_start`, `odx_compare_answer` | full | Start ABX trials on a pair; record an answer |
| `odx_compare_end` | full | Finish and reveal which was which |
| `odx_compare_abandon` | full | Drop a comparison without a reveal |

While a blind or ABX comparison runs, the state tools hide the profile, EQ and volume that are playing, so an
assistant cannot give the answer away.

### Notes and favourites

| Tool | Needs | What it does |
|---|---|---|
| `odx_prefs_get` | read | Favourites, notes and the inputs' own names |
| `odx_favourite_set` | full | Mark or unmark a profile or EQ set as a favourite |
| `odx_note_add`, `odx_note_edit`, `odx_note_delete` | full | Dated notes on a profile, EQ set, comparison or measurement |
| `odx_notes_orphans_clear`, `odx_notes_orphan_restore` | full | Notes left behind by deleted items: delete them, or attach them to an item |

### Not available over MCP

Auditioning a filter before installing it, restore points, and the settings of odx's network player are in the web
UI and the command line only.

## Resources and prompts

| Resource | What it is |
|---|---|
| `odx://state` | The unit's state, as JSON |
| `odx://measurements` | The stored measurements, as JSON |
| `odx://docs/mcp` | This guide |
| `odx://docs/design` | The gateway's design notes, HTTP API and rules |
| `odx://measurements/{id}/impulse.wav` | A measurement's impulse response |
| `odx://profiles/{name}/export.json` | A profile export |

Two prompts guide a review: `room-eq-review` (analyse seat sweeps and review the proposed cuts) and
`speaker-correction-review` (check speaker measurements and preview a correction). Both stop before writing
anything.

**Large results.** Curves are thinned and rounded to 4 significant digits so they fit in a conversation. Each
analysis tool takes a parameter for more points. Impulse responses and profile exports come as resource links
unless asked for inline.

## Worked examples

**1. "What does my room do in the bass?"** Works on a read-only gateway.

1. `odx_measure_list`, to find the newest whole-side sweeps taken at the seat.
2. `odx_analysis_response {id, fullRecord: true, smooth: 0.167}` for each side.
3. `odx_analysis_decay {id, fraction: 3}` to see which bands ring.
4. `odx_roomeq_preview {left, right}` to see what a room EQ would cut.

The assistant reports the modes it found and what the proposal would do. Nothing is changed.

**2. "Apply that room EQ, and let me go back."** Needs `--mcp full --writes tone`.

1. `odx_eq_sets_save {name: "before room eq"}` keeps the bands that are on the unit.
2. `odx_roomeq_apply {left, right}` writes the cuts.
3. `odx_analysis_response {id, eq: "unit"}` shows the measurement through the new EQ.
4. To go back: `odx_eq_sets_use {name: "before room eq"}`, or `odx_undo`.

**3. "Measure both speakers at my seat and check the result."** Needs `--mcp full --writes measure,stream,level`,
ffmpeg, and a microphone on the gateway's computer.

1. `odx_capture_test`, to confirm the microphone is heard.
2. `odx_validate_now`. The unit switches to its streamer, plays a sweep per side, and goes back to its input and
   volume. The result names the two new measurements.
3. `odx_validate_report {left: [id], right: [id]}` with those IDs.

**4. "Is the corrected profile really better? Test me blind."** Needs `--mcp full --writes measure`.

1. `odx_profile_list`.
2. `odx_compare_create {mode: "blind", contenders: [{profile: "my_speakers"}, {profile: "my_speakers", bypass: true}]}`.
3. `odx_compare_select {id, label: "1"}` and `{id, label: "2"}` as the listener asks.
4. `odx_compare_rate {id, label, rating}` for each.
5. `odx_compare_end {id}` reveals which number was which.

## Safety notes

- **Ask before you write.** An assistant should preview first (`odx_roomeq_preview`, `odx_correct_preview`), say
  what it would change, and ask before any tool that changes the unit. Tools that overwrite or delete something
  are marked destructive in their annotations.
- **Deleting a profile is permanent.** Export it first with `odx_profile_export`.
- **Volume.** Volumes are Master attenuation in dB: 0 dB is full scale, and typical listening is far below it. The
  gateway refuses anything above its ceiling, which `odx_state` reports as `maxVolumeDb` (`--max-volume`, −30 dB
  unless the gateway was started with another).
- **Sweeps and test signals are audible.** Start low and raise the level only if the microphone reading is too
  quiet. They are capped at the sweep and noise ceilings (`odx_play_status`).
- **Setup mode mutes the music.** Always leave it (`odx_setup_mode {on: false}`) when measuring is done.
- **Tweeter outputs.** Outputs are numbered 0 to 7. Outputs 6 and 7 are the tweeter outputs: they are never swept,
  and a filter for them is installed only if it is a high-pass (at least 20 dB down below 500 Hz and 30 dB down
  below 200 Hz). `fullRangeOnHighOutputs` lifts that rule. Set it only when the user confirms that those outputs
  drive full-range speakers, never to get a filter past the check.
- **No login.** The gateway answers anyone on the local network, which is why both `--mcp` and `--writes` start at
  their safest values. Requests from a web page on another site are refused.
