// Package gateway keeps one connection to the unit, maintains a cached snapshot updated by the unit's pushes, and
// serves it over HTTP and Server-Sent Events. See docs/DESIGN.md.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/fim/odx/internal/capture"
	"github.com/fim/odx/internal/jrpc"
	"github.com/fim/odx/internal/media"
	"github.com/fim/odx/internal/prefs"
	"github.com/fim/odx/internal/secret"
	"github.com/fim/odx/internal/status"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/volumio"
	"github.com/fim/odx/internal/writes"
)

// Config configures a Gateway. Only RPCURL is required.
type Config struct {
	RPCURL    string // ws://unit:9001
	StatusURL string // ws://unit:4320; empty disables /api/status
	LevelsURL string // ws://unit:9002; empty disables /api/levels
	DiagURL   string // http://unit:4321; empty disables /api/diag
	// LevelsLinger keeps the meter connection open this long after the last viewer leaves. Default 5 s.
	LevelsLinger time.Duration
	VolumioURL   string // http://streamer:3000; empty disables /api/stream
	// HostName is this computer's name as people know it ("Alex's Mac mini"), shown where the gateway records from its
	// own microphone. Empty uses the host name.
	HostName string
	Limits   unit.Limits
	// CallTimeout bounds every call to the unit. Default 15 s: a full mixer read takes 80 ms on an idle unit but
	// was measured at up to 8.9 s on a busy one.
	CallTimeout time.Duration
	// SetupResync is how long after a setup-mode change the gateway re-reads the whole mixer: the firmware changes
	// controls (Master drops to -98 dB) without pushing them. Default 3 s.
	SetupResync time.Duration
	// SetupEngageLimit is how long the hold of an acknowledged setup write (controlHold) waits for the unit to show
	// setup (Mode "Speaker Calibration"): until then a Mode report outside setup is a late report of what came
	// before, not the unit leaving setup; after it, a setup that never engaged no longer holds. Default
	// unit.CommandHold (8 s).
	SetupEngageLimit time.Duration
	// TransferTimeout bounds profile import and export, which move whole filter files. Default 60 s.
	TransferTimeout time.Duration
	// Backoff is the first reconnect delay; it doubles up to 10 s. Default 500 ms.
	Backoff time.Duration
	// SourceSettle is how long after a source switch the firmware may still clear mute; a mute requested inside it
	// is held until it ends. Default 4 s (the unit unmuted ~2.9 s after the write in live tests).
	SourceSettle time.Duration
	// Resync re-reads the full mixer state periodically as a safety net for missed pushes. Default 5 min (each read
	// is the unit's heaviest call); <0 disables.
	Resync time.Duration
	// SetupURL is the vendor's setup/calibration app, linked from the UI; empty hides the link.
	SetupURL string
	// UnitHint is added, in brackets, to the state's error while the unit cannot be reached at all: where the gateway
	// looks for it and how to name another place (serve --unit). Empty: nothing is added.
	UnitHint string
	// MeasureURL is the unit's measurement server, wss://unit:9000, open only in setup mode; empty disables sweeps.
	MeasureURL string
	// MaxSweepDB is the highest Master volume a sweep may run at. Default -20 dB: a sweep is a
	// full-band signal at a steady level, so the music ceiling is too loud for it.
	MaxSweepDB float64
	// DataDir holds stored measurements, one JSON file each; empty keeps them in memory only.
	DataDir string
	// EQSetsPath is the JSON file holding named EQ sets and the "EQ off" stash; empty keeps them in memory only.
	EQSetsPath string
	// CalDir holds microphone calibration files, one JSON file each; empty keeps them in memory only. It must not
	// be DataDir.
	CalDir string
	// GroupsPath is the JSON file holding the measurement groups (positions averaged for room EQ); empty keeps
	// them in memory only. It must not be inside DataDir.
	GroupsPath string
	// PrefsPath is the JSON file holding favourites, notes and local input names (internal/prefs); empty keeps them
	// in memory only. It must not be inside DataDir.
	PrefsPath string
	// CompareStorePath is the file holding the comparisons (the active one and the last ended ones), so a restart
	// resumes a comparison in progress; empty keeps them in memory only. It must not be inside DataDir.
	CompareStorePath string
	// CompareKey encrypts CompareStorePath at rest, since it holds the blind secret (the order behind the numbers,
	// every ABX trial's X). Nil writes it as plain JSON, mode 0600: only for systems without a keychain.
	CompareKey secret.Key
	// CompareIdle ends a comparison nobody has acted on for this long (the tab was closed, the listener left): one
	// left "in progress" refuses the next comparison and a reinstall. 0: DefaultCompareIdle; negative: never.
	CompareIdle time.Duration
	// RestorePointPath is the file holding the pending restore point (restorepoint.go): what a measurement run found on
	// the unit before its first write, so a restart still knows what to put back; empty keeps it in memory only. It
	// must not be inside DataDir.
	RestorePointPath string
	// LiveDumpDir, when set, is where each live measurement of a network player's music leaves what its engine was
	// given (the recording and the reference, raw float32 at 48 kHz, five minutes at most): for working out a bad
	// run afterwards. Empty: nothing is kept.
	LiveDumpDir string
	// AuditionPath is the file holding a pending filter audition's restore (audition.go): the profile whose bypass
	// the gateway switched to, put back by the next connection if the gateway stopped before it could. Empty keeps
	// it in memory only. It must not be inside DataDir.
	AuditionPath string
	// AuditionLease is how long an audition lasts without a keepalive or a switch; 0: DefaultAuditionLease.
	AuditionLease time.Duration
	// AuditionStreamGrace is how long the gateway may have nothing playing before an audition ends; 0: 5 s.
	AuditionStreamGrace time.Duration
	// AuditionWatch is how often an audition's footing is checked; 0: 250 ms.
	AuditionWatch time.Duration
	// RestoreIdle is how long a restore point's run may stay silent before the gateway puts the point back by itself.
	// 0: DefaultRestoreIdle (3 minutes); negative: never.
	RestoreIdle time.Duration
	// LabelPoll is how often the unit's input names are read from DiagURL's /sourceButtonNames (GET). Default 30 s.
	LabelPoll time.Duration
	// MeasurePoll is how often a running sweep asks the unit whether it is still playing. Default 1 s, as the stock
	// app does.
	MeasurePoll time.Duration
	// MaxNoiseDB is the highest Master pink noise or a tone may play at through the streamer. Default -25 dB: a
	// steady signal, full-band or concentrated at one frequency, for as long as it plays.
	MaxNoiseDB float64
	// Music is the music folder tracks are played from (GET /api/music, live measurement); nil or an empty root
	// disables it.
	Music *media.Library
	// Capture records from a microphone on this machine (the UMIK-1) for automatic and live measurements; nil
	// disables them, and CaptureProblem says why (e.g. no ffmpeg).
	Capture        capture.Source
	CaptureProblem string
	// CaptureDevice is the piece of the input's name to record from; default "umik".
	CaptureDevice string
	// PlaybackBaseURL is the URL the streamer reaches this gateway at (e.g. http://192.0.2.170:7341). Empty: the
	// address of ours on the streamer's network, at ListenPort.
	PlaybackBaseURL string
	// ListenPort is the HTTP port the gateway listens on, for the URLs handed to the streamer. Default 7341.
	ListenPort int
	// PlayStartTimeout bounds the wait for the streamer to report playing a stream we gave it. Default 15 s.
	PlayStartTimeout time.Duration
	// LiveMinStoreSeconds is the least music a live state needs to be stored as a measurement. Default 10.
	LiveMinStoreSeconds float64
	// BrowserMicGrace is how long a live measurement waits for a browser's microphone that went away (the page left
	// or reloaded, the phone locked) before it ends. Default 2 min.
	BrowserMicGrace time.Duration
	// MusicClock is the time music plays in: a playback's limit is counted on it, a browser microphone's absence
	// is filled with as much silence as it has run, and the streamer's reference (what a network player sent) is
	// stamped and laid on the recording in it. Nil is the wall clock, which is what a streamer plays in; tests
	// that pace their fake streamer to what a loaded machine's live engine keeps up with give it that pace.
	MusicClock func() time.Time
	// PlayPoll is how often the streamer's state is read during a playback. Default 500 ms.
	PlayPoll time.Duration
	// PlayHoldLimit is how long a held playback (POST /api/play with "hold") keeps the unit on the streamer after the
	// file ends, waiting for its release. Default 60 s.
	PlayHoldLimit time.Duration
	// StreamLead is the silence before every test signal the streamer plays: the DEQX locks onto the streamer's
	// output only once it plays, and swallows the file's first ~5.2 s (measured 2026-11-11 with a 200 Hz–2 kHz sweep:
	// the first sound heard was 1.7 s into it, after 3.5 s of silence), and in 2 of 20 takes the level settled only
	// ~7.5 s in. Default 8.5 s; negative for none.
	StreamLead time.Duration
	// StreamTail is the silence after every test signal: when the file ends, the streamer drops the ~2 s still in
	// its buffer, then replays the file (the gateway stops it at the replay, whose lead is silent). Default 4 s;
	// negative for none.
	StreamTail time.Duration
	// VolumeReassert are the moments after a playback starts at which the gateway sets its Master again (a 0.5 dB
	// nudge down and back): Volumio applies its own stored volume to the DEQX as it starts playing, racing the
	// gateway's, and the unit can report the gateway's value while playing Volumio's (seen live 2026-11-11, sweeps
	// 15 dB low). Default 1.5, 3.5, 5.5 and 7.5 s, inside StreamLead's silence.
	VolumeReassert []time.Duration
	// PlaybackHoldEvery and PlaybackHoldFor tune the hold on Master of a playback that sets no level of its own
	// (music for a live measurement, a comparison's music): nudged this often, for this long after the streamer
	// reports playing, then checked. Defaults 1.5 s and 4 s (the DEQX swallows about 5 s of a stream's start).
	PlaybackHoldEvery time.Duration
	PlaybackHoldFor   time.Duration
	// PlaybackHold switches that hold on (serve --playback-hold). Off, such a playback is as it has been since
	// 2026-11-11: nothing holds Master while the streamer starts. It changes what happens during everyday listening,
	// so it is off until it has been proven on a unit with its owner present.
	PlaybackHold bool
	// Streamer configures the gateway as a network player (docs/STREAMER.md). The hub, its outputs and the API are
	// always there; the zero value runs no front end.
	Streamer StreamerConfig
	// UI is served at /. Nil serves nothing there.
	UI fs.FS
	// AllowedHosts are the host names (besides IP literals and localhost) a browser page may be served from and
	// still write: see internal/origin. The CLI defaults it to the machine's mDNS name.
	AllowedHosts []string
	// MCP, when set, builds the handler served at /mcp from the gateway's own API handler (the tools call that
	// in-process, so every check here applies to them). It is mounted outside the /api write guard, which could not
	// judge it (the in-process calls carry no browser headers); the MCP handler applies the same origin rule itself.
	// A nil result serves nothing at /mcp.
	MCP func(api http.Handler) http.Handler
	// Writes is the classes of writes to the unit and its streamer the gateway makes (serve --writes); the zero
	// value makes none: the gateway is read-only unless told otherwise (writes.go).
	Writes writes.Set
	Logger *slog.Logger
}

