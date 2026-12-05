#!/bin/sh
# Builds odx into ~/.local/bin and installs the always-on launchd agent for the gateway (io.odx.gateway).
#
#   deploy/install.sh           build, check that nothing is in progress, install and restart the gateway
#   deploy/install.sh --check   only say whether the gateway could be restarted now (exit 0) or not (exit 3)
#
# ODX_FORCE_INSTALL=1 skips the checks; ODX_INSTALL_NO_CHECK=1 skips the after-install check that the gateway reached the unit. ODX_INSTALL_GATEWAY (default http://127.0.0.1:7341) and
# ODX_INSTALL_TIMEOUT (seconds per request, default 3) are for the tests (deploy/install_guard_test.go).
#
# Extra arguments for `odx serve` go in ~/Library/Application Support/odx/serve-flags, one per line (blank lines and
# lines starting with # are skipped); every install appends them to the agent's ProgramArguments, which are otherwise
# only `serve --listen :7341`. The gateway is read-only unless they include --writes (e.g. the two lines --writes and
# all); the install says so when they do not. It advertises no network player (AirPlay, Spotify Connect, UPnP,
# Squeezebox) unless they include --frontends (e.g. the two lines --frontends and airplay,spotify).
set -eu
cd "$(dirname "$0")/.."
BIN="$HOME/.local/bin/odx"
LOG="$HOME/Library/Logs/odx.log"
LABEL=io.odx.gateway
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
APP="$HOME/Library/Application Support/odx"
FLAGS="$APP/serve-flags"
GATEWAY="${ODX_INSTALL_GATEWAY:-http://127.0.0.1:7341}"
TIMEOUT="${ODX_INSTALL_TIMEOUT:-3}"
FORCE="${ODX_FORCE_INSTALL:-0}"

refuse() {
  echo "odx: $1, or set ODX_FORCE_INSTALL=1." >&2
  exit 3
}

# fetch PATH asks the running gateway and sets $answer and $body:
#   none    nothing is listening on the port (no gateway runs: a first install, or it is stopped)
#   absent  the gateway answers 404 (one from before this endpoint existed)
#   ok      200, with the reply in $body
# Anything else refuses the install: a gateway that holds the port and does not answer in time, or answers an error,
# may be busy with exactly what a restart must not cut off, so no answer is never read as "nothing in progress".
fetch() {
  tmp=$(mktemp)
  code=$(curl -s -m "$TIMEOUT" -o "$tmp" -w '%{http_code}' "$GATEWAY$1" 2>/dev/null) && rc=0 || rc=$?
  body=$(cat "$tmp")
  rm -f "$tmp"
  case "$rc" in
    0) ;;
    7) answer=none; return 0 ;; # curl: could not connect, which on this machine means nothing listens there
    *) refuse "the gateway at $GATEWAY holds its port but did not answer GET $1 within ${TIMEOUT}s (curl exit $rc), so whether something is in progress is not known. Wait for it or look at $LOG" ;;
  esac
  case "$code" in
    200) answer=ok ;;
    404) answer=absent ;;
    *) refuse "the gateway at $GATEWAY answered GET $1 with HTTP $code, so whether something is in progress is not known. Look at $LOG" ;;
  esac
}

# guards refuses (exit 3) to restart the gateway under anything a restart would cut off: a restart cuts off a
# switch part-way and the listener's next tap, and a gateway that keeps no comparison store loses the comparison.
guards() {
  [ "$FORCE" = 1 ] && return 0
  # The state first: every gateway has it, so it also tells a gateway from something else on the port. Its activity
  # is a playback, an automatic measurement run or a live measurement the gateway is running.
  fetch /api/state
  [ "$answer" = none ] && return 0
  [ "$answer" = ok ] || refuse "what answers at $GATEWAY is not an odx gateway (no /api/state), so nothing can be installed over it. Stop it first"
  activity=$(printf %s "$body" | sed -n 's/.*"activity":{"kind":"\([^"]*\)".*/\1/p')
  [ -z "$activity" ] || refuse "the gateway is busy (activity: $activity); not restarting it under that. Wait for it"
  fetch /api/compare
  [ "$answer" = none ] && return 0
  [ "$answer" = ok ] || refuse "what answers at $GATEWAY is not an odx gateway (no /api/compare). Stop it first"
  active=$(printf %s "$body" | sed -n 's/.*"active":{"id":"\([^"]*\)".*/\1/p')
  [ -z "$active" ] || refuse "comparison $active is in progress; not restarting the gateway under it. End it first"
  # A playback cut off by the restart leaves the streamer playing its file with nobody to stop it.
  fetch /api/play
  [ "$answer" = none ] && return 0
  playing=$(printf %s "$body" | sed -n 's/.*"active":{"id":"\([^"]*\)".*/\1/p')
  [ -z "$playing" ] || refuse "playback $playing is in progress (a test signal or a measurement); not restarting the gateway under it. Wait for it"
  # Someone is playing music to the gateway (Roon, AirPlay, Spotify…): a restart would cut it off mid-track.
  fetch /api/streamer
  [ "$answer" = none ] && return 0
  source=$(printf %s "$body" | sed -n 's/.*"session":{"source":"\([^"]*\)".*/\1/p')
  [ -z "$source" ] || refuse "music is playing to the gateway (from $source); not restarting it mid-track. Stop it first"
  # A sweep a page started (Tune, Measure): the unit is mid-chirp in setup mode, and the result would be lost. A
  # measurement's name cannot fake the field: quotes inside a JSON string are escaped.
  fetch /api/measure
  [ "$answer" = none ] && return 0
  case "$body" in
    *'"running":true'*) refuse "a measurement sweep is running; not restarting the gateway under it. Wait for it" ;;
  esac
  # A live measurement of music. One that has ended is still listed, with running false.
  fetch /api/live
  [ "$answer" = none ] && return 0
  live=$(printf %s "$body" | sed -n 's/.*"session":{"id":"\([^"]*\)","running":true.*/\1/p')
  [ -z "$live" ] || refuse "live measurement $live is running; not restarting the gateway under it. Stop it first"
  return 0
}

