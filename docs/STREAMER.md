# The gateway as a streamer

The gateway is a network player in its own right, built on open-source implementations and published protocol
descriptions. Where a protocol's owner publishes no specification (AirPlay 1, Spotify Connect), those descriptions
and implementations are other people's published work, named in the sections below. It uses no Roon Bridge and
does not speak RAAT. Whoever plays to it, every sample passes through the gateway, so live measurement works with
any music and both sides see what is playing.

**How far each player has been used for real** (one system, late 2026; the tests use fakes of the other side):

| Player | State |
|---|---|
| AirPlay 1 | used live on one system |
| Squeezebox (SlimProto) from Roon | used live on one system, at 96 kHz/24-bit; not tried with a Lyrion server |
| Roon extension (now-playing) | used live on one system |
| Spotify Connect | run through go-librespot on one system; Spotify refused playback for the one account tried, on a Family plan (a known go-librespot limitation) |
| UPnP / DLNA | untested with a real control point |

## Shape

```
 Roon / Lyrion ── SlimProto ─┐
 UPnP controller ─ renderer ─┤                 ┌─ wired:    an audio output of this computer (the DEQX's USB input)
 iPhone / Mac ──── AirPlay 1 ┼─► streamer.Hub ─┤
 Spotify app ───── go-librespot (sidecar) ─────┘ └─ wireless: an endless HTTP stream the DEQX's Volumio plays
                                   │
                                   └─► reference ring ─► live measurement (internal/live)
```

- `internal/streamer/streamer.go` is the contract: `Sink`, `Session`, `Format`, `Meta`, `Controls`, `Decoder`.
  Audio between a front end and the hub is always s32le interleaved stereo at the track's own rate.
- A front end reaches the gateway in one place, `serve` in `cmd/odx/main.go`, after `gateway.New`:
  `gw.RegisterFrontend(slimproto.New(gw.FrontendConfig(ctx)))`. `FrontendConfig` is the `streamer.Config` (the hub as
  `Sink`, ffmpeg as `Dec`, the player's name, the gateway's LAN address, a state directory); `RegisterFrontend` lists
  it in the API and runs it (`Run(ctx)`, started again 5 s after it ends with an error) while it is named in
  `--frontends` and not switched off by hand.
- One session at a time; the newest source wins (`ErrPreempted` for the one it replaced).
- Front ends: `internal/slimproto`, `internal/upnp`, `internal/raop`, `internal/spotify` (a supervisor for the
  go-librespot sidecar). Each takes a `streamer.Sink` and a `streamer.Decoder`; none imports the gateway.
- The hub and outputs: `internal/streamer` (hub.go, output_wired.go, output_wireless.go, decode.go, reference.go).

## Outputs (both built; one is selected at a time, kept in prefs)

- **wired**: an audio device of the gateway's computer, chosen by name. On macOS, ffmpeg's `audiotoolbox` output to
  a CoreAudio device (`ffmpeg -f audiotoolbox -list_devices true`); on Linux, `aplay` to an ALSA device
  (`/proc/asound`). Restarted when the track's rate changes so nothing is resampled when the device follows.
  Never required: with no device chosen the output is unavailable and says so.
- **wireless**: `GET /api/streamer/live.flac` (and `.wav`): one endless stream of what the hub plays, FLAC by
  default (lossless, half the bandwidth of WAV). The hub tells the DEQX's Volumio to play that URL through
  `internal/volumio`, as the test-signal player does (the call is in docs/API-MAP.md §13), and stops it when
  the session ends. The Volumio quirks apply (it buffers seconds, swallows a start, pushes its own volume;
  "Safety" and "Outputs, as found" below): the hub reports
  the measured delay so elapsed time and the live measurement stay right.
- Output delay differs by seconds between the two; `Session.Played()` accounts for it.

## Safety (with passive speakers nothing sits between the unit and the drivers; these rules are not optional)

- Nothing a network controller sends may make the system louder. Protocol volume (SlimProto `audg`, UPnP
  RenderingControl, AirPlay volume, Spotify volume) is **ignored by default** (the player reports a fixed 100 %).
  The listener may choose "follow downward": it then attenuates digitally, never above unity, and never touches
  the DEQX's Master.
- The hub applies no gain above 0 dB and no DSP. Clipped or malformed input is dropped, not played. The one
  exception is a filter audition (docs/DESIGN.md, "Filter audition"): its `Processor` convolves the stream while the
  unit plays its bypass, attenuated by the filters' peak gain so nothing plays above 0 dB net; `bitPerfect` is false
  meanwhile and `output.processed` true.
- **What the bytes are decides, never what they are called.** A decoder made to read data as the wrong format
  turns it into full-scale noise (measured: −43 dBFS pink noise in a WAV forced as MP3 came
  out at 0 dBFS). So `streamer.FFmpegDecoder` starts ffmpeg only on a stream whose first bytes are a container it
  knows (`streamer.SniffCodec`) and that agrees with the hint, always names the format to ffmpeg, never probes, and
  confines ffmpeg to its pipe; anything else is `ErrUnrecognised` and nothing is played. The front ends check the
  same before they ask. Raw PCM is played only when its format was stated outright. A flush can never leave the
  stream off its frame boundary (hub, Spotify pipe): off-frame PCM is noise too.
- The DEQX's volume ceiling and every other gateway write rule are unchanged. Switching the DEQX's input when
  playback starts is **off by default**: the page offers "Switch the DEQX to Streaming / USB" as one tap.
