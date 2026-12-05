# odx — Open DSP eXplorer

odx is an open controller and measurement toolkit for the DEQX Pre-8 preamplifier and DSP: one program that gives
you a fast web UI, a command line and an MCP server for AI assistants, for volume, inputs, profiles and EQ,
measurements, speaker and room correction, and level-matched listening comparisons. It is for Pre-8 owners who are
comfortable with a terminal and want to see and control what their unit does.

odx is not affiliated with or endorsed by DEQX. DEQX is a trademark of its owner; the name is used here only to say
which hardware odx works with.

![The Room EQ page: a measured response at the listening seat with one EQ band](docs/img/room-eq.png)

The screenshots on this page come from odx's test gateway with made-up data (`node web/test/screenshots.mjs`).

## Safety first

odx talks to a real preamp that sits in front of your amplifiers and speakers. Read this section before you turn
anything on.

**A fresh install is read-only.** `odx serve` shows the unit's state and lets you look at everything, but makes no
write to the unit or its streamer until you start it with `--writes`. A refused write never reaches the unit: the
gateway answers HTTP 403 and names the class that is off, and the web UI greys the control out and says why.

**What a fresh install opens on your network.** Read-only means odx changes nothing on the unit. It does not mean
odx is closed:

- `odx serve` listens on every network interface, HTTP on port 7341 and HTTPS on 7342, with no login. Anyone on
  your network can open the UI and read what it shows: the unit's state, its diagnostic logs, and the measurements
  and notes odx has stored. They can also change odx's own stored data (notes, favourites, saved EQ sets, stored
  measurements), which lives on the computer odx runs on and never touches the unit. `--listen 127.0.0.1:7341`
  keeps it to that computer, and an empty `--tls-listen ""` turns HTTPS off.
- The MCP endpoint at `/mcp` is on, with read-only tools (`--mcp off` removes it).
- The Roon extension is on: odx looks for a Roon Core on the same computer and, if one answers, asks to register as a
  read-only extension (`--roon off` disables it).

None of these writes to the unit. Writes, the network player and the wireless output stay off until you ask for
them.

**`--writes` names what odx may change.** It takes `none` (the default), `all`, or a comma list of five classes:

| Class | What it allows |
|---|---|
| `level` | Master volume, mute, input selection |
| `stream` | Playback through the unit's streamer and through odx's own network player |
| `tone` | Parametric EQ, output trims, mutes and polarity, delays, applying a room EQ, undo |
| `profile` | Selecting and bypassing profiles; importing, renaming, duplicating and deleting profiles on the unit; installing a correction; auditioning one |
| `measure` | Setup mode, sweeps, test signals, live measurement, comparisons (they switch what plays), restore points |

Some actions need more than one class. A sweep on the unit needs `measure` and `level`, because it sets the volume
for the sweep. Start with the smallest set that does what you want, for example `--writes level`.

**Volume and sweep ceilings.** The gateway refuses any Master volume above `--max-volume`. The default is
**−30 dB**, low on purpose: raise it to what is loud but safe on your system. Sweeps stay at or below `--max-sweep`
(default −20 dB) and pink noise and tones at or below `--max-noise` (default −25 dB). Neither can exceed
`--max-volume`, so with the defaults all three are −30 dB.