if [ "${1:-}" = --check ]; then
  guards
  echo "odx: nothing is in progress on the gateway (or it is not running, or the checks were skipped); it can be restarted."
  exit 0
fi
[ $# -eq 0 ] || { echo "usage: $0 [--check]" >&2; exit 2; }

# Checked before the build, so a refusal costs no build; and again after it, immediately before the restart, since a
# build takes long enough for a comparison or a sweep to start.
guards
mkdir -p "$(dirname "$BIN")" "$(dirname "$LOG")" "$(dirname "$PLIST")"
# Built beside the installed binary and moved into place only once the restart is certain: a refused install leaves
# the binary that is running as the one installed.
NEW="$BIN.new.$$"
TPL=$(mktemp)
trap 'rm -f "$NEW" "$TPL"' EXIT
go build -o "$NEW" ./cmd/odx
guards
mv "$NEW" "$BIN"

# args PLIST prints the plist's ProgramArguments, one per line.
args() {
  n=$(plutil -extract ProgramArguments raw -o - "$1")
  i=0
  while [ "$i" -lt "$n" ]; do
    plutil -extract "ProgramArguments.$i" raw -o - "$1"
    i=$((i + 1))
  done
}

sed -e "s#__BIN__#$BIN#" -e "s#__LOG__#$LOG#" deploy/io.odx.gateway.plist > "$TPL"
# Whether a gateway was installed before, for the warning about write classes at the end.
had_agent=no
if [ -f "$PLIST" ]; then had_agent=yes; fi

launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true

cp "$TPL" "$PLIST"
if [ -f "$FLAGS" ]; then
  while IFS= read -r arg || [ -n "$arg" ]; do
    case "$arg" in '' | '#'*) continue ;; esac
    plutil -insert ProgramArguments -string "$arg" -append "$PLIST"
  done < "$FLAGS"
fi
plutil -lint -s "$PLIST"
# bootstrap fails with "Input/output error" (5) while the previous instance is still being torn down; retry briefly.
for attempt in 1 2 3 4 5; do
  launchctl bootstrap "gui/$(id -u)" "$PLIST" 2>/dev/null && break
  [ "$attempt" = 5 ] && { echo "launchctl bootstrap failed; see: launchctl print gui/$(id -u)/$LABEL" >&2; exit 1; }
  sleep 1
done
echo "odx gateway installed: http://$(ipconfig getifaddr en0 2>/dev/null || echo localhost):7341  (log: $LOG)"
# The gateway makes no writes to the unit or its streamer unless serve --writes allows them (docs/DESIGN.md, "Write
# classes"), and the template never does: that is the owner's line in serve-flags. A gateway from before the classes
# wrote everything, so where one ran before, its becoming read-only is a warning; on a first install, a note.
if ! args "$PLIST" | grep -Eq '^--?writes(=.+)?$'; then
  allow="add the lines --writes and all (or a comma list of level,stream,tone,profile,measure) to $FLAGS and run make install again"
  if [ "$had_agent" = yes ]; then
    echo "odx: WARNING: the gateway is now read-only: $FLAGS has no --writes, so it makes no writes to the unit or its streamer (volume, input, playback, EQ, profiles, measurements). To keep them, $allow." >&2
  else
    echo "odx: the gateway is read-only: it makes no writes to the unit or its streamer until serve --writes allows them. To allow them, $allow."
  fi
fi
# macOS grants Local Network access per binary: a new one may be refused it, silently, until the owner allows it.
# Say so now rather than leave it to be found.
if [ -z "${ODX_INSTALL_NO_CHECK:-}" ]; then
  # A gateway still starting answers nothing, which must not end the installer (set -e) before it has warned.
  connected=""
  unreachable=""
  for i in 1 2 3 4 5 6 7 8 9 10; do
    sleep "${ODX_INSTALL_CHECK_WAIT:-2}"
    state=$(curl -s -m 2 "$GATEWAY/api/state" 2>/dev/null || true)
    connected=$(printf '%s' "$state" | /usr/bin/python3 -c 'import sys,json; print(json.load(sys.stdin).get("connected"))' 2>/dev/null || true)
    [ "$connected" = True ] && break
    case "$state" in *"no route to host"*) unreachable=yes ;; esac
  done
  if [ "$connected" != True ]; then
    if [ "$unreachable" = yes ] || tail -50 "$LOG" 2>/dev/null | grep -q "no route to host"; then
      echo "odx: WARNING: the gateway cannot reach the unit: macOS has not allowed $BIN on the local network. Allow it in System Settings > Privacy & Security > Local Network (click Allow if the Mac asks)." >&2
    else
      echo "odx: WARNING: the gateway has not reached the unit within 20 s; see $LOG" >&2
    fi
  fi
fi