- **The DEQX's own streamer applies its stored volume to the unit as it starts playing** (19 % ↔ −35 dB, seen
  2026-11-11; it could as well be louder): a write the gateway's ceiling does not bound, and one after which the
  unit can go on reporting the gateway's value while the hardware plays at the streamer's. A hold that only
  watches from the side can be got past, so the wireless output is **gated**:
  - every connection of the DEQX's streamer to the live stream (recognised by its address; any other client is
    served and never counts) starts on the lead and hears **silence until it is released**, whoever made it
    connect: the gateway's request, a late start, someone pressing play on the streamer, a reconnection after a
    drop (`WirelessConfig.OnPlayerJoin`, `Wireless.Release(seq)`);
  - only the hold on Master releases a connection (`internal/gateway/masterhold.go`, each rule with a test), and
    only for itself, once its lead has run, a nudge has just been written and the unit then reads at or below the
    target. No hold, a failed hold, a hold that missed the connection: silence, never music at a volume nobody
    vouched for. The request to stop the streamer after a failure is tidiness, not the safeguard;
  - the target is the unit's own Master, read from the unit when the hold begins, never the gateway's snapshot;
    unreadable, and the streamer is not started. After a failed hold the next takes the LOWER of the unit's
    reading and the target that could not be restored, until someone sets the volume;
  - Master is nudged half a dB down and back, never above the target, from the moment the streamer is told to
    play; a start during a hold extends it; when anyone else sets the volume through the gateway, their value
    becomes the target and the hold goes on at it (a hold's write never replaces one of theirs);
  - while a hold runs, the volume the gateway shows and computes from is its target, not what the unit reports in
    those seconds (the push, the hold's dips), so a volume step or a playback begun then starts from the
    listener's value;
  - a second connection from the streamer while its first is still on the books replaces it and is gated anew; a
    connection made while nothing is played to it is called out too (it hears silence; its push still comes);
    without a configured streamer the wireless output is not offered at all;
  - as a hold ends, the gateway is told what Master is: the target (or what whoever set the volume since asked
    for) after one that vouched, the unit's own reading after one that could not;
  - not seen: a change made on the unit's own knob or remote during those seconds is taken for the streamer's push
    and put back.
- The same hold guards the older path: music the gateway itself plays through the DEQX's streamer with no level of
  its own (a live measurement on music, a comparison's music) has the unit's Master, read before the streamer is
  told to play, held for the first 4 s and checked (`holdPlaybackMaster`); the hold ends with the playback. At the
  end Master is checked once more before the old input comes back (`vouchAfterPlayback`). If it cannot be vouched
  for, the playback is stopped and the old input is NOT switched back in at that volume: the unit is left on the
  streamer's silent input and the playback says so. Test signals set their own level and keep `reassertMaster`.
- **The wireless output is switched off** (`serve --wireless-out`, off in the installed service) until this has
  been proven on the real unit with the listener present: it cannot be selected, and a remembered choice of it is
  not used. It also needs the `stream` class of writes (`serve --writes`; docs/DESIGN.md, "Write classes"): without
  it the output is unavailable in the same way, and its state names the flag. The player's own controls (outputs,
  transport, front-end switches, the controller-volume mode) are `stream` writes too, and the DEQX's volume beside
  them is `level`.
- A front end never writes to the unit. Only the hub's wireless output talks to Volumio, and only play/stop of its
  own URL; only the hold above writes the unit's volume.
- The front ends listen on the LAN without a login, as every network player does: bound to the LAN interface the
  gateway already serves. So they are opt-in: `--frontends` (env `ODX_FRONTENDS`) defaults to `off`, the installed
  service passes none (add the flag to `serve-flags`), and `odx serve --frontends=slimproto,upnp,airplay,spotify`
  names the ones to run; each can also be switched off from the Play page. The flag is `--frontends`, not
  `--streamer`: `--streamer` (and `ODX_STREAMER`) names the DEQX's own Volumio host.

## HTTP API (the Play page and the CLI)

| Call | Does |
|---|---|
| `GET /api/streamer` | `{name, enabled, frontends: [{id, name, on, status}], session: null \| {source, controller, state: "playing"\|"paused"\|"buffering", format: {rate, channels, bits}, meta: {title, artist, album, artUrl, durationMs}, positionMs, controls: ["play","pause","next","prev","seek","stop"]}, output: {selected: "wired"\|"wireless"\|"", wired: {available, devices: [{name, id}], device, error}, wireless: {available, url, playing, delayMs, error}}, volume: {mode: "fixed"\|"down"}, deqxInput: {current, wanted, matches}, roon: {state: "off"\|"looking"\|"waiting for approval"\|"connected", core?, detail?}}` |
| `POST /api/streamer/output` | `{output: "wired"\|"wireless", device?}`: select the output (remembered) |
| `POST /api/streamer/control` | `{action: "play"\|"pause"\|"next"\|"prev"\|"stop"\|"seek", positionMs?}`: passed to the source's `Controls`; 409 when the source cannot |
| `POST /api/streamer/volume-mode` | `{mode: "fixed"\|"down"}` |
| `POST /api/streamer/frontend` | `{id, on}`: start or stop one front end (remembered) |
| `GET /api/streamer/live.flac`, `.wav` | the wireless stream |
| `GET /api/streamer/art` | the current artwork, proxied (a controller's artwork URL may be self-signed or LAN-only) |
| `POST /api/streamer/test` | `{signal: "pink"\|"sine", seconds?}`: a quiet generated signal (−30 dBFS, fixed; 1–60 s, default 5) through the hub as source `test`, to check an output end to end with no protocol involved; its one control is stop |

The POSTs are writes of the `stream` class (`/test` needs `measure` as well): without it in `serve --writes` they
are refused with 403 and the flag to set (docs/DESIGN.md, "Write classes").

The state also rides the snapshot (`/api/events`) as `streamer`, trimmed to `{source, state, title, artist}`, with
`streamerRev`, a count of changes to the output, the volume mode and the front ends.

What the table left open, as built:

- Every streamer POST answers with the full state (the shape of `GET /api/streamer`); `/test` adds `test: {signal,
  seconds, levelDbfs}`. Errors are `{error}`: 400 bad input, 404 an unknown front end, 409 a control the source does
  not offer (or nothing playing, or a front end the gateway was started without), 422 a wired device that is not
  connected.
- `frontends[].status` is `{state, detail?}` (`streamer.Status`), plus `state: "off"` for one not running.
- `session.meta.artUrl` is the proxy's own path (`/api/streamer/art?v=<changes with the artwork>`), never the
  controller's URL; the proxy ignores its query, fetches only the current session's artwork (10 s, 8 MB, certificate
  not checked: controllers serve it under their own) and serves it only if the bytes are an image, else 404.
- `session.positionMs` is the position heard when the answer is made: the last `SetPosition` plus the frames played
  since, less the output's delay.
- `session.bitPerfect` and `output.bitPerfect` (the same value): see Outputs below. `output.wired` also carries
  `rate` (the device's rate now), `resampled` and `delayMs`; `output.wireless` carries `delayMeasured`.
- `POST /api/streamer/output {output: "wired"}` keeps the remembered device; with none remembered it is refused: the
  gateway never picks a device. `output: ""` selects none. `device` is a name from `wired.devices` (any case) or an id.
- `deqxInput` only reports (`wanted` is `usb` for wired, `streaming` for wireless); switching stays `POST /api/source`.
- `enabled` is false when no front end is named in `--frontends`.
- `roon` is the gateway's Roon extension ([ROON.md](ROON.md)). For a session from Roon (Squeezebox with controller
  "Roon", or AirPlay from "iTunes") with a Roon zone playing to this player, `session` shows Roon's title, artist,
  album, duration, position and artwork, and `controller: "Roon"`.

CLI: `odx streamer [status]`, `streamer output wired DEVICE | wireless | none`, `streamer test [pink|sine] [SECONDS]`,
`streamer stop`, `streamer volume fixed|down`, `streamer frontend ID on|off`.

## The hub, as built (`internal/streamer/hub.go`)

- One session; `Open` preempts the one before (its writers and `Begin` return `ErrPreempted`, `Done` closes, what it
  had buffered is dropped). A session its front end closes plays out what is buffered, then ends.
- A track's writer blocks once 2 s are buffered. `Begin` with the same rate joins sample-exactly with no output
  restart; a new rate stops the output and starts it again at that rate once the earlier track's audio has left.
- State: `playing` while audio is queued or left for the output in the last 0.7 s, `paused`, else `buffering` (a
  source that ran dry, or an output that failed: the output is started again every 2 s and its error shown).
- Volume: `fixed` (default) ignores `Session.Volume`. `down` multiplies the samples by the level, clamped to 0…1:
  never above unity, no dither, and `bitPerfect` is false while it attenuates. The level is taken as a linear gain:
  a front end maps its protocol's scale to it.
- With no output selected the hub discards the audio at the audio's own pace, so a controller is not left hanging;
  the state shows `output.selected: ""`. Nothing is heard, and nothing says otherwise.
- `Flush` drops what the hub holds; what an output already took (0.2 s on either) still plays.
- `SetPosition` applies from the next frame written, so audio still queued keeps its old position until it has
  played.
- The decoder (`decode.go`): ffmpeg per stream, `-c:a pcm_s32le -ac 2` and no `-ar`, so the source's rate is kept;
  the rate is read from the WAV header ffmpeg writes, the depth from its description of the input (16/24/32; lossy
  and float sources are reported as 24). Raw `"pcm"` is little-endian and converted in Go without ffmpeg
  (`streamer.SwapBytes` turns big-endian around first). ffmpeg's default probing is left alone, so a slow radio
  stream may take a moment to start.

## Outputs, as found

**Wired: ffmpeg's `audiotoolbox` output does not follow the track's rate, and is not exclusive.** Read from
`libavdevice/audiotoolbox.m` (FFmpeg master, the code 9.0.1 runs): it creates an `AudioQueue` in the stream's
own format (`mSampleRate` from the stream), points it at the device by index, and starts it. It never sets the
device's nominal sample rate and never takes hog mode. So ffmpeg itself resamples nothing (the child is given
`-f s32le -ar R -ac 2 -i pipe:0 -c:a pcm_s32le`, and `pcm_s32le` is accepted by the muxer, checked here), but when the
device runs at another rate than the track, **CoreAudio's queue converts**, and other applications' sound is mixed
into the same device. This was established from the source and from the device rates the system reports, not by
listening.

What the gateway does about it: it reads each device's current rate (`system_profiler SPAudioDataType -json`) and
reports `output.wired.rate`, `resampled` (the track's rate differs) and `bitPerfect` (true only while the device runs
at the track's rate and the hub is not attenuating; it cannot see other applications). It does **not** switch the
device's rate: that needs CoreAudio's `kAudioDevicePropertyNominalSampleRate` (cgo or a helper), which is not built.
Until it is, a wired path is bit-perfect only for tracks at the rate the DEQX's USB device is set to in Audio MIDI
Setup; everything else is resampled by macOS and says so.

- Devices are listed with `ffmpeg -f lavfi -i anullsrc -t 0 -f audiotoolbox -list_devices true -audio_device_index
  99999 -`: the list is printed and the impossible index refused before any audio queue is made (without the index,
  the listing starts a queue on the default device, silent but real). Lines are `[i] name, uid`. Two devices may share
  a name (a USB audio interface can appear twice, one of them its input): the later ones are shown as `name (2)`,
  and devices the system reports as input-only are left out when its report lines up with ffmpeg's list.
- No device is ever chosen by default: `wired.available` is false with "no output device is chosen" until
  `POST /api/streamer/output` names one, and with "… is not connected" while it is away.
- Delay: **assumed, not measured**, about 0.25 s at 44.1 kHz: the pipe to ffmpeg (64 KiB), its two queued buffers
  (≤ 1024 frames each) and 20 ms for the device.
- Stopping lets ffmpeg play out what it holds (killed after 1.5 s).

**Wired on Linux: `aplay` to the ALSA device itself** (`output_wired_alsa.go`). Built and unit-tested; **it has not
played to a real device**, so everything here is from ALSA's and ffmpeg's documentation and source, not from
listening.

- Devices are the ones `/proc/asound/pcm` lists as playing, named by their card (`card: device` where a card has
  several, `name (2)` for a second of the same name). A device's id is its ALSA name, `plughw:CARD=<id>,DEV=<n>`,
  which stays when cards are re-plugged in another order.
- Playing runs `aplay -q -D plughw:… -t raw -f S32_LE -c 2 -r <rate> --buffer-time=200000`, fed the hub's samples
  on its standard input. Not ffmpeg: its ALSA output asks the device for the largest buffer it offers (up to 131072
  frames, three seconds at 44.1 kHz), and so plays that far behind; aplay's buffer is ours to set, and it plays out
  what it holds when its input ends. Real aplay 1.2.8 was checked to take these arguments (on ALSA's `null` device).
- `plughw:` is the hardware device through ALSA's plug layer: **the gateway has the device alone**. No sound server
  is in the path and no other program's sound is mixed in, which macOS cannot promise; in exchange, while PipeWire,
  PulseAudio or anything else holds the device, opening it fails ("Device or resource busy") and the output says so.
- The plug layer passes the stream on untouched where the device takes it and converts where it does not: the
  sample format to the device's own (a 24-bit device gets the top 24 bits), and the rate only for a device that
  cannot run at the track's. A DAC that does every rate is therefore never resampled, with nothing to set anywhere.
- What the device really runs at is read from the kernel while it plays
  (`/proc/asound/card<N>/pcm<D>p/sub0/hw_params`: rate and sample format), so `output.wired.rate` and `resampled`
  are what ALSA is doing, and `output.wired.bits` is how many bits reach the device. What the device was listed
  with before the output opened it is another program's use of it and is not kept; the listing is read again right
  after the start, and each time the state is asked for until the kernel has the rate. `bitPerfect` needs the rate to
  be the track's and the device's samples to hold the track's bits; before the first listing after a start, and for
  a sample format odx does not know, the rate is unknown and `bitPerfect` is false.
- Delay: **assumed, not measured**, about 0.4 s at 44.1 kHz: the pipe to aplay (64 KiB), aplay's 200 ms buffer and
  20 ms for the device.
- Needs `aplay` (alsa-utils), not ffmpeg. Without it the output's state says so.

**Wireless.** `live.flac` is 24-bit FLAC from an ffmpeg child per client (16- and 24-bit tracks lossless, checked
by a round trip in the tests; a 32-bit track loses its lowest 8 bits and `bitPerfect` is false); `live.wav` is 24-bit
PCM with "unknown" lengths (0xFFFFFFFF) and needs no ffmpeg (the streamer is given the WAV when there is none). The
stream is paced by the gateway's clock in 20 ms pieces, silent whenever the hub sends nothing, to any number of
clients; one that stops reading for 5 s is dropped.

- A stream has one rate. When the rate changes, the stream ends after what the streamer still holds has played, and
  the streamer is told to fetch it again: a rate change costs a restart (and the lead below) on this output.
- Lead: after the streamer connects, 6 s of silence come before the audio (the DEQX swallows the first ~5.2 s of a
  stream, measured 2026-11-11 with test signals; not measured again for this path). The audio waits up to 10 s for
  the streamer to connect, so a track starts at its first sample.
- Delay: `delayMs` = what the streamer holds + a 2 s trail. What it holds is **measured** while it plays (frames sent
  to its connection less Volumio's own `seek`; `delayMeasured: true`), and assumed 2 s before that. The trail (sound
  runs ~2 s behind Volumio's position, noted 2026-11-11) is **assumed**: the gateway cannot hear the DEQX.
- The streamer is told to stop once the last audio has played out, and only if it is still on the gateway's URL.
  A test signal or music file the gateway itself plays through the streamer (`POST /api/play`) is not interrupted by
  a network player starting; the wireless output then shows the error and the hub plays to nobody. Nothing starts it
  again afterwards except a new session or rate.

## Live measurement

The hub keeps the last 30 s it played in a reference ring, stamped with the output's clock. The live engine
(`internal/live`) takes its reference from the ring when a session is playing, instead of a decoded file, and aligns
microphone and reference continuously as it does now (the mic and the DEQX run on separate clocks).

As built: `POST /api/live {"source": "streamer", cal?, mic?, device?, name?}` (the Play page links
`live.html?source=streamer`, which hides the track, side and volume and sends exactly that). It needs a session
playing (409 otherwise), plays, switches and sets nothing, and holds the gateway's playback slot so no test signal
starts under it. Each chunk the hub writes goes into the ring as floats at the track's rate, stamped with when it is
heard (write time + the output's delay). `streamer.Timeline` lays the chunks on the recording's clock at 48 kHz:
resampled when the track is at another rate (windowed sinc, band-limited to the lower rate), silent across pauses
(a stamp more than 150 ms ahead of the timeline opens a gap). `live.NewStream` is the engine with a reference that
arrives as it plays and of which only the last 30 s are kept. The stamps are only as good as the output's delay: the
engine's wide search (±15 s) finds the rest and its drift fit follows the clocks, so an assumed delay costs nothing
but must stay within that window. Both speakers play, so the two-input estimate separates left and right where the
channels differ. It runs until stopped (30 min at most); the file-based path is unchanged. Tested end to end against a
fake device and microphone (`TestLiveMeasuresWhatANetworkPlayerPlays`); **not yet run against the real room**.

With the microphone on the device viewing the page (`mic: "browser"`), leaving or reloading that page, or the phone
locking, no longer ends the measurement: the gateway fills the microphone's absence with digital silence at real time,
so the recording stays on the reference ring's clock, and waits two minutes (`micAway`, `micGraceSeconds` in the
session) for a page to resume it (`POST /api/live/mic/resume`, then the WebSocket with the fresh token; the live page's
**Resume microphone** does both). The engine skips the silence and finds the music again when a microphone returns.
Only when none does within the grace does the session end and store what it had. DESIGN.md (live measurement, the
browser's microphone) has the detail.

## Play page

`play.html` (a fifth destination, "Play", between Listen and Compare): large artwork, title / artist / album, the
source and who is controlling it, format ("FLAC 44.1 kHz · 16 bit · bit-perfect" when nothing was resampled),
progress, transport (only the controls the source offers), the output switch (Wired · Wireless, the wired device
picker), "Switch the DEQX to …" when the unit is on another input, the front ends with their status and how to
reach each ("Roon: Settings › Setup › Enable Squeezebox support, then enable “odx” under Audio"), and "Measure while
this plays" (the live response on this stream). While Roon waits for the gateway's extension to be enabled, a
notice above the player says where: Roon → Settings → Extensions ([ROON.md](ROON.md)). Listen's small now-playing widget shows the hub's session when
there is one.

## Spotify

`internal/spotify` makes the gateway a Spotify Connect device ("odx" in any Spotify app's device list) by
running [go-librespot](https://github.com/devgianlu/go-librespot) beside it and carrying its audio and state into the
hub.

**A sidecar, not a library.** go-librespot is GPL-3.0; the gateway neither links nor copies any of it. The gateway
writes its config file, starts and stops the program, reads the PCM it writes to a named pipe and talks to its local
HTTP/websocket API, all of which are that program's documented interfaces. The second reason is that Spotify Connect
has no open specification: go-librespot implements an unofficial, reverse-engineered protocol that Spotify can break
at any time. When that happens the fix is `brew upgrade go-librespot`, not a gateway release, and a broken sidecar
cannot take the gateway down with it. The interfaces the gateway itself uses are go-librespot's documented ones.

**To use it** (the gateway installs nothing by itself):

1. `brew install go-librespot` (homebrew-core; the binary is `go-librespot`). Until then the front end's status is
   "error" with exactly that line, and it looks again every 10 s, so no restart is needed afterwards.
2. A **Spotify Premium** account: Spotify Connect playback to third-party devices is Premium-only.
3. In a Spotify app on the same network, pick "odx" as the device. That one tap is the login (zeroconf);
   there is no password to enter anywhere in the gateway.

A binary somewhere else: `spotify.Options.Binary`, or `ODX_GO_LIBRESPOT=/path/to/go-librespot`. Lookup order is that
path, `PATH`, `/opt/homebrew/bin`, `/usr/local/bin` (launchd's `PATH` has neither Homebrew directory).

**How it runs.** Everything of go-librespot's lives in `DataDir/spotify` (0700; every file 0600; the child is started
with `umask 077` and the directory is swept again at each start, at each login and at each exit): `config.yml`
(rewritten at every start), `audio.fifo`, and go-librespot's own `state.json`, `credentials.json` and `lockfile`.
The stored Spotify credentials are go-librespot's own cache; the gateway never reads, copies or logs them, and its
log withholds any line of go-librespot's output that mentions a token, password, credential or blob. The child gets
a minimal environment (`PATH`, `HOME`, `USER`, `LOGNAME`, `TMPDIR`, `LANG`), runs in its own process group, and is
stopped with SIGTERM to the group, SIGKILL after 3 s; after any exit the group is killed again so nothing it started
survives. A crash restarts it after 1 s, doubling to 30 s, reset after a run of 30 s. Its API port is picked fresh at
each start and bound to 127.0.0.1. An event stream that drops is rejoined after 0.1 s, doubling to 5 s.

**It does not outlive the gateway.** All of the above needs the gateway to be running, and a gateway can die
without running anything (kill -9, a panic, launchd's SIGKILL); go-librespot, in its own process group, would go
on advertising the device and holding the credentials with nobody reading its audio. Two things prevent that:

- A **lifeline**: beside go-librespot the gateway starts a watcher (`/bin/sh`: `cat`, then `kill`) reading a pipe
  whose only writing end the gateway holds. However the gateway ends, the kernel closes that end, and the watcher
  stops go-librespot's group: SIGTERM, SIGKILL after 3 s. The watcher is in a process group of its own, so what
  takes the gateway's group down leaves it to do this.
- A **pidfile**, `go-librespot.pid` beside the config: at each start the process it names is stopped first (SIGTERM,
  then SIGKILL), but only if `ps -o command=` shows it to be `<go-librespot> --config_dir <our directory>`, exactly
  as the gateway starts it. A pid is only a number someone wrote once; anything else that has it now is left alone.

**Audio.** The gateway creates the FIFO and holds it open read-write, so a reader is always there when go-librespot
opens its end (it opens the pipe when playback first starts and fails if nobody reads) and the gateway never sees
end-of-file when go-librespot closes its end at a stop. go-librespot writes s32le stereo at 44.1 kHz; the gateway
rounds each sample to 24 bits and plays it as `Format{44100, 2, 24}` for every track, so every join is gapless as
far as the hub is concerned. The pipe is read without waiting and looked at again 1 to 20 ms later when it was empty:
on macOS a reader waiting in kqueue (Go's poller) is never woken for a blocked write larger than the pipe (8192
bytes), and both ends then wait for ever. While Spotify is not playing to us (no go-librespot, nothing started,
paused, another source has the hub) the wait grows on to 250 ms: four looks a second, not fifty, for the hours
nothing plays; any event from go-librespot and every start of one wakes the reader at once, so the long wait is
never latency. Audio that is not wanted (the hub is another source's and go-librespot has not paused yet, or could
not be told to) is read at the pace it would have played, not as fast as it comes: taken unpaced, go-librespot ran
through the track and on through the playlist at many times their speed. If reading the pipe fails, the status is
"error" with "The audio pipe failed (…); opening it again in …", go-librespot is stopped (what it wrote can no
longer be counted, and a reader joining mid-frame plays noise), and the pipe is opened again after the same
doubling pause go-librespot's restarts use, then a new go-librespot started. go-librespot applies no gain: `external_volume: true` (the samples are not multiplied by
the Spotify volume), `normalisation_disabled: true` (its loudness normalisation can apply gain above unity), no
crossfade. The Spotify app's volume slider arrives as an event and is passed to `Session.Volume`, where the hub's
rule applies (ignored, or followed downward).

**Frame alignment.** The pipe is bytes with no marker; a sample read from the wrong byte turns quiet music into
full-scale noise (three bytes late, a −96 dBFS stream peaks at 0x7fffff00), and nothing downstream can tell that
from music. So the count is never carried across a moment when it can be wrong: before each start of go-librespot
(nothing is writing then) the pipe is emptied and the part of a frame the reader held is dropped, and the same when
the reader itself starts or ends. A go-librespot that died inside a write, or bytes left by one that outlived its
gateway, cannot shift the next one's audio. Within one life of go-librespot the gateway trusts it to write whole
samples: there is no property of the samples themselves that could be checked (see "Not verified" below).

**State.**

| go-librespot event | Session |
|---|---|
| `metadata` (a track was loaded) | a new `Begin` with title / artists / album / cover URL / duration. After `not_playing` (the previous track ran out) it simply joins; otherwise it is a skip: what the pipe still held and what was read from it and not yet written is dropped, then `Flush`. Then `SetPosition(position)` when the track was loaded mid-way (a transfer from another device). While another source has the hub it is only remembered |
| `playing` | `Sink.Open("spotify", "Spotify", controls)` and `Begin` if there is no session; `Resume` if paused |
| `paused` | `Pause` |
| `seek` | what the pipe still held (up to 0.25 s) and what was read and not yet written is dropped, `Flush`, then `SetPosition(position)` |
| `volume` `{value, max}` | `Volume(value / max)` |
| `stopped` | `Close` (after a track that ran out the buffer plays to its end; otherwise `Flush` first) |
| `inactive` (another Spotify device took over) | `Flush`, `Close` |
| the process exits, or its event stream drops | `Flush`, `Close` |

Audio can reach the pipe before the `playing` event reaches the websocket, so PCM opens the session too, but only
between a `metadata`/`playing` and the next `stopped`/`inactive`. When another source takes the hub
(`Session.Done`), the gateway calls `POST /player/pause` so the Spotify app shows the truth, and holds Spotify out
of the hub until the listener starts it again: a `playing` after the `paused` that answers the pause, or the Play
page's own play button. A `metadata`, a `playing` that was already on its way (within 5 s of the pause and before
its `paused`), and audio in the pipe do not take the hub back: a track that ran out at that moment sends all three
without anyone having asked for Spotify. The Play page's transport maps to `POST /player/resume`, `pause`,
`stop`, `next`, `prev` and `seek {"position": ms}`.

**Settings relied on** (`config.yml`, golden in `internal/spotify/testdata/config.golden.yml`), each with where it
is documented:

| Setting | For | Source |
|---|---|---|
| `--config_dir <dir>`; `config.yml`, `state.json`, `credentials.json`, `lockfile` in it | everything in `DataDir/spotify` | [README](https://github.com/devgianlu/go-librespot/blob/master/README.md), [cli_config.go](https://github.com/devgianlu/go-librespot/blob/master/cmd/daemon/cli_config.go), [main.go](https://github.com/devgianlu/go-librespot/blob/master/cmd/daemon/main.go) |
| `device_name`, `device_type: speaker` | the name and icon in Spotify | [config_schema.json](https://github.com/devgianlu/go-librespot/blob/master/config_schema.json) |
| `credentials.type: zeroconf`, `credentials.zeroconf.persist_credentials: true`, `zeroconf_enabled: true` | login by picking the device; reconnects after a restart without the phone | README, config_schema.json |
| `zeroconf_port: 0`, `zeroconf_backend: builtin`, `zeroconf_interfaces_to_advertise: ["en0"]` | advertised only on the interface that has `cfg.Host` | README, config_schema.json |
| `audio_backend: pipe`, `audio_output_pipe`, `audio_output_pipe_format: s32le`, `audio_output_pipe_wait_for_reader: false` | PCM into our FIFO (which must exist) | README, config_schema.json, [driver-pipe.go](https://github.com/devgianlu/go-librespot/blob/master/output/driver-pipe.go), [driver-pipe-unix.go](https://github.com/devgianlu/go-librespot/blob/master/output/driver-pipe-unix.go) |
| 44.1 kHz stereo always, other rates refused | the fixed `Format` | [player/player.go](https://github.com/devgianlu/go-librespot/blob/master/player/player.go) (`SampleRate = 44100`, `Channels = 2`) |
| `external_volume: true`, `volume_steps: 100`, `initial_volume: 100`, `ignore_last_volume: true` | samples untouched by volume; the device starts at 100 % | README, config_schema.json, driver-pipe.go (volume is applied only when `externalVolume` is false) |
| `normalisation_disabled: true`, `crossfade_duration: 0` | no gain, no mixing | config_schema.json |
| `bitrate: 320`, `flac_enabled: false` | best lossy quality; lossless is `Options.Lossless` | config_schema.json |
| `mpris_enabled: false` | it does not claim the Mac's media keys | README |
| `server.enabled`, `server.address: 127.0.0.1`, `server.port` | the API, local only | README, config_schema.json |
| `GET /status`, `POST /player/{resume,pause,stop,next,prev,seek}`, 204 with no session | state at connect; transport | [api-spec.yml](https://github.com/devgianlu/go-librespot/blob/master/api-spec.yml), [daemon/api_server.go](https://github.com/devgianlu/go-librespot/blob/master/daemon/api_server.go) |
| `GET /events` websocket, `{type, data}`; the events in the table above | state | [API.md](https://github.com/devgianlu/go-librespot/blob/master/API.md), [daemon/controls.go](https://github.com/devgianlu/go-librespot/blob/master/daemon/controls.go) (order: `will_play`, `metadata`, `playing`) |

**Run for real on one system, not verified point by point.** The package was built from the documents above and
is tested against a fake sidecar. It has since been run with the real go-librespot on one system; for the one
account tried, on a Family plan, Spotify refused playback (a known go-librespot limitation). The list below has not
been worked through item by item, so each point stands as unverified until someone checks it with the real binary
and a Premium account, in this order:

1. It starts from our `config.yml` at all: every key accepted, `--config_dir` spelled so (0.10.5 is the Homebrew
   version these documents were read at), and the builtin zeroconf honours `zeroconf_interfaces_to_advertise` given
   an interface *name* (the schema says "network interfaces"; a name is assumed, not an address).
2. macOS lets it advertise and accept on the LAN (the gateway's own LAN permission does not extend to a child
   binary from Homebrew; expect a Local Network prompt for it).
3. The pipe: it opens our FIFO with a reader that holds it read-write, writes s32le at 44.1 kHz stereo, stops
   writing on pause, closes on stop and reopens on the next play (read from driver-pipe*.go and player.go, not from
   the README).
4. `external_volume: true` really leaves the samples at full scale whatever the app's slider says, and
   `normalisation_disabled` leaves them unscaled: compare a known track's peak with the same track decoded elsewhere
   before trusting it on real speakers.
5. Event order and meaning as assumed: `metadata` before `playing`; `not_playing` only when a track runs out; a skip
   sends `metadata` without it; `inactive` when another device takes over; `volume` as `{value, max}`.
6. Where the track boundary lands. The pipe is one continuous stream with no marker, so a new `Begin` happens when
   the `metadata` event arrives, not at the exact sample: the title can change a fraction of a second early or late
   against the audio.
7. Seek and skip: how much stale audio the pipe really holds (we drop up to 0.25 s) and whether the start after it
   is clean.
8. Credentials: that `credentials.json`/`state.json` are created 0600 under our umask, and that nothing in its
   info-level log carries a secret the line filter would miss.
9. SIGTERM ends it within 3 s and it leaves no `lockfile` that blocks the next start.
10. `Options.Lossless` (`flac_enabled`) with a lossless-entitled account: still 44.1 kHz, and bit-exact after the
    24-bit rounding.
11. That it answers our `POST /player/pause` with a `paused` event (the hold after another source took the hub waits
    for it, 5 s at most), and that a `playing` only ever follows a start by the listener.
12. That it never leaves part of a sample in the pipe while it runs (at a pause, a stop, a seek). The gateway
    realigns only when no go-librespot runs; it cannot see go-librespot close its end, because it holds the pipe
    open for writing itself so that go-librespot always finds a reader. And there is nothing in the samples to
    check: go-librespot scales floats by 2³¹−1 and truncates, so every bit pattern is a valid sample.
13. Its command line as `ps -o command=` shows it (`<path> --config_dir <dir>`), which is how a leftover one is
    recognised; and that SIGTERM to its group from the lifeline's watcher ends it as the gateway's own does.

**Position.** The hub counts elapsed time from `Begin`; the bridge corrects it with `Session.SetPosition` from
`metadata.position` (after the `Begin`) and `seek.position` (after the `Flush`). A session opened with no event
having said where the track is (Spotify started again after another source had the hub) asks `GET /status` for
`track.position`; a seek made in the app meanwhile is remembered instead. Unverified with the real program: that
`metadata.position` is the start offset of the audio that follows, and how close `/status`'s position is to the
first frame written after a resume.


## AirPlay

`internal/raop`: an AirPlay 1 (RAOP) audio receiver, `raop.New(cfg streamer.Config) *raop.Server`. iPhones, iPads,
Macs and Roon (an AirPlay zone) see “odx” beside their other speakers. AirPlay 1 only: AirPlay 2
(multi-room, HomeKit pairing, buffered audio) is not spoken and is not planned; iOS and macOS still list AirPlay 1
receivers in the route picker and play to them.

- **What arrives**: ALAC at 44.1 kHz, 16-bit, stereo, 352 frames a packet: lossless, so a CD-quality track is
  bit-exact into the hub (`Format{44100, 2, 16}`). Anything else is resampled or reduced by the sender first: Apple
  Music hi-res and 48 kHz video sound come down to 44.1/16 before they leave the phone. For hi-res, use Roon over
  Squeezebox or UPnP.
- **Discovery**: its own small mDNS responder (standard library) on the gateway's LAN interface advertises
  `_raop._tcp` as `<MAC>@<name>`, on port 5353 shared with macOS's responder. The hardware address is made up once
  and kept in `airplay-mac` in the data directory, so senders keep recognising it. The RTSP port is whatever is
  free (macOS's own AirPlay receiver holds 5000 and 7000). The responder's socket has to be bound to every address
  (port 5353 is shared), so it answers only its link: a question whose source is not in a subnet of the advertised
  interface, nor an address of this machine, is dropped; and a unicast answer (to a question from a port other than
  5353: 300 bytes for 40, sent wherever the question says it came from) goes to one source 3 times at once and
  then once a second.
- **Handshake**: RTSP with the Apple-Challenge answered and the stream's AES key unwrapped with the AirPort
  Express key every open receiver carries (`airport_express.pem`, public since 2011: not a secret of ours).
  Audio is RTP over UDP, AES-128-CBC, decoded by our own ALAC decoder (checked bit-exact against ffmpeg's and
  Apple's encoders). Unencrypted streams and AirPlay's uncompressed PCM are accepted too. No password.
- **A packet that is not ALAC is silence, not noise**: beyond its 15-bit header an ALAC packet is numbers that are
  valid whatever they are, so noise behind a plausible header (a wrong key, a packet that is not audio) decodes,
  to noise near full scale: of 20000 such packets 2441 did. The decoder therefore requires what both encoders
  write at the end of every packet: the END tag straight after the element, then fewer than 8 bits, all zero. With
  that, none of the 20000 decodes, nor of 20000 with the header of an uncompressed frame (2960 before). An
  uncompressed frame has only its header, that tag and the padding to be told by: 27 bits, and only in a packet of
  exactly the right length; a compressed one must also happen to end in its last byte.
  - That rule does not bite on the tail of a packet under a **wrong key**: AES-CBC leaves a packet's last
    `len % 16` bytes as they were sent, so the END tag and the padding pass whatever the key, and a packet marked
    uncompressed that is exactly long enough decodes (12 of 3,000,000 tried, all above −6 dBFS). No rule
    about the samples can tell that from music (uncompressed frames are what an encoder sends for noise), so the
    rule is about the packets around it (`stream.go`): after a packet that is refused, the next **three** that
    decode are played as silence too, so a packet is heard only when the three before it decoded as well; and
    after **250 refused packets in a row** (two seconds) the sender's connection is closed, with a log line that
    says so. One wrong-key packet in 250,000 passes alone; four in a row do not. The cost with a real sender: one
    damaged packet is 32 ms of silence, not 8. What is left: the first packets of a stream, before any has been
    refused, are believed (one in 250,000 streams under a wrong key, and a sender does not have one).
- **The RTSP port** is open to the LAN without a login, so it is bounded: 8 connections, 2 from one address (a new
  one over the cap closes the oldest that is not the sender allowed to play, so a sender is never shut out by its
  own dead connections and the one playing is never the one to go); a connection that says nothing for 60 s is
  closed, and one with a stream when nothing of it has been heard for 120 s on RTSP or on its audio, control and
  timing sockets (shairport-sync's default; not every sender sends OPTIONS while it plays); a request once begun
  has 10 s, and its body another 10 s; a body may be 8 MB for artwork (SET_PARAMETER, `image/*`) and 64 kB
  otherwise, and takes memory as it arrives; one Apple-Challenge is signed per connection.
- **Buffering**: a sender sends about two seconds ahead of the moment it means to be heard. The receiver holds
  the first packet (at the start, after a flush, after an underrun) until that moment, as the sender's sync
  packets state it, then lets the hub's output pace playback. Packets are reordered, missing ones asked for again
  on the control channel, and what never comes within 0.2 s is played as silence. A sender that restarts its
  numbering is followed after 64 packets behind the play point, each following the last, on the audio port;
  resent packets never count (one answer to a resend request is 64 in a row, and when it arrived after its place
  had been played it used to rewind the buffer), and never start the buffer either: with nothing held (after a
  pause) a late answer from before it used to begin the buffer at the old number, play as one stale packet and
  leave the new audio waiting behind the gap. Pause, seek and skip are a
  FLUSH: everything buffered here and in the hub is dropped at once. The output's own delay (seconds on the
  wireless output) comes on top, as for every source; there is no video to stay in sync with.
- **Volume**: the sender's slider (−30…0 dB, −144 mute) is passed to the hub as a level 0…1 and never above 1; the
  hub ignores it or follows it downward only (Safety, above).
- **Shown**: title, artist, album, artwork (as a `data:` URL), duration and position, from the sender's metadata.
  A track that follows gaplessly begins where the sender's progress says it starts.
- **Transport from the Play page**: play, pause, next and previous through DACP (the protocol of Apple's Remote)
  when the sender offers it (`DACP-ID` and `Active-Remote` headers); none otherwise. No seek: AirPlay 1 has none
  from the receiver's side.
- **Newest wins**: a second sender takes over and the first one's connection is closed, which is how a receiver
  tells it; the same when another source (Roon over Squeezebox, Spotify) takes the hub.

**Used live on one system; not verified point by point.** AirPlay has played to the gateway from real senders on
one system. The tests play both parts of the protocol on loopback, with real ALAC from ffmpeg and from Apple's
encoder. The points below were not each checked on their own, and other senders and OS versions may differ:

- that current iOS, macOS and Roon accept the TXT record as advertised (`am=odx`, `et=0,1`, no AirPlay 2
  feature flags) and choose RSA-wrapped AES rather than refuse; the values are those shairport-sync uses for
  classic AirPlay;
- that discovery works beside macOS's own mDNS responder on port 5353 on a real Mac (multicast is tested only on the
  loopback interface), and that macOS's Local Network permission lets the gateway's process send it;
- the start delay as heard: the sync packet's meaning (and the extra 11025 frames when its flags are 7) follows
  shairport-sync's reading of it;
- what real senders do at the end of a queue (TEARDOWN drops what is buffered: right for "stop", possibly two
  seconds early at a natural end), and whether they resume after a pause with RECORD or plain packets (both are
  handled);
- DACP: that senders answer a direct mDNS question for `iTunes_Ctrl_<id>._dacp._tcp`, and which of them (iOS's
  Music, macOS's Music, Roon) offer a remote at all;
- that Roon, and any sender that is not Apple's, ends each ALAC packet with the END tag and zero padding (ffmpeg's
  and Apple's encoders do, in every fixture; a sender that builds uncompressed ALAC frames itself instead of using
  an encoder may not, and PulseAudio's RAOP output is one to check, from memory of its source): one that does not
  plays as silence, and the log names the reason once per stream;
- that a paused sender keeps in touch (OPTIONS, or answers to our clock queries) at least every 120 s; one that
  does not is disconnected while paused and has to reconnect to resume;
- that no sender sends a second, different Apple-Challenge on one connection and insists on its answer;
- hours of continuous play: the sender's clock and the output's drift apart; the receiver absorbs it in its
  buffer and corrects with one gap (underrun) or one skip (overflow at 7 s) rather than resampling.


## UPnP

`internal/upnp` is a UPnP/DLNA MediaRenderer written against the open specifications only: UPnP Device
Architecture 1.0 (SSDP, description, SOAP control, GENA eventing), MediaRenderer:1 with AVTransport:1,
RenderingControl:1 and ConnectionManager:1. Standard library only. `upnp.New(cfg streamer.Config) *Renderer` is the
front end (`ID` "upnp", `Name` "UPnP / DLNA renderer").

**How to use it.** In BubbleUPnP, mconnect, JRiver, Audirvana, foobar2000 or Lyrion's UPnP bridge, pick
“odx” as the renderer (the output device) and play. BubbleUPnP and mconnect also bring TIDAL and Qobuz:
the app signs in to the service and hands the gateway each track's URL, so the gateway needs no account of its own.
The control point is the playlist; the gateway plays what it is handed.

**Tested control points: none real yet.** Everything below is covered by the package's tests (a fake hub and
decoder, an HTTP media server, SOAP requests in the shapes control points use, eventing, SSDP on loopback), not by
a real BubbleUPnP, mconnect or any other control point. The first session with one is still owed; expect details
(which optional variables an app insists on, how it uses SetNextAVTransportURI) to need adjusting.

What works:

- **Discovery**: SSDP on the interface that has the gateway's address: `ssdp:alive` at start (repeated after 3 s)
  and every 10 minutes, `ssdp:byebye` on stop, unicast answers to M-SEARCH (`ssdp:all`, the root device, the UUID,
  the device and service types) spread over the search's MX. A search is answered only when it comes from that
  interface's subnet or from this machine (a control point on the gateway's Mac, such as Roon's Core); one from
  anywhere else is dropped. The UUID is kept in `<DataDir>/upnp-uuid`, so a control point recognises the renderer
  across restarts. The description is at `http://<host>:49494/upnp/device.xml` (the next free port when 49494 is
  taken).
  - *Status*: the front end is "ready, Visible to UPnP controllers" only once a round of announcements has left the
    machine. While none does it is "starting" (the first two attempts: a Mac refuses a new process's first
    datagrams for some seconds) and then "error", with the cause as the detail; on a Mac whose answer is "no route
    to host" that is "macOS has not allowed this program on the local network: System Settings › Privacy &
    Security › Local Network". Blocked sockets are closed and new ones opened after 2 s, then 4 s, doubling to 60 s,
    for as long as it takes (the permission can be given at any time). The log has one line per change of state,
    not one per attempt. A later round that fails (the network went away) turns "ready" into "error" as well, and
    is treated as the first is: the sockets are closed and new ones opened on the same backoff (2 s, doubling to
    60 s), not tried again a whole round, ten minutes, later on sockets that may no longer hear.
- **AVTransport**: SetAVTransportURI, SetNextAVTransportURI, Play, Pause, Stop, Seek (REL_TIME, ABS_TIME,
  TRACK_NR 1), Next, Previous, GetPositionInfo, GetTransportInfo, GetMediaInfo, GetDeviceCapabilities,
  GetTransportSettings, GetCurrentTransportActions, SetPlayMode (NORMAL only).
  - *Gapless*: the next track is fetched and its decoder started 10 s before the current one ends (when its length
    is unknown, at its end), and begun on the same session without closing the current track's writer; the hub joins
    them. The hub holds about two seconds, so the listener is still on the track before: the transport reports the
    new track (AVTransportURI, CurrentTrackURI, metadata, an empty NextAVTransportURI) from the moment the new
    track's own writer (`streamer.Track.Played`) says a frame of it has been heard, asked every 50 ms, and never
    STOPPED in between. Until then the track begun is still reported as the next one; Stop keeps it as the next
    track, Next skips to it. With a hub whose writers are no `streamer.Track` the track changes as it begins.
  - *Seek*: by HTTP Range where bytes map to time (raw PCM exactly; MP3 and ADTS AAC by the share of the file),
    otherwise the track is fetched again, decoded from its start and skipped to the target (FLAC, WAV, MP4, Ogg,
    AIFF, and any server that ignores the Range). A stream without a length refuses (710). The hub is told the new
    position (`Session.SetPosition`).
  - *Next / Previous*: Next skips to the track set with SetNextAVTransportURI and refuses without one (711);
    Previous restarts the current track. A renderer has no other playlist.
  - STOPPED is reported when the hub has played out what it holds, not when the last byte was handed over, because
    control points that step through a playlist themselves start the next track on it. The session is kept for 5 s
    after playback ends, so such a track change does not give the hub up and take it again.
- **RenderingControl**: GetVolume, SetVolume, GetMute, SetMute (Master), ListPresets, SelectPreset. The value a
  control point sets is reported back to it (its slider would otherwise jump) and passed on as `Session.Volume`
  0…1, zero when muted. It is never more than unity, and whether it is followed at all is the hub's rule (Safety,
  above): the front end cannot see the hub's mode, so it does not pretend to a fixed 100.
- **ConnectionManager**: GetProtocolInfo with the sink list (FLAC, WAV, MP3, MP4/M4A incl. ALAC, AAC, Ogg, AIFF,
  and `audio/L16` / `audio/L24` at 44.1–192 kHz, one and two channels), GetCurrentConnectionIDs,
  GetCurrentConnectionInfo.
- **Eventing**: SUBSCRIBE, renewal, UNSUBSCRIBE; the whole state as the first event (SEQ 0), then only what
  changed, as LastChange for AVTransport and RenderingControl, at most one event per subscriber every 200 ms (a
  burst is merged into its latest values). Subscriptions last 1800 s at most; a subscriber that fails four events
  in a row is dropped.
  - A callback must name the address the SUBSCRIBE came from, as an address (others in the header are ignored;
    with none left the answer is 412): the renderer sends events to whoever asked, not where they point.
  - A service holds 32 subscriptions, one address 8 of them. A new one is never refused: an address at its share
    gives up its own oldest. When the service is full, the one that goes is the oldest subscription among the
    addresses holding more than one (an address loses a spare, never its only one). When every address holds
    exactly one (some thirty addresses: more than a household has control points) it is one whose last event
    could not be delivered, the oldest such; failing that, the one longest without a renewal. A control point
    that takes its events and renews is not the one dropped while there is another.
  - Metadata in an event is at most 16 kB per track: a larger document (up to 512 kB can be set) is evented as a
    small well-formed DIDL-Lite of what the renderer read from it (title, artist, album, artwork, the res element
    played). GetMediaInfo and GetPositionInfo return what was set, whole, to the control point that asks.
- **Metadata**: DIDL-Lite's dc:title, upnp:artist (dc:creator when absent), upnp:album, upnp:albumArtURI and the
  res element's duration become the session's `Meta`. Radio streams' in-band titles (SHOUTcast/Icecast
  `StreamTitle`, "Artist - Title") update it while playing, with the station as the album.
- **The gateway's own buttons**: Play, Pause, Stop, Seek, Next and Previous are the same transitions a control
  point asks for, so every subscribed control point sees them through LastChange.
- **Decoding**: a track is decoded as what its first bytes are, never as what it is called. The decoder turns
  data of another kind than it is told into noise at full scale (measured: a WAV file of −43 dBFS pink noise
  labelled `audio/mpeg` came out at 0 dBFS), so the front end names the codec itself, and by the decoder's own
  rule: `streamer.SniffCodec` (Safety, above), with no rule of its own beside it (it had one; the two disagreed
  about what is behind an ID3v2 tag, and tagged FLAC did not play). It reads 512 bytes, then four times as much,
  up to 64 kB, and past an ID3v2 tag up to the tag's length and 64 kB more, 4 MiB at most (embedded artwork), as
  the decoder does. No label (the server's Content-Type, the res element's protocolInfo, the URL's extension)
  makes data a format its bytes do not show: MP3 and ADTS are their frames (three in a row at the start or behind
  a tag, eight for a radio stream joined mid-frame, within its first 8 kB), whatever they are called. Anything
  else is refused before the decoder sees it: playback ends in STOPPED with TransportStatus ERROR_OCCURRED (the
  cause, UPnP error 714 Illegal MIME-type, is logged; Play has answered by then, since the track is fetched after
  it). The decoder is never given an empty hint; "mp4" and "aiff" name the two containers it has no hint of its
  own for.
  - `audio/L16` and `audio/L24` (big-endian) are converted in the front end without the decoder. Raw PCM has no
    first bytes to know it by, so it is taken on a label, and only from the party that sends the bytes: the
    **server's own** Content-Type, `audio/L16` or `audio/L24` with a rate. The control point's res element counts
    only when the server gives no type of its own (none, or `application/octet-stream`) and the protocolInfo
    states rate **and** channels. A server that says anything else (`text/html`, `audio/mpeg`) is believed over
    the control point: the track is then a container by its bytes or nothing. And the label does not stand
    against the bytes: of what would be played as raw PCM the first 64 kB are read, and it is decoded as the
    container it starts as when it starts as one, and refused when it is text (it starts as HTML, XML or JSON do,
    or its first 512 bytes are all printable ASCII) or when a chain of MPEG or ADTS frames begins anywhere in
    those 64 kB. Never from an extension.
  - A byte range of a track (a seek in MP3, AAC or raw PCM, a resumed connection) is taken as the track its
    first fetch was found to be: it has no first bytes of its own. So it must be the bytes asked for: a 206 is
    accepted only with `Content-Range: bytes <first>-…` naming exactly the byte requested. Any other (another
    offset, none) is a failed fetch, is not asked for again, and nothing of it is read: a resume one byte off
    shifts every sample of raw PCM that follows, which is noise. The track ends where it broke; a seek answered so
    ends in STOPPED with ERROR_OCCURRED.
  - A stream with in-band metadata (`Icy-Metaint`) is never asked for by byte range, to seek or to resume, even
    when it states a length: a range comes without the metadata, and the offsets would count it. When its
    connection breaks the track ends (the listener starts the station again, at what is live then).
  - Mono is duplicated; more than two channels is refused.
- **What it will connect to** (`netguard.go`): every address is one a network peer chose, so tracks, each
  redirect (five at most), SHOUTcast connections and event callbacks are dialled under `streamer.GuardDial`:
  never loopback, an address of this machine, a link-local, multicast or the unspecified address. A URI or
  artwork URL that is such an address is refused when set (716; the artwork is dropped); a name is judged when it
  is resolved and dialled. The exception is a request that came from this machine (loopback or one of its own
  addresses: Roon's Core, a desktop controller serving its own files): it may name this machine, for tracks and
  for its event callback, and nothing else the guard refuses. So a control point on another device cannot play
  from a media server that runs on the gateway's Mac.
- **Robustness**: metadata that is not well-formed (bare ampersands, missing namespaces, cut short, not escaped,
  CDATA) is read for what it holds and never refuses a track; a relative URI is resolved from the metadata's res
  elements; http and https only (no files, no other schemes), a URI of 8 kB at most; redirects are followed; "ICY
  200 OK" servers are spoken to (their headers read within 64 kB); a connection that breaks mid-track (a server
  drops one that a paused renderer stopped reading) is resumed from the byte it broke at, when the server's answer
  says it is from that byte (Decoding, above); control requests are
  limited to 512 kB and every phase of a request is timed (30 s to write the answer); requests that carry an
  `Origin` (a web page's script, not a control point) are refused. A track that cannot be fetched or decoded ends
  in STOPPED with TransportStatus ERROR_OCCURRED; losing the hub to another source ends in STOPPED without an
  error.

Known limits:

- An MP4/M4A file whose index (`moov`) is at its end cannot be decoded from a stream; ffmpeg needs it at the front
  ("fast start"), which is what streaming services and most servers send.
- After a seek by byte share (MP3, AAC) the position reported is the target asked for, not where the decoder
  landed; with a variable bit rate they differ by a little.
- Elapsed time is the seek target plus the track's own count (`streamer.Track.Played`), which is 0 until the
  track's first frame is heard; `Session.Played()` only with a hub whose writers do not count.
- A track behind an ID3v2 tag longer than 4 MiB is refused, as the decoder refuses it. A radio stream is known
  only by eight frames in a row within its first 8 kB; `BW64` WAV is not known (the decoder's rule has no such
  magic number).
- Raw PCM cannot be proved to be samples. What is refused is what shows itself as something else in its first
  64 kB (above); a server that labels arbitrary binary data `audio/L16` itself is played as it says.
- The description names no icon and no presentation page.
- On macOS a newly built binary needs Local Network permission before its multicast leaves the machine; without
  it no control point finds the renderer, and its status says so (Discovery, above).


## SlimProto (Roon and Lyrion)

`internal/slimproto` is a Squeezebox player written from the protocol's public documentation (the Lyrion wiki's
"SlimProto TCP protocol") and squeezelite's observed behaviour; it holds no code from either and none of Roon's.
`slimproto.New(cfg streamer.Config, opts ...slimproto.Option) *Player` implements `streamer.Frontend`
(`slimproto`, "Roon and Lyrion (Squeezebox)") and opens its hub session as source `squeezebox`.

**To use it**

- Roon: Settings › Setup › **Enable Squeezebox support**, then Settings › Audio: the gateway appears under
  Squeezebox with its name; enable it. Lyrion Music Server must not run on the machine of the Roon Core (both want
  port 3483).
- Lyrion: nothing to set; the player appears by its name. For bit-perfect output set the player's volume control
  to fixed at 100 % (the gateway ignores it by default anyway, see Safety).
- The server is found by broadcast on the gateway's network. For a server on another subnet, or to choose between
  two, pass `slimproto.WithServer("host[:port]")` or set `"server"` in `slimproto.json` in the data directory.

**What is implemented**

- Discovery: the `e` broadcast on UDP 3483 (bare, as squeezelite sends it, and with the `IPAD NAME JSON VERS`
  tags), to the limited and the directed broadcast address; the server is whoever answers `E`.
- The control connection (TCP 3483): `HELO` with device id 12 and `Model=squeezelite`, a MAC derived from this
  machine and kept in `slimproto.json`, `MaxSampleRate=192000` and only lossless formats: `flc`, `pcm`, `aif`.
  Reconnects with backoff (1 s to 30 s) and the reconnect flag; a server silent for 35 s is taken for gone.
- `strm`: `s` (the HTTP request is sent as the server wrote it, one well-formed GET, to the server's own address
  on the port it names: see "What a server can make it do"), `p`, `u`, `q`, `f`, `t`, `a`; autostart 0 to 3 with `cont` and `codc`; Shoutcast metadata is taken out of a direct stream and
  passed to the server as `META`.
- `STAT` with `STMc` (connecting), `STMh` (headers; the headers themselves go as `RESP`), `STMl` (buffered,
  waiting for the server's start), `STMs` (the track is heard), `STMt` (every second while playing, and on `strm t`
  with the server's timestamp), `STMp` / `STMr`, `STMd` (decoded: send the next), `STMu` (the last track played
  out), `STMf`, `STMn` (cannot play it); `DSCO` when the stream's connection ends. Elapsed time is
  `Session.Played()` at the hub's clock, so it includes the output's delay.
- Gapless: the next `strm s` arrives while the previous track plays out and is begun on the same session; `STMs`
  for it is sent when the hub starts to play it.
- FLAC goes to the gateway's decoder. Raw PCM (16/24/32 bit, either byte order, mono or stereo) is converted in
  the package, exactly; WAV and AIFF sent whole go to the decoder.
- `audg` becomes `Session.Volume` as a linear gain, never above 1; `setd` gets and sets the player's name (a name
  set at the server is kept until the gateway itself is renamed); `aude` off stops; `serv` moves to another
  server, passing the sync group on; `vers` is logged.
- **What a server can make it do** (`guard.go`; a server is whatever answered the discovery broadcast, so any
  host on the LAN can be one):
  - A stream is fetched from the control server's own address only: `strm s` with `server_ip` 0 or equal to that
    address, on whatever port it names. Any other `server_ip` is refused with `STMn` before anything is dialled
    or sent, and no `RESP` follows. (It used to send the server's GET to any host on the network and hand back up
    to 64 kB of the answer's head.)
  - `serv` is dialled under `streamer.GuardDial`: to another host on the network, never to loopback, a link-local
    address or an address of this machine. The one exception is the very address the server was found at (by
    discovery, or as configured): a Roon Core on the gateway's own Mac may send the player back to itself there,
    and nowhere else on this machine. A redirect that is refused is logged and the player finds a server again,
    ever more slowly if it keeps happening.
- Metadata and transport with Lyrion: JSON-RPC (`/jsonrpc.js`, the port discovery gives, else 9000): the `status`
  query gives title, artist, album, artwork and duration at each track and every 5 s (radio titles), and where a
  stream starts after a seek (`Session.SetPosition`); play, pause, stop, next, previous and seek are its commands.
- With Roon there is no JSON-RPC: the controller shows as "Roon", metadata is empty, and play, pause, next and
  previous are sent as the Squeezebox remote's IR codes (`IR  ` frames); stop and seek are not offered. The
  title, artist, album and artwork come instead from the gateway's Roon extension ([ROON.md](ROON.md)), once it
  is enabled in Roon → Settings → Extensions.
- Another source taking the hub: the player stops reporting progress, keeps the stream where it is and tells the
  server to pause (JSON-RPC, or the remote's pause code). Play at the server (`strm u`, or a new stream) takes the
  hub back and continues from there, less what the hub had buffered.

**Known limits**

- Roon does not officially support software Squeezebox players and does not test them; it works as it does with
  squeezelite, and is reported to send up to 24 bit / 192 kHz PCM. No DSD, no MQA.
- No synchronised playback with other Squeezeboxes: `strm u` at a given time and timed pauses are not kept to the
  millisecond.
- No crossfade, replay gain or polarity inversion (none is advertised). Lossy formats are not advertised either:
  a Lyrion server transcodes them to FLAC or PCM itself.
- A stream from another host than the server is refused (above). Roon and a Lyrion server playing its own
  library or proxying a remote stream serve from their own address; a Lyrion server that hands the player a
  remote station's address to fetch directly gets `STMn`. Whether Lyrion then falls back to proxying has not
  been tried.
- HTTPS streams are not advertised (`CanHTTPS`); a password-protected Lyrion gives no metadata or controls.
- Used live from a Roon Core on one system (96 kHz/24-bit); not tried against a Lyrion server. The tests run
  against a fake server that speaks the documented frames. Not checked on their own: whether Roon acts on the IR
  codes, whether Roon answers the tagged discovery request (the bare one is what squeezelite relies on), and the
  hub's reporting of `Played()` across a gapless join.