**Tweeter protection.** odx numbers the outputs 0 to 7 (the unit's 1 to 8). Outputs 6 and 7 are the unit's high
(tweeter) outputs.

- Setup-mode sweeps never play on outputs 6 and 7, and the measurement filter is never loaded onto them.
- Every filter odx uploads (a profile import, a filter from a WAV, a correction it designed) is checked first. On
  outputs 6 and 7 it must be a high-pass: at least 20 dB down below 500 Hz and at least 30 dB down below 200 Hz. A
  filter must also have at most 4096 taps and no more than +12 dB of gain. A filter that fails is refused and
  nothing is written.
- You can raise the 500 Hz edge to your tweeters' real protection frequency (`--tweeter-protect-hz`). The one way
  to lift the rule is to state that outputs 6 and 7 drive full-range speakers (`--full-range-on-high-outputs`).
  Never use it to get a tweeter filter installed.
- The corrections odx designs never go on outputs 6 or 7.
- These rules know only about outputs 6 and 7. If you run an active multi-way system with drivers behind a
  crossover on other outputs, odx does not know your wiring and cannot protect those drivers. See
  [docs/MULTIWAY.md](docs/MULTIWAY.md).

**Keep a profile export before you experiment.** Exporting only reads the unit, so it works on a read-only
gateway:

```
odx profile ls
odx profile export NAME          # writes NAME.deqx-profile.json
```

Keep the files somewhere safe. A deleted profile cannot be undone; an exported one can be imported again.

**Other things to know.**

- odx offers only specific, checked operations. The unit's file-writing, factory-reset and calibration methods are
  not reachable from it. Calibration stays in DEQX's own setup app.
- The gateway has no login, so once you allow writes, anyone on your network who opens the UI can use them. Other
  web pages cannot: writes must come from the gateway's own page, opened by IP address, `localhost` or this
  computer's `.local` name (add other names with `--allowed-host`).
- The unit's own streamer sets the unit's volume when it starts playing. odx guards against that, and its wireless
  output stays off until you pass `--wireless-out`. Details: [docs/STREAMER.md](docs/STREAMER.md), "Safety".
- This is young software that talks to firmware with no published interface. Keep the volume low when you try
  something new.

## Working with an AI agent

odx is built to be driven by an AI agent as much as by hand. The gateway has an MCP server with about a hundred
tools that cover what the web UI and the command line do: reading the unit, analysing measurements, proposing room
EQ and speaker corrections, running measurements and keeping score in blind comparisons. You say what you want in
plain language and the agent calls the tools. For example:

- "What is my unit doing right now?"
- "Look at my seat measurements and tell me what the room does below 300 Hz."
- "Propose a room EQ and show me what it would change." Then, once you agree: "apply it, and keep a way back."
- "Is the corrected profile really better? Test me blind."

Connect an agent (Claude Code shown here; any MCP client works):

```sh
claude mcp add --transport http odx http://localhost:7341/mcp
```

**The agent works inside the same limits as you.** Every tool goes through the gateway's own API, so the write
classes, the volume ceiling, the sweep rules and the checks on uploaded filters apply to it unchanged. Out of the
box an agent can only read and analyse. It gets write tools only when you start the gateway with `--mcp full`, and
then only for the classes `--writes` allows. A sensible way to work: let the agent look, measure and propose on a
read-only gateway, read its proposal, then allow the one class the change needs.

[docs/MCP.md](docs/MCP.md) has the setup for other clients, every tool by task, and worked examples.

## Requirements

- **macOS or Linux** on a computer near the unit. macOS is where odx has been used. Linux (amd64 and arm64, such as a
  Raspberry Pi) is supported with a caveat: see "Linux" below.
- **A DEQX Pre-8** on the same network. odx has been tested on one Pre-8 driving a passive stereo pair on outputs
  2 and 3 (the unit's 3 and 4). The Pre-4 is untested, and so are active multi-way setups.
- **Go 1.27.2 or newer** to build.
- **Optional: ffmpeg**, for recording a microphone plugged into the computer, decoding music files, and the network
  player (macOS: `brew install ffmpeg`; Linux: your distribution's package, e.g. `sudo apt install ffmpeg`). Without
  it those features say they are unavailable and the rest works.
- **Optional: go-librespot**, only for Spotify Connect (macOS: `brew install go-librespot`; Linux: a release from
  [its project](https://github.com/devgianlu/go-librespot), on the `PATH`, such as in `/usr/local/bin`). odx runs
  it as a separate program.
- A measurement microphone if you want to measure: the one plugged into the unit, or a USB microphone such as a
  miniDSP UMIK-1.

### Linux

**Linux support is built and unit-tested but has not been run on real Linux hardware against a real unit.** What
that means exactly:

- odx builds for Linux on amd64 and arm64, and its Go tests pass in a Linux container.
- The parts that differ from macOS are written from the systems' documentation and tested against stand-ins: the
  sound cards are read from `/proc/asound` (tested with hand-written files), the microphone is recorded with
  ffmpeg's ALSA input and the wired output played with `aplay` (tested with stand-in programs; the real ones were
  only checked to accept the same arguments, on ALSA's `null` device), and the always-on service is a systemd user
  unit (tested with a stand-in `systemctl`; real systemd was only asked to verify the unit file).
- Nobody has yet connected it to a Pre-8, recorded a microphone or played to an audio device on Linux. Expect rough
  edges there, and please report what you find.

What Linux needs beyond the list above:

- **alsa-utils** (`aplay`) for the network player's wired output, and **curl** for `make install`. Both are usually
  there already.
- The microphone and the wired output are opened as ALSA devices, directly. While another program (or PipeWire or
  PulseAudio on its behalf) is using the same device, odx cannot open it and says so.
- A user that may use sound devices. A logged-in desktop user can. A service on a machine nobody is logged into
  (a headless Raspberry Pi) usually needs its user in the `audio` group.

What is different from macOS: comparisons are stored as a file only your user can read, not encrypted (there is no
keychain to hold a key); and the computer is named in the UI by its host name.

## Install

```
git clone https://github.com/fim/odx.git
cd odx
make build          # builds bin/odx
```

That is enough to try it, on macOS and Linux alike. To have the gateway always running, see "Always on" below.

The examples in the documentation write `odx`. Until you install it, that is `./bin/odx`; `make install` puts it
at `~/.local/bin/odx`.

## First run: a read-only UI

```
./bin/odx serve
```

Then open <http://localhost:7341> on the same computer.

- The gateway looks for the unit at `deqxy3.local`, the factory name of a Pre-8's control box, and for its streamer
  at `deqx-gen-4.local`. If yours answer elsewhere, name them: `odx serve --unit 192.0.2.10 --streamer 192.0.2.11`.
- macOS asks whether `odx` may find devices on your local network. Allow it. Until you do, the gateway cannot reach
  the unit and logs `no route to host` (System Settings › Privacy & Security › Local Network). Linux asks nothing.
- The status strip at the top shows the input, profile, EQ, volume and a connection chip. On a fresh start it also
  shows **Read-only**. You can browse every page; controls that would write are greyed out.

From another device on your network, open `http://<this-computer's-address>:7341`. The command line talks to the same
gateway:

```
odx status          # volume, mute, source, profile, and what the gateway may write
odx info            # firmware, sample rate, board voltages
odx watch           # print every change as it happens
odx help            # everything else
```

## Turning features on

Writes, the network player and the wireless output are off until you ask for them. The Roon extension, the
read-only MCP endpoint and HTTPS are on by default ("Safety first" above); each has a flag that turns it off.

**Writes.** Add `--writes` with the classes you want:

```
odx serve --writes level                  # volume, mute and input only
odx serve --writes level,tone,profile     # also EQ and profiles
odx serve --writes all --max-volume -20   # everything, with a higher volume ceiling
```

**Always on.** `make install` builds `~/.local/bin/odx` and installs a service that runs
`odx serve --listen :7341` at login and keeps it running. The installer refuses to restart the gateway while a
measurement, comparison or playback is in progress.

- On macOS the service is a launchd agent (`io.odx.gateway`), and the log is `~/Library/Logs/odx.log`.
- On Linux it is a systemd user service (`odx.service` in `~/.config/systemd/user`), and the log is the journal:
  `journalctl --user -u odx`. A user service runs while you are logged in; `loginctl enable-linger $USER` starts it
  at boot and keeps it running after you log out. The installer tells you when that is not on, and does not turn it
  on itself.

**The serve-flags file.** Extra arguments for the installed gateway go in a file called `serve-flags`, one argument
per line: `~/Library/Application Support/odx/serve-flags` on macOS, `~/.config/odx/serve-flags` on Linux. Blank
lines and lines starting with `#` are skipped. Run `make install` again after editing it. For example:

```
--writes
level,tone,profile
--max-volume
-20
--unit
192.0.2.10
```

Without a `--writes` line the installed gateway is read-only, and the installer says so.

**Network player front ends.** odx can appear on your network as a player and pass what it receives to the unit.
`--frontends` takes `off` (the default) or some of:

- `airplay` (AirPlay 1) — tested on one system;
- `slimproto` (Squeezebox, which Roon and Lyrion can play to) — tested on one system with Roon, at 96 kHz/24-bit;
  untested with Lyrion;
- `spotify` (Spotify Connect, through go-librespot) — run on one system, where Spotify refused playback for the
  one account tried, on a Family plan (a known go-librespot limitation);
- `upnp` (UPnP/DLNA renderer) — untested with a real controller.

The player is called "odx". Choose where it plays on the Play page: a wired output
(an audio device on this computer, such as the unit's USB input) or the wireless output. Needs ffmpeg, and the `stream`
class to control it. See [docs/STREAMER.md](docs/STREAMER.md).

**Wireless output.** `--wireless-out` lets the network player send its stream to the unit's own streamer over the
network instead of a cable. It also needs the `stream` class. Read the safety notes in
[docs/STREAMER.md](docs/STREAMER.md) first: the unit's streamer changes the unit's volume as it starts.

**Roon extension.** With `--roon on` (the default) odx looks for a Roon Core on the same computer and registers as a
read-only extension, so the Play page can show Roon's titles and artwork. Enable "odx" once in Roon › Settings ›
Extensions. `--roon HOST[:PORT]` names a Core elsewhere; `--roon off` disables it. Tested on one system. See
[docs/ROON.md](docs/ROON.md).

**MCP for AI assistants.** The gateway serves MCP at `http://<host>:7341/mcp`, and `odx mcp` is the same server
over stdin/stdout. Both offer read-only tools by default. `--mcp full` adds write tools, but only for the classes
`--writes` allows. `--mcp off` removes the endpoint. See [docs/MCP.md](docs/MCP.md).

**Microphone from a browser.** Browsers allow microphone input only on a secure page. The gateway also listens on
HTTPS at port 7342 with its own local certificate; on the gateway's computer itself `http://localhost:7341` works too. See
[docs/GUIDE.md](docs/GUIDE.md), "Measuring".

`odx serve -h` lists every flag.

## A tour of the pages

- **Listen** — volume with its ceiling, mute, input selection, level meters, what is playing, and what the active
  speaker correction and room EQ do.
- **Play** — odx as a network player: what is playing, the front ends, the output to the unit, and a live response
  of the room while music plays.
- **Compare** — level-matched comparisons of profiles and EQ sets: labelled, blind or ABX, with earlier results.
- **Tune** — three steps. *Speaker* measures each speaker at 1 m and designs a correction profile. *Room* measures
  at the listening seat and makes a room EQ. *Validate* measures again and checks the result against the target.
- **Library** — *Runs* (what was measured and when), *Measurements* (every stored sweep with response, phase,
  waterfall, spectrogram and decay views) and *Sound & unit* (profiles, EQ sets, output trims and delays, input
  names, microphone calibrations, notes and favourites, unit details).

| | |
|---|---|
| ![Listen: volume, ceiling, inputs and what is playing](docs/img/listen.png) | ![Compare: labelled, blind or ABX](docs/img/compare.png) |
| ![Library: a stored measurement as a waterfall](docs/img/library.png) | ![Tune: room EQ at the listening seat](docs/img/room-eq.png) |

## Where the data lives

Measurements, EQ sets, comparisons, calibrations and notes are kept on the computer odx runs on: in
`~/Library/Application Support/odx` on macOS, and in `~/.local/share/odx` on Linux (`$XDG_DATA_HOME/odx` if you set
that). Nothing is sent anywhere.

On macOS, comparisons are stored encrypted with a key odx keeps in your login keychain, so macOS may ask you to
allow that once. On Linux there is no keychain to keep a key in, so they are stored as a file that only your user
can read (mode 0600).

## More documentation

- [docs/GUIDE.md](docs/GUIDE.md) — the user guide: listening, measuring, corrections, comparisons, troubleshooting.
- [docs/MCP.md](docs/MCP.md) — connecting an AI assistant, and the tools it gets.
- [docs/STREAMER.md](docs/STREAMER.md) — the network player and its safety rules.
- [docs/ROON.md](docs/ROON.md) — the Roon extension.
- [docs/MULTIWAY.md](docs/MULTIWAY.md) — what exists and what is planned for multi-way speakers and subwoofers.
- [docs/DESIGN.md](docs/DESIGN.md) — architecture, the HTTP API and the rules the gateway enforces.
- [docs/API-MAP.md](docs/API-MAP.md) — the map of the unit's own network interface that odx is built on.

## Development

```
make test        # Go: vet and race tests against recorded fixtures and an in-process fake unit
make test-web    # UI: Node tests and headless Chrome against a mock gateway (needs Node and Google Chrome)
make cross       # builds and vets for macOS and Linux, amd64 and arm64, so neither stops compiling
```

No test talks to a unit. `make cross` compiles and runs nothing; the code for the other system is tested where you
are, against stand-ins (a fake `ffmpeg`, `aplay` and `systemctl`, and `/proc/asound` files written by hand).

## Licence

BSD 3-Clause. See [LICENSE](LICENSE). Third-party components and their licences are listed in
[THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES).