// Snapshot is everything the gateway knows about the unit. It is immutable once published.
type Snapshot struct {
	Connected   bool    `json:"connected"`
	Error       string  `json:"error,omitempty"`
	MaxVolumeDB float64 `json:"maxVolumeDb"`
	// Writes is the classes of writes the gateway allows (Config.Writes), for the pages to disable what is off.
	Writes   []writes.Class `json:"writes"`
	SetupURL string         `json:"setupUrl,omitempty"`
	Sources  []unit.Source  `json:"sources"`
	// SourceLabels is the name shown for each source: a local name, the unit's own (if changed on the unit), or the
	// default, with where it came from.
	SourceLabels map[unit.Source]unit.SourceLabel `json:"sourceLabels"`
	Profile      string                           `json:"profile"`
	Bypassed     bool                             `json:"bypassed"`
	Profiles     []unit.Profile                   `json:"profiles"`
	Delays       [8]int                           `json:"delays"`
	PEQ          []unit.Band                      `json:"peq"`
	PEQOff       bool                             `json:"peqOff"` // the active profile variant's EQ is off, its bands stashed for "on"
	// PEQStale: the last read of the unit's bands failed (after a profile switch, a write's read-back, a re-read), so
	// PEQ is what was read before it and may be another profile's or from before a write. Clients must not write it
	// back anywhere while it is set; the next read that works clears it.
	PEQStale  bool      `json:"peqStale,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
	// PrefsRev counts changes to the favourites and notes (GET /api/prefs), so clients know when to read them again.
	// It says nothing about what plays.
	PrefsRev uint64 `json:"prefsRev"`
	unit.State
	// Blind is set while a blind or ABX comparison runs. Clients then get the snapshot with everything that would
	// tell the contenders apart hidden (Masked names those fields; volumeDb is the listener's base volume); the
	// gateway itself always works on the real values.
	Blind  bool     `json:"blind"`
	Masked []string `json:"masked,omitempty"`
	// Compare is the comparison in progress, if any.
	Compare *CompareState `json:"compare,omitempty"`
	// Undo is what POST /api/undo would restore, if anything (hidden while a blind test runs).
	Undo *UndoInfo `json:"undo,omitempty"`
	// Activity is a playback, automatic measurement or live measurement the gateway is running, if any.
	Activity *Activity `json:"activity,omitempty"`
	// Audition is the filter audition in progress, if any (GET /api/audition has the rest): while it runs, the
	// unit's bypass is the gateway's and the gateway filters the stream.
	Audition *AuditionBrief `json:"audition,omitempty"`
	// Streamer is what a network player is playing to the gateway, if anything (GET /api/streamer has the rest).
	Streamer *StreamerBrief `json:"streamer,omitempty"`
	// StreamerRev counts changes to the rest of the streamer's state (output, front ends, volume mode), so clients
	// know when to read GET /api/streamer again.
	StreamerRev uint64 `json:"streamerRev"`
	// RestorePoint is the pending restore point of a measurement run, if any (hidden while a blind test runs): what
	// POST /api/restore-point/restore would put back. It is filled in as the snapshot is served (public).
	RestorePoint *RestorePointBrief `json:"restorePoint,omitempty"`
	// rp is that point and rpLive whether its run is still heard from.
	rp     *restorePoint
	rpLive bool
	// cmpApplied is the level offset in effect for the comparison: Master − the listener's base volume.
	cmpApplied float64
}

// CompareState is the comparison in progress as the snapshot shows it.
type CompareState struct {
	ID      string `json:"id"`
	Mode    string `json:"mode"`
	Current string `json:"current,omitempty"` // the label playing
	// BaseDB is the listener's volume: Master less the offset in effect, so it stays put when the comparison
	// switches and follows the listener's own volume changes.
	BaseDB float64 `json:"baseDb"`
}

// Gateway is safe for concurrent use.
type Gateway struct {
	cfg Config
	log *slog.Logger

	mu     sync.Mutex
	snap   Snapshot
	client *unit.Client // nil while disconnected
	subs   map[chan Snapshot]struct{}

	vol     volumeCoalescer
	meters  meterHub
	measure measureHub
	eq      *eqStore
	cals    *calStore
	groups  *groupStore
	prefs   *prefs.Store

	labelsMu sync.Mutex
	labels   labelState

	resyncSoon chan struct{} // asks the session for a full mixer re-read after SetupResync

	diagMu    sync.Mutex
	diagCache []diagEntry
	diagAt    time.Time

	muteMu   sync.Mutex
	muteLast bool
	muteAt   time.Time

	lastSourceAt time.Time // guarded by mu

	// peqMu serialises PEQ read-modify-writes; profileBusy allows one profile operation at a time (its background
	// part included), because the unit's profile operations are slow and overlap badly.
	peqMu       sync.Mutex
	profileBusy sync.Mutex
	undo        undoSlot
	rp          restoreHub

	// pushSeq counts clientSync pushes; pushedAt records the count when each element was last pushed, so a slow full
	// read (resync) never overwrites an element that a push updated while the read was in flight.
	pushSeq  uint64
	pushedAt map[string]uint64
	// controlHold covers a unit that keeps reporting the old Control after our acknowledged Control write
	// (2026-11-09: Control stayed 7 after the write of 9, so Mode 4 read as optical1 and sweeps were refused). While
	// held, reports of stale are ignored and reports of written change nothing; any other value, Mode leaving 4, or
	// a new session releases it. stale < 0 means no hold. After a setup write (written ControlSetupOn), Mode reports
	// outside setup release it only once setup has been seen (setupSeen) or SetupEngageLimit has passed (at): before
	// that they are the unit's late reports of what came before (its pushes lag 0.3-0.8 s), not setup ending.
	controlHold controlHold

	statusMu    sync.Mutex
	statusCache *status.Status
	statusErr   error
	statusAt    time.Time

	volumio *volumio.Client

	cmp compareHub
	aud auditionHub
	// runScores keeps the runs' validation scores (GET /api/runs).
	runScores runScoreCache

	play playHub
	// holdMem is what a hold on Master that failed leaves for the next (masterHold), shared by the wireless
	// output's hold and each playback's.
	holdMem holdMemory
	live    liveHub
	str     streamerHub
}

func New(cfg Config) *Gateway {
	if cfg.CallTimeout == 0 {
		cfg.CallTimeout = 15 * time.Second
	}
	if cfg.LevelsLinger == 0 {
		cfg.LevelsLinger = 5 * time.Second
	}
	if cfg.SetupResync == 0 {
		cfg.SetupResync = 3 * time.Second
	}
	if cfg.TransferTimeout == 0 {
		cfg.TransferTimeout = 60 * time.Second
	}
	if cfg.Backoff == 0 {
		cfg.Backoff = 500 * time.Millisecond
	}
	if cfg.SourceSettle == 0 {
		cfg.SourceSettle = 4 * time.Second
	}
	if cfg.Resync == 0 {
		cfg.Resync = 5 * time.Minute
	}
	if cfg.MaxSweepDB == 0 {
		cfg.MaxSweepDB = -20
	}
	// A sweep may never be allowed louder than the volume ceiling: SetVolume would refuse it after the request had
	// already been accepted and the hub claimed.
	if !(cfg.MaxSweepDB <= cfg.Limits.MaxVolumeDB) { // NaN-safe
		cfg.MaxSweepDB = cfg.Limits.MaxVolumeDB
	}
	if cfg.MaxNoiseDB == 0 {
		cfg.MaxNoiseDB = -25
	}
	if !(cfg.MaxNoiseDB <= cfg.Limits.MaxVolumeDB) { // NaN-safe, as the sweep cap
		cfg.MaxNoiseDB = cfg.Limits.MaxVolumeDB
	}
	if cfg.CaptureDevice == "" {
		cfg.CaptureDevice = capture.DefaultDevice
	}
	if cfg.ListenPort == 0 {
		cfg.ListenPort = 7341
	}
	if cfg.PlayStartTimeout == 0 {
		cfg.PlayStartTimeout = 15 * time.Second
	}
	if cfg.LiveMinStoreSeconds == 0 {
		cfg.LiveMinStoreSeconds = 10
	}
	if cfg.BrowserMicGrace == 0 {
		cfg.BrowserMicGrace = 2 * time.Minute
	}
	if cfg.SetupEngageLimit == 0 {
		cfg.SetupEngageLimit = unit.CommandHold
	}
	if cfg.MusicClock == nil {
		cfg.MusicClock = time.Now
	}
	if cfg.VolumeReassert == nil {
		cfg.VolumeReassert = []time.Duration{1500 * time.Millisecond, 3500 * time.Millisecond, 5500 * time.Millisecond, 7500 * time.Millisecond}
	}
	if cfg.StreamTail == 0 {
		cfg.StreamTail = 4 * time.Second
	}
	if cfg.StreamLead == 0 {
		cfg.StreamLead = 8500 * time.Millisecond
	}
	if cfg.PlayHoldLimit == 0 {
		cfg.PlayHoldLimit = 60 * time.Second
	}
	if cfg.PlayPoll == 0 {
		cfg.PlayPoll = 500 * time.Millisecond
	}
	if cfg.LabelPoll == 0 {
		cfg.LabelPoll = 30 * time.Second
	}
	if cfg.MeasurePoll == 0 {
		cfg.MeasurePoll = time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	g := &Gateway{
		cfg:         cfg,
		log:         cfg.Logger,
		subs:        map[chan Snapshot]struct{}{},
		pushedAt:    map[string]uint64{},
		controlHold: controlHold{stale: -1, written: -1},
		resyncSoon:  make(chan struct{}, 1),
		snap:        Snapshot{MaxVolumeDB: cfg.Limits.MaxVolumeDB, Writes: allowedList(cfg.Writes), SetupURL: cfg.SetupURL, Sources: unit.Sources, Profiles: []unit.Profile{}, PEQ: []unit.Band{}, Error: "connecting"},
	}
	g.vol.timeout = cfg.CallTimeout
	g.vol.onApplied = g.confirmVolume
	if cfg.VolumioURL != "" {
		g.volumio = volumio.New(cfg.VolumioURL)
	}
	g.measure.store = newMeasureStore(cfg.DataDir)
	if err := g.measure.store.load(); err != nil {
		g.log.Warn("stored measurements", "dir", cfg.DataDir, "err", err)
	}
	g.cals = newCalStore(cfg.CalDir)
	if err := g.cals.load(); err != nil {
		g.log.Warn("microphone calibrations", "dir", cfg.CalDir, "err", err)
	}
	g.eq = newEQStore(cfg.EQSetsPath)
	if err := g.eq.load(); err != nil {
		g.log.Error("EQ sets", "err", err)
	}
	if w := g.eq.loadWarning(); w != "" {
		g.log.Warn("EQ sets: " + w)
	}
	g.groups = newGroupStore(cfg.GroupsPath)
	if err := g.groups.load(); err != nil {
		g.log.Error("measurement groups", "err", err)
	}
	g.prefs = prefs.New(cfg.PrefsPath)
	if err := g.prefs.Load(); err != nil {
		g.log.Error("preferences", "err", err)
	}
	g.initStreamer()
	g.snap.SourceLabels = g.currentLabels()
	g.cmp.init()
	g.cmp.store = compareStore{path: cfg.CompareStorePath, key: cfg.CompareKey}
	if err := g.restoreCompares(); err != nil {
		g.log.Error("comparisons", "err", err)
	}
	if err := g.loadRestorePoint(); err != nil {
		g.log.Error("restore point", "err", err)
	}
	g.refreshOff() // until the unit names its active variant, the last one it named stands
	return g
}

// Snapshot returns the current snapshot.
func (g *Gateway) Snapshot() Snapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.snap
}

// Subscribe returns a channel that receives the current snapshot and then every change. Slow subscribers only ever
// see the latest snapshot. Call the returned function to unsubscribe.
func (g *Gateway) Subscribe() (<-chan Snapshot, func()) {
	ch := make(chan Snapshot, 1)
	g.mu.Lock()
	g.subs[ch] = struct{}{}
	ch <- g.snap
	g.mu.Unlock()
	return ch, func() {
		g.mu.Lock()
		delete(g.subs, ch)
		g.mu.Unlock()
	}
}

// update mutates the snapshot under the lock and publishes it if fn reports a change.
func (g *Gateway) update(fn func(s *Snapshot) bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	before := g.snap.VolumeDB
	changed := fn(&g.snap)
	// While the wireless output's hold on Master runs, the volume shown and computed from is its target, not what
	// the unit reports in those seconds (the DEQX's streamer pushing its own, the hold's half-dB dips): masterHold.
	db, gen, on := g.str.hold.masking()
	if !on {
		db, gen, on = g.play.hold.Load().masking()
	}
	if on {
		// Someone has set the volume since the hold last looked: theirs is what counts, at once.
		if asked, commanded, known := g.vol.asked(); asked != gen && known {
			db = commanded
		}
	}
	if on && g.snap.VolumeDB != db {
		if g.snap.VolumeDB = db; db == before && !changed {
			return
		}
		changed = changed || db != before
	}
	if !changed {
		return
	}
	g.snap.UpdatedAt = time.Now()
	for ch := range g.subs {
		select {
		case <-ch: // drop the stale snapshot the subscriber has not read yet
		default:
		}
		ch <- g.snap
	}
}

// unitClient returns the client for the live connection, or nil.
func (g *Gateway) unitClient() *unit.Client {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.client
}

// Run connects and keeps the connection alive until ctx ends.
func (g *Gateway) Run(ctx context.Context) {
	defer g.measure.close() // a sweep connection must not outlive the gateway
	defer g.stopRestore()
	defer g.runStreamer(ctx)()
	backoff := g.cfg.Backoff
	for ctx.Err() == nil {
		connected, err := g.session(ctx)
		g.mu.Lock()
		g.client = nil
		g.mu.Unlock()
		msg := "disconnected"
		if err != nil {
			msg = err.Error()
			if !connected && g.cfg.UnitHint != "" {
				msg += " (" + g.cfg.UnitHint + ")"
			}
		}
		g.update(func(s *Snapshot) bool {
			changed := s.Connected || s.Error != msg
			s.Connected, s.Error = false, msg
			return changed
		})
		if ctx.Err() != nil {
			return
		}
		if connected {
			backoff = g.cfg.Backoff
		}
		g.log.Warn("unit connection lost", "err", msg, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if connected {
			backoff = g.cfg.Backoff // the next attempt after a healthy session starts from the shortest delay
		} else {
			backoff = min(backoff*2, 10*time.Second)
		}
	}
}

// session runs one connection: dial, load state, then serve pushes until the connection ends. connected reports
// whether the session got as far as serving.
func (g *Gateway) session(ctx context.Context) (connected bool, err error) {
	reload := make(chan struct{}, 1)
	trigger := func() {
		select {
		case reload <- struct{}{}:
		default:
		}
	}
	handlers := map[string]jrpc.Handler{
		"MixerBase.clientSync": func(_ context.Context, args []json.RawMessage) (any, error) {
			if len(args) > 0 {
				g.applyElement(args[0])
			}
			return "ok", nil
		},
		"FilterManager.refreshProfile": func(context.Context, []json.RawMessage) (any, error) {
			trigger()
			return "ok", nil
		},
		"ParaEQJRPC.refreshFilters": func(context.Context, []json.RawMessage) (any, error) {
			trigger()
			return "ok", nil
		},
	}
	dctx, cancel := context.WithTimeout(ctx, g.cfg.CallTimeout)
	conn, err := jrpc.Dial(dctx, g.cfg.RPCURL, handlers)
	cancel()
	if err != nil {
		return false, err
	}
	defer conn.Close()
	client := unit.NewClient(conn, g.cfg.Limits)

	// The mixer is required: it carries volume, mute and source. Profile data is best effort, so a missing or
	// failing PEQ or delay service never takes the basic controls offline.
	g.mu.Lock()
	g.releaseControlHold() // a new connection's first read is the unit's word, not an echo of an old write
	g.mu.Unlock()
	if err := g.loadMixer(ctx, client); err != nil {
		return false, err
	}
	g.loadProfileData(ctx, client)
	g.mu.Lock()
	g.client = client
	g.mu.Unlock()
	g.update(func(s *Snapshot) bool { s.Connected, s.Error = true, ""; return true })
	g.log.Info("unit connected", "url", g.cfg.RPCURL)
	go g.restorePendingAudition() // a bypass an audition could not put back before
	if g.cfg.DiagURL != "" {
		lctx, stopLabels := context.WithCancel(ctx)
		polled := make(chan struct{})
		go func() { defer close(polled); g.pollLabels(lctx) }()
		defer func() { stopLabels(); <-polled }()
	}

	var delayed <-chan time.Time // a pending re-read requested through resyncSoon
	var resync <-chan time.Time
	if g.cfg.Resync > 0 {
		t := time.NewTicker(g.cfg.Resync)
		defer t.Stop()
		resync = t.C
	}
	for {
		select {
		case <-ctx.Done():
			g.auditionShutdown() // while the connection is still open, to put the unit back
			return true, nil
		case <-conn.Done():
			return true, conn.Err()
		case <-reload:
			g.loadProfileData(ctx, client)
		case <-resync:
			if err := g.loadMixer(ctx, client); err != nil {
				g.log.Warn("mixer resync failed", "err", err)
			}
			// Another client (the vendor setup app) can switch profiles without any push reaching us.
			g.loadProfileData(ctx, client)
		case <-g.resyncSoon:
			delayed = time.After(g.cfg.SetupResync)
		case <-delayed:
			delayed = nil
			if err := g.loadMixer(ctx, client); err != nil {
				g.log.Warn("mixer re-read after setup mode change failed", "err", err)
			}
			g.loadProfileData(ctx, client)
		}
	}
}

func (g *Gateway) applyElement(raw json.RawMessage) {
	e, err := unit.ParseElement(raw)
	if err != nil {
		g.log.Warn("bad clientSync payload", "err", err)
		return
	}
	g.update(func(s *Snapshot) bool {
		if g.isStaleControl(e) {
			return false
		}
		g.pushSeq++
		g.pushedAt[e.Name] = g.pushSeq
		return s.State.Apply(e)
	})
}

// controlHold is Gateway.controlHold.
type controlHold struct {
	stale, written int
	gen            uint64    // counts holds, so a timer ends only its own
	at             time.Time // when the write was acknowledged
	setupSeen      bool      // a setup write's hold: the unit has shown Mode "Speaker Calibration" since
}

// confirmControl records a Control command the unit acknowledged and holds it against stale reports. Call with
// g.mu held (inside update).
func (g *Gateway) confirmControl(s *Snapshot, idx int) bool {
	g.releaseControlHold()
	h := &g.controlHold
	h.gen++
	if prev, ok := s.State.Control(); ok && prev != idx {
		// Setup's own Mode report may have come before the write's answer.
		h.stale, h.written, h.at, h.setupSeen = prev, idx, time.Now(), s.State.Mode() == unit.ModeCalibration
		if idx == unit.ControlSetupOn {
			// A setup that never engages, with nothing more reported, must not hold for ever.
			gen := h.gen
			time.AfterFunc(g.cfg.SetupEngageLimit+10*time.Millisecond, func() {
				g.update(func(*Snapshot) bool {
					if h.gen == gen && h.stale >= 0 && !h.setupSeen {
						g.releaseControlHold()
					}
					return false
				})
			})
		}
	}
	g.pushSeq++
	g.pushedAt["Control"] = g.pushSeq
	// The hold ends by time, and the unit may report nothing more: look again once it has passed.
	time.AfterFunc(unit.CommandHold+10*time.Millisecond, func() {
		g.update(func(s *Snapshot) bool { return s.State.Refresh() })
	})
	return s.State.Command(idx)
}

// releaseControlHold ends any hold. Call with g.mu held.
func (g *Gateway) releaseControlHold() { g.controlHold.stale, g.controlHold.written = -1, -1 }

// isStaleControl reports an element to ignore under the hold: the unit repeating the Control value our write
// replaced. A different Control value, or Mode leaving 4 (where Control no longer decides the source), releases the
// hold; an echo of the written value leaves it in place, since the stale value has been seen to return after one.
// After a setup write, Mode outside 4 counts as leaving it only once 4 has been seen (or SetupEngageLimit has
// passed): a Mode from before arriving late is not the unit leaving setup. Call with g.mu held.
func (g *Gateway) isStaleControl(e unit.Element) bool {
	h := &g.controlHold
	if h.stale < 0 {
		return false
	}
	switch e.Name {
	case "Mode":
		switch {
		case e.Enum.Selected == unit.ModeCalibration:
			h.setupSeen = true
		case h.written != unit.ControlSetupOn || h.setupSeen || time.Since(h.at) >= g.cfg.SetupEngageLimit:
			g.releaseControlHold()
		}
	case "Control":
		switch e.Enum.Selected {
		case h.stale:
			return true
		case h.written:
		default:
			g.releaseControlHold()
		}
	}
	return false
}

// confirmVolume records a Master volume the unit acknowledged. After setup mode the firmware stops pushing Master
// changes (seen live), so the write's own answer is the evidence. It counts as a push for the resync guard.
func (g *Gateway) confirmVolume(db float64) {
	g.update(func(s *Snapshot) bool {
		g.pushSeq++
		g.pushedAt["Master"] = g.pushSeq
		changed := s.VolumeDB != db
		s.VolumeDB = db
		return changed
	})
}

// confirmMute records a Master mute state the unit acknowledged (its answer to the write); the confirming push
// does not always come (seen live).
func (g *Gateway) confirmMute(muted bool) {
	g.update(func(s *Snapshot) bool {
		g.pushSeq++
		g.pushedAt["Master Mute"] = g.pushSeq
		changed := s.Muted != muted
		s.Muted = muted
		return changed
	})
}

func (g *Gateway) loadMixer(ctx context.Context, c *unit.Client) error {
	g.mu.Lock()
	since := g.pushSeq
	g.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, g.cfg.CallTimeout)
	defer cancel()
	els, err := c.MixerState(cctx)
	if err != nil {
		return err
	}
	g.update(func(s *Snapshot) bool {
		changed := false
		for _, e := range els {
			if g.pushedAt[e.Name] > since || g.isStaleControl(e) {
				continue // a push during the read is newer than what the read returned
			}
			changed = s.State.Apply(e) || changed
		}
		return changed
	})
	return nil
}

// loadProfileData reads everything that depends on the active profile: the list, the active one, delays and PEQ.
// Each part is independent; a failure is logged and leaves that part as it was.
func (g *Gateway) loadProfileData(ctx context.Context, c *unit.Client) {
	cctx, cancel := context.WithTimeout(ctx, g.cfg.CallTimeout)
	defer cancel()
	if list, active, bypassed, err := c.Profiles(cctx); err != nil {
		g.log.Warn("profile list unavailable", "err", err)
	} else {
		g.update(func(s *Snapshot) bool { s.Profiles, s.Profile, s.Bypassed = list, active, bypassed; return true })
		g.sawActive(peqVariant{Profile: active, Bypassed: bypassed})
		g.refreshOff() // the stash belongs to a profile variant; say whether the now-active one is off
		g.prefsSeeProfiles(list)
	}
	if delays, err := c.Delays(cctx); err != nil {
		g.log.Warn("delays unavailable", "err", err)
	} else {
		g.update(func(s *Snapshot) bool { changed := s.Delays != delays; s.Delays = delays; return changed })
	}
	if peq, err := c.PEQ(cctx); err != nil {
		g.log.Warn("PEQ unavailable: the bands in the snapshot are from before this read and are marked stale", "err", err)
		g.peqUnread()
	} else {
		g.update(func(s *Snapshot) bool { s.PEQ, s.PEQStale = peq, false; return true })
	}
}

// sourceSettleRemaining is how long until the last source switch has settled, or 0.
func (g *Gateway) sourceSettleRemaining() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lastSourceAt.IsZero() {
		return 0
	}
	return max(0, g.cfg.SourceSettle-time.Since(g.lastSourceAt))
}

// errOffline is returned for writes while the unit is not connected.
var errOffline = errors.New("unit not connected")

// Status returns the unit's status service snapshot. Results are cached for 10 s and failures for 5 s, so repeated
// requests never hammer the unit.
func (g *Gateway) Status(ctx context.Context) (*status.Status, error) {
	if g.cfg.StatusURL == "" {
		return nil, errors.New("status service not configured")
	}
	g.statusMu.Lock()
	defer g.statusMu.Unlock()
	age := time.Since(g.statusAt)
	if g.statusErr != nil && age < 5*time.Second {
		return nil, g.statusErr
	}
	if g.statusCache != nil && age < 10*time.Second {
		return g.statusCache, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 3*g.cfg.CallTimeout)
	defer cancel()
	s, err := status.Fetch(cctx, g.cfg.StatusURL)
	g.statusCache, g.statusErr, g.statusAt = s, err, time.Now()
	return s, err
}
