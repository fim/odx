# odx user guide

How to do things with odx, task by task. Install and first run are in the [README](../README.md); read its
"Safety first" section before anything here.

Each task says which write classes it needs. A gateway started without `--writes` is read-only, and the pages grey
out what is off. To allow a class, start `odx serve --writes CLASS,…`, or put it in the serve-flags file of an
installed gateway (README, "Turning features on").

Every `odx` command below talks to a running gateway, at `http://127.0.0.1:7341` unless `$ODX_GATEWAY` or
`--gateway URL` says otherwise. `odx help` lists all commands; `--json` before the command gives machine-readable
output.

Outputs are numbered 0 to 7 (the unit's 1 to 8). Examples use outputs 2 and 3, a passive stereo pair on the unit's
outputs 3 and 4, which is the setup odx has been tested on.

## Contents

- [Listening and switching](#listening-and-switching)
- [Measuring](#measuring)
- [Speaker correction](#speaker-correction)
- [In-room correction](#in-room-correction)
- [Listen before installing](#listen-before-installing)
- [Room EQ](#room-eq)
- [Checking the result](#checking-the-result)
- [Comparing and blind tests](#comparing-and-blind-tests)
- [Live measurement with music](#live-measurement-with-music)
- [Streaming players](#streaming-players)
- [Undo and restore points](#undo-and-restore-points)
- [Troubleshooting](#troubleshooting)

## Listening and switching

Needs `level` for volume, mute and input; `profile` to switch profiles; `tone` for EQ, trims and delays.

**In the browser.** The **Listen** page has the volume (with the ceiling shown), mute, the inputs and the level
meters. Below them it shows what the active speaker correction and room EQ do. The status strip at the top of every
page shows the input, profile, EQ and volume. Profiles, EQ sets, output trims and delays, and input names are under
**Library › Sound & unit**.

**From the command line.**

```
odx status
odx vol -35              # absolute, in dB
odx vol +2               # relative; also: odx vol up 3, odx vol down
odx mute toggle
odx source               # list the inputs
odx source optical1
odx source rename optical1 tv     # a name of your own for an input
odx profile ls           # * marks the active profile
odx profile use NAME
odx profile use NAME --bypass
```

A volume above the ceiling (`--max-volume`, default −30 dB) is refused and nothing is sent.

**EQ.** The unit keeps a parametric EQ per profile. odx can save the bands as named sets on its own computer and put them
back:

```
odx peq                  # the bands on the unit
odx peq add 48 -4.5 5 L  # centre Hz, gain dB, Q, optional side
odx peq save evening     # save the current bands as a set
odx peq use evening      # write a set to the unit
odx peq off              # stash the bands and clear the EQ
odx peq on               # put them back
odx peq import filters.txt   # a REW "Export filter settings as text" file
```

**Trims and delays.** `odx trim 2 -1.5`, `odx trim 2 mute`, `odx trim 2 invert`, `odx delay 2 12` (samples at
48 kHz).

## Measuring

There are three ways to measure, depending on where the microphone is. All of them store the result on the gateway's computer,
where the Library, the correction and the room EQ can use it.

For any of them: keep the room quiet, and start low. Aim for sweep peaks of about 75 to 85 dB SPL at the
microphone. The sweep ceiling is `--max-sweep` (default −20 dB, never above `--max-volume`).

**Calibration files.** Add your microphone's calibration under **Library › Sound & unit › Microphone
calibrations**, or with `odx mic cal add FILE --angle 0` (and `--angle 90`). Use the 0° file when the microphone
points at the speaker, and the 90° file when it points at the ceiling at the listening seat. The miniDSP UMIK-1 and
REW file formats are read.

### The unit's own microphone (setup mode)

Needs `measure` and `level`.

The microphone is plugged into the unit, and the unit plays its own sweep. This needs **setup mode**, which mutes
the music and takes over the outputs. While it is on, every page shows a red banner with a button to turn it off.

In **Tune**, choose "The DEQX's own mic (setup mode)". From the command line:

```
odx setup on
odx measure sweep L --level -32 --on 2,3 --name "left, 1 m"
odx measure sweep R --level -32 --on 2,3 --name "right, 1 m"
odx setup off
```

`L` and `R` sweep a whole side; `--on` names the outputs that side uses. A number from 0 to 5 sweeps one output.
Outputs 6 and 7 are never swept. Always leave setup mode when you are done.

DEQX's own setup app still works alongside odx. It needs setup mode on too.

### A USB microphone on the gateway's computer

Needs `measure`, `stream` and `level`. Needs ffmpeg.

The microphone is plugged into the computer that runs the gateway. The gateway switches the unit to its streamer, plays
the sweep through it (so the active profile and EQ are in the measurement), records the microphone itself, and
puts the input and volume back. There are no buttons to time.

```
odx capture devices              # the computer's audio inputs, and the one odx will use
odx capture test                 # record a moment and report its level
odx measure auto both --level -30
```

odx picks the input whose name contains `umik`. For another microphone, start the gateway with
`--capture-device PART-OF-ITS-NAME`. If `odx capture test` reports digital silence, the system is not letting the
gateway hear the microphone; see [Troubleshooting](#troubleshooting).

On Linux the inputs are the sound cards that can record, as ALSA knows them, and the gateway opens the microphone's
ALSA device directly. This path is built and unit-tested but has not recorded from a real microphone on Linux yet
(README, "Linux").

In **Tune**, choose "An external mic". A microphone on the gateway's computer is listed there by name.

### A microphone on the device in your hand (browser)

A laptop or phone at the listening seat can record with its own microphone or a USB microphone plugged into it.

Browsers allow microphone input only on a secure page. Open the UI at `https://<gateway>:7342` (the gateway's HTTPS
port) and accept the certificate warning, or trust odx's certificate authority, which the gateway offers at
`/odx-ca.pem`. On the gateway's computer itself, `http://localhost:7341` also works.

In **Tune**, choose "An external mic" and pick the microphone. The sweep can then play in three ways:

- **Through the DEQX streamer.** The gateway plays it and puts the unit back afterwards. Needs `measure`, `stream`
  and `level`.
- **Through this browser**, to whatever the device's sound output reaches (USB, HDMI, AirPlay). No write class.
- **"I'll play the file myself."** Download the sweep, press the button, and start playback on any player. The
  file starts with a short click that marks the sweep, so the timing need not be exact. No write class.

### A recording made elsewhere

No write class.

```
odx sweep sweep.wav                                   # write the sweep file
odx measure recording take.wav --name "left seat" --channel L --cal CAL-ID
odx import measurement impulse.wav --name "left" --channel L    # an impulse response, e.g. from REW
```

Use the same sweep settings for `measure recording` as for `sweep`. The Measure page has the same two uploads at
the bottom.

### Looking at measurements

**Library › Measurements** shows every stored measurement: frequency response, phase and group delay, step
response, waterfall, spectrogram, decay per band and distortion. **Library › Runs** groups them by when and how
they were taken. From the command line: `odx measure ls`, `odx measure show ID`, `odx measure export ID FILE.wav`.

To average several microphone positions, make a group: `odx measure group create NAME --left ID,ID --right ID,ID`
(the first ID is the centre position).

## Speaker correction

Needs `profile` to install. The guided run needs all five classes. Designing and previewing need none.

A speaker correction flattens each speaker's own response and, optionally, its phase. It is designed from a
measurement at 1 m, with the room cut out by a time window, and installed on the unit as a new profile. Your
existing profiles are not changed.

**Guided, in Tune › Speaker.** Put the microphone 1 m in front of the left speaker, on the axis between the
midrange and the tweeter, pointing at the speaker. Press "Start measuring". The run stops for you to move the
microphone to the right speaker. The sweeps run with the correction bypassed. At the end you can install the
result as a new profile, compare it with the profile you had, and keep it or go back.

**By hand, in the Speaker correction editor** (linked from Tune). Choose the left and right measurements, adjust
the settings, and press Preview. The settings:

| Setting | Default | Meaning |
|---|---|---|
| Window | each measurement's suggestion | How much of the impulse is used. It ends just before the first reflection. The correction works above 1 / window. |
| Max boost | 3 dB | The most the filter may raise |
| Max cut | 20 dB | The most it may lower |
| Up to | 20 kHz | The highest corrected frequency |
| Smoothing | 1/12 octave | Smoothing of the measured response |
| Phase correction | on | Also undoes the speaker's phase over the corrected band. Off corrects the level only. |
| Outputs | 2 and 3 | The outputs the filters go on. The others stay silent in the new profile. |

The preview shows the measured response, the filter and the predicted result, with phase and step views. "Review
changes" then lists what installing will do before you confirm.

**From the command line.**

```
odx correct --left L_ID --right R_ID                      # preview
odx correct --left L_ID --right R_ID --install my_speakers
odx profile use my_speakers
```

**A filter made elsewhere.** The editor's "Install a filter from a WAV instead" takes a filter from rePhase, REW,
Acourate or Audiolense: mono goes to both outputs, stereo to left and right, at most 4096 taps at 48 kHz. From the
command line: `odx import fir FILE.wav --name NAME --outputs 2,3`. The tweeter rule in the README applies.

## In-room correction

Needs `profile` to install.

This designs a filter from sweeps taken at the listening seat instead of at 1 m. It reads each frequency through a
window that is long in the bass and short in the treble, so the room's modes count and its later reflections do
not. It brings the response to a target curve, and can also correct timing that a level correction cannot reach.
The result is stacked on the profile the seat was measured through, and installed as a new profile.

In the Speaker correction editor, choose **Design from: In the room, at the seat**. Pick each side's seat sweep.
You can add more positions around the seat, 30 to 40 cm apart; they are averaged with the main one. Set the
frequency range and the target, and optionally turn on excess-phase correction (best with several positions).

```
odx correct --room --left L_SEAT --right R_SEAT
odx correct --room --left L_SEAT --right R_SEAT --more-left ID,ID --more-right ID,ID --phase --install my_room
```

## Listen before installing

Needs `profile`. Needs music playing through odx's network player ([Streaming players](#streaming-players)).

You can hear a designed filter on real music, A/B against the installed profile, without installing it. While you
listen, the unit plays the active profile's bypass and the gateway does the filtering for both A and B. Switching
is a short crossfade inside the gateway, so A and B are level with each other and the unit is not touched. When
you stop, the bypass is turned off again.

In the Speaker correction editor, after a preview, open **Listen before installing** and press "Listen to it".
**A** is the installed profile, **B** the new filter. Keys A and B switch; Space swaps. Press "Stop listening" when
done.

```
odx audition start --left L_ID --right R_ID     # a, b or Enter to switch, q to stop
odx audition stop
```

It starts only when it can be done faithfully, and says why when it cannot. The usual reasons: nothing is playing
through odx's player, the unit is on another input, the active profile is already bypassed or has no bypass, or a
comparison is running. It ends by itself when the music stops, when the unit's input or profile changes, or two
minutes after the page that started it goes away. While it runs, other profile, EQ and measurement writes are
refused.

## Room EQ

Needs `tone` to apply. The guided run needs all five classes. Previewing needs none.

Room EQ tames the bass modes at your listening seat and shapes the response toward a target curve, from 25 to
500 Hz. Above that it leaves the speakers alone. The result is a set of parametric EQ bands, saved as an EQ set.

**Guided, in Tune › Room.** Choose the microphone, a target curve, how many takes per speaker, and the most boost
allowed (0 dB means cuts only). Keep the microphone at the seat, pointing at the ceiling. At the end you can play
the new EQ, compare it with the one you had, and keep it or go back.

The target curves offered: a default with some bass lift, flat, and three published in-room targets (Harman 2013,
B&K 1974, Dolby Atmos music room).

**By hand, in the Room EQ editor** (linked from Tune). It shows the response at your seat, the bands and the
target. You can edit bands, auto-fit to the target, and save sets.

**From the command line.**

```
odx roomeq --left L_SEAT --right R_SEAT               # propose cuts
odx peq save before-room-eq                           # keep what you have
odx roomeq --left L_SEAT --right R_SEAT --apply       # write them to the EQ
odx roomeq --group seat                               # from a group of positions
```

With a group, peaks that the positions disagree on are left alone.

## Checking the result

Needs `measure`, `stream` and `level` to measure. Reading a report needs none.

**Tune › Validate** measures both sides at the seat through the correction and EQ that are playing, and compares
the result with the target: per third octave with tolerance bands, left against right, the decay before and after,
and pre-ringing. The verdict is scored from 25 to 500 Hz within ±3 dB.

```
odx validate now                                  # measure both sides and print the report
odx validate --left ID,… --right ID,…             # a report from measurements you already have
```

## Comparing and blind tests

Needs `measure`. A comparison switches profile, EQ and volume by itself; that is what the class allows.

The **Compare** page compares two to four options: a profile, its bypass, or a profile with an EQ set. Every
option is turned down to match the quietest one at your seat, so none wins by being louder. The loudness is
predicted from sweeps taken at the seat, which you choose on the page.

Three ways to listen:

- **Labelled.** You know which is which.
- **Blind.** The options are shuffled and numbered. Rate what you hear; the order is shown at the end.
- **ABX.** Two options. In each trial you say whether X is A or B. The result gives your score and how likely
  guessing would do as well.

Switch with the keys on the pads (A, B, or 1, 2 when blind). The volume buttons move all options together. "End
and reveal" finishes a comparison; earlier results are kept with your ratings.

While a blind or ABX comparison runs, every page, the command line and the MCP tools hide the profile, EQ and
volume that are playing.

```
odx compare new --a my_speakers --b my_speakers:bypass --blind
odx compare new --a my_speakers@evening --b my_speakers@off --abx --trials 12
odx compare                   # the one in progress and recent ones
odx compare play ID 1
odx compare abx ID            # an interactive ABX test in the terminal
odx compare end ID
```

`PROFILE:bypass` is a profile's bypass, `@SET` an EQ set, `@off` no EQ.

## Live measurement with music

Needs `measure`; playing a track also needs `stream` (and `level` if you set a volume). Needs ffmpeg and a
microphone.

odx can measure the room's response while music plays, by comparing the microphone with what it sends. Each
frequency carries a coherence value: where it is low, room noise or a quiet passage outweighs the music and the
reading says little.

Two sources:

- **A track from the music folder** (`--music-dir`, default `~/Music`), played through the unit's streamer. Start
  it from **Listen › Live response**, or `odx live start PATH`.
- **The music a network player is playing to odx.** Press "Measure while this plays" on the **Play** page. Nothing
  is played, switched or set by the measurement.

Every change of profile, bypass or EQ while the music plays starts its own average. Give each at least 10 seconds,
then lay them over each other. "Stop and store" (or `odx live stop`) keeps each one as a measurement.

## Streaming players

Needs `--frontends`, ffmpeg, and `stream` for the controls on the Play page.

odx can be a network player. Whatever plays to it passes through the gateway to the unit, which makes live
measurement and "Listen before installing" possible with any music.

Start the gateway with the front ends you want:

```
odx serve --frontends airplay,spotify --writes level,stream
```

| Front end | Plays from |
|---|---|
| `airplay` | An iPhone, iPad or Mac (AirPlay 1) |
| `spotify` | The Spotify app (Spotify Connect; needs go-librespot installed) |
| `upnp` | A UPnP / DLNA controller |
| `slimproto` | Roon and Lyrion, as a Squeezebox player |

The player appears as "odx". On the **Play** page:

- **Output to the DEQX.** *Wired* plays to an audio device on the gateway's computer, such as the unit's USB input
  (on Linux through `aplay`, to the ALSA device itself; built and unit-tested, not yet played on real hardware).
  *Wireless* lets the unit's own streamer play the gateway's stream over the network, a few seconds behind; it
  needs `--wireless-out` (README, "Turning features on").
- **The unit's input is yours to switch.** odx does not change it when music starts. When the unit is on another
  input, the page offers the switch as one button (it needs `level`); `odx source usb` does the same.
- **Volume** stays on the unit. Nothing that plays to odx can raise it.
- **Controller volume.** By default the volume slider in the controlling app is ignored. "Follow downward only"
  lets it turn the music down, never up.

From the command line: `odx streamer`, `odx streamer output wired DEVICE`, `odx streamer test` (a quiet test
signal), `odx streamer frontend airplay off`.

For Roon titles and artwork, enable the "odx" extension in Roon ([ROON.md](ROON.md)). The details of each front
end are in [STREAMER.md](STREAMER.md).

## Undo and restore points

**Undo.** After any EQ or profile-select write, the pages show an Undo toast. `odx undo` does the same: it puts
back the profile, bypass state and EQ from just before the last such write. It is one level and works once. It does
not cover trims, delays, or renaming, duplicating, deleting and importing profiles. A deleted profile is gone
unless you exported it.

**EQ sets.** Before changing the EQ by hand, save it: `odx peq save NAME`. `odx peq use NAME` brings it back.

**Restore points.** A guided run in Tune changes what the unit plays while it works: it tries EQs, switches a
profile to its bypass, turns the EQ off. Before its first change the gateway records the profile and EQ that were
playing, and the run puts them back at its end. If a run is interrupted (a closed tab, a lost connection):

- After three minutes of silence from the run, the gateway puts things back by itself (`--restore-idle` changes
  the time; a negative value means never).
- Otherwise the pages show a banner, "A measurement run was interrupted", with "Put it back" and "Keep what
  plays".
- If someone changed the unit during the run, the gateway puts nothing back by itself. It only offers.

```
odx restore-point             # what is pending, if anything
odx restore-point restore     # put it back
odx restore-point release     # keep what plays
```

**Profile exports.** `odx profile export NAME` saves a profile to a file. `odx profile import FILE --name NEW`
puts it on the unit as a new profile; the name must not exist there yet, and the file's filters pass the same
checks as any upload. Keep exports of the profiles you care about.

## Troubleshooting

**The gateway cannot reach the unit (`no route to host`).** On macOS: the system keeps a new program off the local
network until you allow it. Click Allow if the Mac asks, or open System Settings › Privacy & Security › Local Network and turn
`odx` on. macOS grants this per program, so a binary at a new path may need it again. `make install` checks for
this and warns. On Linux there is no such permission: the message means what it says, and the unit's address or
the network is where to look.

**The unit is not found.** The gateway looks for `deqxy3.local` (the control box) and `deqx-gen-4.local` (the
streamer), the factory names. If your network does not resolve them, pass the addresses:
`odx serve --unit 192.0.2.10 --streamer 192.0.2.11`, or set `ODX_UNIT` and `ODX_STREAMER`. While the unit cannot
be reached, the gateway's error says where it is looking.

**"writes of class … are off on this gateway".** The gateway is read-only for that class. The message names the
class and the flag: start `odx serve --writes` with it (or `all`). For an installed gateway, add the two lines
`--writes` and the list to the serve-flags file (`~/Library/Application Support/odx/serve-flags` on macOS,
`~/.config/odx/serve-flags` on Linux) and run `make install` again.
`odx status` shows which classes are on.

**A volume change is refused as "above the ceiling".** Raise `--max-volume` if the level is safe on your system.
The sweep and noise ceilings follow it down but not up: set `--max-sweep` and `--max-noise` too if you need them
higher (they default to −20 and −25 dB).

**Controls work on the gateway's computer but not from another device's browser.** Writes are accepted only from the gateway's
own page, opened by IP address, `localhost` or the computer's `.local` name. If you reach it under another name, start
the gateway with `--allowed-host NAME`.

**The browser will not use the microphone.** Open the page over HTTPS on port 7342, or on the gateway's
computer at `http://localhost:7341`. To avoid the certificate warning, download `/odx-ca.pem` from the gateway and trust it on
the device.

**The gateway's microphone records silence, or cannot be opened.** On macOS: the system gives microphone access per
program.
Grant it in System Settings › Privacy & Security › Microphone to the program running the gateway: Terminal when
you run `odx serve` by hand, `~/.local/bin/odx` for the installed service. Running `odx capture test` may bring up
the prompt. Also check that the input's volume in Audio MIDI Setup is not at zero.

On Linux there is no permission to grant per program. Silence usually means the microphone's capture switch is
muted or its level is at zero: open `alsamixer`, choose the card with F6, show capture with F4, unmute and raise
it. "Could not be opened" means either that another program is recording from the same device (the gateway opens
the ALSA device itself, which one program at a time can; PipeWire and PulseAudio let go of a microphone nothing is
recording from), or that the gateway's user may not use sound devices: a service on a machine nobody is logged
into usually needs its user in the `audio` group (`sudo usermod -aG audio $USER`). Logging in again is not enough
for the installed service: it takes the group up only when the user's service manager starts again, so reboot, or
run `sudo systemctl restart user@$(id -u).service` and then `systemctl --user restart odx`. The same holds for the
wired output's device.

On Linux the microphone is opened at a rate of its own and ffmpeg converts to the recording's, so nothing in ALSA
resamples a measurement. That is certain for a USB microphone, whose rates the kernel lists. For any other kind of
input (a built-in codec, an I2S or HDMI input) they are not known before it is opened: it is asked for the
recording's rate, 48 kHz, and if it does not have that rate ALSA resamples, crudely where its plugins package
(`libasound2-plugins` on Debian) is not installed. Measure with a USB microphone.

**"no microphone capture or music decoding" in the log.** ffmpeg was not found. Install it (macOS: `brew install
ffmpeg`; Linux: your distribution's package, e.g. `sudo apt install ffmpeg`), or point to it with `--ffmpeg PATH`.

**Spotify does not appear.** The `spotify` front end needs go-librespot (macOS: `brew install go-librespot`;
Linux: its project's release on the `PATH`, for the installed service in `/usr/local/bin`) and `--frontends` naming it.

**The music is muted and a red banner says setup mode is on.** Press "Turn off setup mode", or run `odx setup
off`.

**`make install` refuses to restart the gateway.** Something is in progress: a measurement, a comparison or
playback. Finish or stop it and run `make install` again. `deploy/install.sh --check` only asks.

**Something else.** The gateway's log is `~/Library/Logs/odx.log` for the installed service on macOS and
`journalctl --user -u odx` on Linux, or the terminal where you ran `odx serve`. `odx diag` lists the unit's own diagnostic logs.
