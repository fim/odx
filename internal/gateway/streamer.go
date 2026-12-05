package gateway

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fim/odx/internal/netx"
	"github.com/fim/odx/internal/prefs"
	"github.com/fim/odx/internal/roon"
	"github.com/fim/odx/internal/signal"
	"github.com/fim/odx/internal/streamer"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/writes"
)

// The gateway as a network player (docs/STREAMER.md): the hub the protocol front ends play to, its two outputs, the
// registry that starts and stops the front ends, and the HTTP API the Play page and the CLI use. The hub, the
// outputs and the API are always there; which front ends run is the listener's choice.

// StreamerConfig configures the gateway as a streamer. The zero value works: no front ends, ffmpeg-less (the wired
// output and the FLAC stream are then unavailable and say so).
type StreamerConfig struct {
	// FFmpeg is the ffmpeg that decodes for the front ends, plays to the wired device and encodes the FLAC stream;
	// empty: none of that (raw PCM and the WAV stream still work).
	FFmpeg string
	// Frontends are the front ends allowed to run, by id ("slimproto", "upnp", "airplay", "spotify"); empty: none
	// (serve --frontends=off). A front end runs when it is registered, allowed here, and not switched off by hand.
	Frontends []string
	// Name is the player's name as controllers show it. Default "odx".
	Name string
	// DataDir is where front ends keep their state; empty: nowhere (they keep it in memory, or say they cannot).
	DataDir string
	// Wired replaces the system's wired output (tests).
	Wired streamer.WiredBackend
	// FLAC replaces ffmpeg's FLAC encoder (tests).
	FLAC streamer.Encoder
	// Wireless tunes the wireless output (its Player, URL and FLAC are the gateway's own).
	Wireless streamer.WirelessConfig
	// Restart is how long a front end that stopped with an error waits before it is started again. Default 5 s.
	Restart time.Duration
	// WirelessOut switches the wireless output on (serve --wireless-out). It starts the DEQX's own streamer, which
	// applies its stored volume to the unit: until that path has been proven with the listener present it is off,
	// cannot be selected, and a choice of it remembered from before is not used.
	WirelessOut bool
	// HoldEvery is how often Master is put back while the DEQX's streamer starts (masterHold). Default 1.5 s.
	HoldEvery time.Duration
	// ArtDial guards the artwork fetch's connections. Default streamer.GuardDial: never this machine (tests, whose
	// "controller" is on it, replace it).
	ArtDial func(network, address string, c syscall.RawConn) error
	// Roon makes the gateway a read-only Roon extension that shows Roon's now playing for sessions from Roon
	// (docs/ROON.md); nil: off. Its DataDir defaults to DataDir, its OnChange is the gateway's.
	Roon *roon.Config
}

// StreamerBrief is the streamer's session as the snapshot carries it.
type StreamerBrief struct {
	Source string `json:"source"`
	State  string `json:"state"`
	Title  string `json:"title"`
	Artist string `json:"artist"`
}

type streamerHub struct {
	hub       *streamer.Hub
	wired     *streamer.Wired
	wireless  *streamer.Wireless
	hold      *masterHold // keeps Master while the DEQX's streamer starts (the wireless output)
	playerMu  sync.Mutex
	playerIPs []net.IP // the DEQX's streamer's addresses
	playerAt  time.Time
	dec       streamer.Decoder
	roon      *roon.Client // nil: off

	mu      sync.Mutex
	fronts  []*frontend
	runCtx  context.Context // set by Run: front ends live inside it
	testEnd context.CancelFunc
	sig     string // the hub's output state as last published; under Gateway.mu

	baseMu  sync.Mutex
	base    string
	baseErr error
	baseAt  time.Time

	artMu     sync.Mutex
	artURL    string
	artBody   []byte
	artType   string
	artFailed string    // the address whose fetch last failed
	artFailAt time.Time // and when: it is not asked again for artRetry
	artClient *http.Client
}

// frontend is a registered front end and its run.
type frontend struct {
	f      streamer.Frontend
	cancel context.CancelFunc // nil while stopped
	done   chan struct{}
	err    string // why its last run ended, while it waits to be started again
}

func (g *Gateway) initStreamer() {
	sc := &g.cfg.Streamer
	if sc.Name == "" {
		sc.Name = "odx"
	}
	if sc.Restart == 0 {
		sc.Restart = 5 * time.Second
	}
	s := &g.str
	s.dec = &streamer.FFmpegDecoder{Bin: sc.FFmpeg}
	wb := sc.Wired
	if wb == nil {
		wb = streamer.SystemWired(runtime.GOOS, sc.FFmpeg)
	}
	s.wired = streamer.NewWired(wb)
	wc := sc.Wireless
	wc.FLAC = sc.FLAC
	if wc.FLAC == nil && sc.FFmpeg != "" {
		wc.FLAC = streamer.FFmpegFLAC(sc.FFmpeg)
	}
	wc.Title = sc.Name
	wc.URL = g.liveStreamURL
	wc.Logf = func(format string, args ...any) { g.log.Warn(fmt.Sprintf(format, args...)) }
	if g.volumio != nil {
		wc.Player = volumioPlayer{g}
		wc.IsPlayer = g.isDEQXStreamer
		wc.OnPlayerJoin = g.playerJoined
	}
	s.wireless = streamer.NewWireless(wc)
	s.hold = g.newMasterHold(sc.HoldEvery)
	s.hub = streamer.NewHub(streamer.HubConfig{OnChange: g.streamerChanged, Logf: wc.Logf, Clock: g.cfg.MusicClock})
	// What was chosen before: the output, its device, the volume mode. A wired device is only ever one the listener
	// chose; nothing here picks one.
	p := g.prefs.Data().Streamer
	s.wired.SetDevice(p.Device)
	if p.VolumeMode == streamer.VolumeDown {
		_ = s.hub.SetVolumeMode(streamer.VolumeDown)
	}
	g.selectOutput(p.Output)
	if sc.Roon != nil {
		rc := *sc.Roon
		if rc.DataDir == "" {
			rc.DataDir = sc.DataDir
		}
		if rc.Logf == nil {
			rc.Logf = func(format string, args ...any) { g.log.Info(fmt.Sprintf(format, args...)) }
		}
		rc.OnChange = g.streamerChanged
		s.roon = roon.New(rc)
	}
}

// errWirelessOff is why the wireless output cannot be used while StreamerConfig.WirelessOut is false.
var errWirelessOff = errors.New("the wireless output is not switched on yet: it starts the DEQX's own streamer, which changes the unit's volume as it starts, and the guard for that is still being proven (serve --wireless-out)")

// wirelessOff is why the wireless output cannot be used now, or nil: switched off (serve --wireless-out), or the
// stream class of writes is not allowed, since it starts the DEQX's streamer, which sets the unit's volume.
func (g *Gateway) wirelessOff() error {
	switch {
	case !g.cfg.Streamer.WirelessOut:
		return errWirelessOff
	case !g.cfg.Writes.Has(writes.Stream):
		return errors.New("the wireless output starts the DEQX's own streamer, which sets the unit's volume: " + writes.Refusal(writes.Stream))
	}
	return nil
}

// selectOutput points the hub at the output named ("wired", "wireless", anything else: none).
func (g *Gateway) selectOutput(name string) {
	switch name {
	case "wired":
		g.str.hub.SetOutput("wired", g.str.wired)
	case "wireless":
		if g.wirelessOff() != nil || g.volumio == nil {
			g.str.hub.SetOutput("", nil)
			return
		}
		g.str.hub.SetOutput("wireless", g.str.wireless)
	default:
		g.str.hub.SetOutput("", nil)
	}
}

// Sink is the hub front ends play to.
func (g *Gateway) Sink() streamer.Sink { return g.str.hub }

// FrontendConfig is what a front end is built with: the hub, the decoder, the player's name, the gateway's LAN
// address (as the unit sees it; empty if it cannot be told yet) and a directory for its state.
func (g *Gateway) FrontendConfig(ctx context.Context) streamer.Config {
	host := ""
	if u, err := url.Parse(g.cfg.RPCURL); err == nil && u.Hostname() != "" {
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if ip, err := netx.LocalAddrFor(cctx, u.Hostname()); err == nil {
			host = ip.String()
		}
		cancel()
	}
	return streamer.Config{Name: g.cfg.Streamer.Name, Host: host, Dec: g.str.dec, Sink: g.str.hub, DataDir: g.cfg.Streamer.DataDir,
		Logf: func(format string, args ...any) { g.log.Info(fmt.Sprintf(format, args...)) }}
}

// RegisterFrontend adds a front end to the gateway: it is listed by GET /api/streamer, and runs while it is allowed
// (Config.Streamer.Frontends) and not switched off (POST /api/streamer/frontend). Register before or after Run.
func (g *Gateway) RegisterFrontend(f streamer.Frontend) {
	s := &g.str
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, fe := range s.fronts {
		if fe.f.ID() == f.ID() {
			return
		}
	}
	fe := &frontend{f: f}
	s.fronts = append(s.fronts, fe)
	if s.runCtx != nil && g.frontendOn(f.ID()) {
		g.startFrontend(fe)
	}
}

// frontendAllowed reports whether the gateway was started with the front end.
func (g *Gateway) frontendAllowed(id string) bool {
	return slices.Contains(g.cfg.Streamer.Frontends, id)
}

// frontendOn reports whether the front end should run: allowed, and not switched off by hand.
func (g *Gateway) frontendOn(id string) bool {
	if !g.frontendAllowed(id) {
		return false
	}
	on, set := g.prefs.Data().Streamer.Frontends[id]
	return on || !set
}

// startFrontend runs fe until it is stopped, starting it again after Restart when it ends with an error. Call with
// str.mu held and runCtx set.
func (g *Gateway) startFrontend(fe *frontend) {
	if fe.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(g.str.runCtx)
	fe.cancel, fe.done, fe.err = cancel, make(chan struct{}), ""
	done := fe.done
	go func() {
		defer close(done)
		for {
			err := fe.f.Run(ctx)
			if ctx.Err() != nil {
				return
			}
			msg := "it stopped by itself"
			if err != nil {
				msg = err.Error()
			}
			g.log.Warn("streamer front end stopped", "id", fe.f.ID(), "err", msg, "retry_in", g.cfg.Streamer.Restart)
			g.str.mu.Lock()
			fe.err = msg
			g.str.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-time.After(g.cfg.Streamer.Restart):
			}
			g.str.mu.Lock()
			fe.err = ""
			g.str.mu.Unlock()
		}
	}()
}

// stopFrontend stops fe and waits for its Run to return. Call without str.mu.
func (g *Gateway) stopFrontend(fe *frontend) {
	g.str.mu.Lock()
	cancel, done := fe.cancel, fe.done
	fe.cancel, fe.err = nil, ""
	g.str.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// runStreamer starts the front ends that are on, and at ctx's end stops them, the test signal and the hub.
func (g *Gateway) runStreamer(ctx context.Context) func() {
	s := &g.str
	s.mu.Lock()
	s.runCtx = ctx
	known := map[string]bool{}
	for _, fe := range s.fronts {
		known[fe.f.ID()] = true
		if g.frontendOn(fe.f.ID()) {
			g.startFrontend(fe)
		}
	}
	s.mu.Unlock()
	for _, id := range g.cfg.Streamer.Frontends {
		if !known[id] {
			g.log.Warn("streamer: this gateway has no such front end", "id", id)
		}
	}
	roonDone := make(chan struct{})
	if s.roon != nil {
		go func() { defer close(roonDone); _ = s.roon.Run(ctx) }()
	} else {
		close(roonDone)
	}
	return func() {
		<-roonDone // ctx is over: Run returns
		s.mu.Lock()
		fronts := slices.Clone(s.fronts)
		end := s.testEnd
		s.mu.Unlock()
		if end != nil {
			end()
		}
		for _, fe := range fronts {
			g.stopFrontend(fe)
		}
		s.hub.Close()
		s.wireless.Close()
	}
}

// streamerChanged follows the hub: the snapshot's streamer field, and its count of changes to the rest of the
// streamer's state (the output, its error, the volume mode, the front ends), so pages know to read it again.
func (g *Gateway) streamerChanged() {
	st := g.str.hub.State()
	sig := fmt.Sprintf("%s|%v|%s|%s|%d|%v", st.Output, st.OutputOn, st.OutputError, st.Volume.Mode, st.OutputFormat.Rate, st.Processed)
	var b *StreamerBrief
	if st.Session != nil {
		g.withRoon(st.Session)
		b = &StreamerBrief{Source: st.Session.Source, State: st.Session.State, Title: st.Session.Meta.Title, Artist: st.Session.Meta.Artist}
	}
	g.update(func(s *Snapshot) bool {
		same := (b == nil) == (s.Streamer == nil) && (b == nil || *b == *s.Streamer)
		if same && sig == g.str.sig {
			return false
		}
		if sig != g.str.sig {
			g.str.sig = sig
			s.StreamerRev++
		}
		s.Streamer = b
		return true
	})
}

// streamerBump counts a change the hub does not see (a front end switched, a device chosen).
func (g *Gateway) streamerBump() {
	g.update(func(s *Snapshot) bool { s.StreamerRev++; return true })
}

// ---- the DEQX's streamer, for the wireless output ----

// volumioPlayer is the DEQX's Volumio as the wireless output uses it: play the gateway's own stream, read its
// position, stop that stream. Nothing else is sent to the unit from the streamer code.
type volumioPlayer struct{ g *Gateway }

func (p volumioPlayer) Play(ctx context.Context, title, uri string) error {
	if err := p.g.wirelessOff(); err != nil { // the hub is never pointed here then; this holds if that changes
		return err
	}
	// A test signal or a music file the gateway is playing through the streamer (a measurement, perhaps) is not
	// interrupted by a network player starting.
	p.g.play.mu.Lock()
	busy := p.g.play.cur
	p.g.play.mu.Unlock()
	if busy != nil && busy.kind != playKindStreamer {
		return fmt.Errorf("the gateway is playing a %s through the DEQX's streamer (%s)", busy.kind, busy.title)
	}
	// The DEQX's streamer applies its own stored volume to the unit as it starts (docs/STREAMER.md, Safety): Master
	// is held at what the unit has now (masterHold), and without that reading the streamer is not started.
	if _, err := p.g.str.hold.start(ctx); err != nil {
		return err
	}
	// Whatever ReplaceAndPlay answers, the hold runs on: an error does not prove the streamer stayed stopped (a
	// timeout it acted on anyway), and a streamer that never connects is stopped by the hold itself.
	return p.g.volumio.ReplaceAndPlay(ctx, title, uri)
}

// isDEQXStreamer reports whether remoteIP is the DEQX's streamer (the host of VolumioURL): only its connection to
// the live stream counts as the streamer playing it. The name is looked up at most every 30 s (IPv4, as the gateway
// reaches it); while it cannot be resolved nothing counts, which the hold treats as "not connected".
func (g *Gateway) isDEQXStreamer(remoteIP string) bool {
	s := &g.str
	s.playerMu.Lock()
	defer s.playerMu.Unlock()
	if time.Since(s.playerAt) > 30*time.Second || len(s.playerIPs) == 0 {
		s.playerAt = time.Now()
		s.playerIPs = nil
		if u, err := url.Parse(g.cfg.VolumioURL); err == nil {
			host := u.Hostname()
			if ip := net.ParseIP(host); ip != nil {
				s.playerIPs = []net.IP{ip}
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
				cancel()
				if err == nil {
					s.playerIPs = ips
				}
			}
		}
	}
	ip := net.ParseIP(remoteIP)
	for _, p := range s.playerIPs {
		if p.Equal(ip) {
			return true
		}
	}
	return false
}

// newMasterHold is the hold over the real unit and the DEQX's streamer.
func (g *Gateway) newMasterHold(every time.Duration) *masterHold {
	if every <= 0 {
		every = 1500 * time.Millisecond
	}
	return &masterHold{
		every: every, margin: min(300*time.Millisecond, every/2), limit: g.str.wireless.ConnectWait() + 2*time.Second,
		lead:    g.str.wireless.Lead(),
		read:    g.readUnitMaster,
		vol:     g.vol.state,
		write:   g.writeHeldMaster,
		player:  g.str.wireless.Player,
		release: g.str.wireless.Release,
		settle:  g.confirmVolume,
		mem:     &g.holdMem,
		stop: func(ctx context.Context, why string) {
			// The connection was not released, so nothing is heard whatever happens here: stopping the streamer
			// is tidiness (and keeps it from pushing its volume again). Tried a few times; not ours to stop when
			// it has moved on to something else.
			g.str.wireless.Fail(why + ": nothing is played to the DEQX's streamer")
			g.streamerBump()
			for attempt := 0; attempt < 3; attempt++ {
				sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				np, err := g.volumio.NowPlaying(sctx)
				if err == nil && np.URI != "" && !strings.Contains(np.URI, "/api/streamer/live.") {
					cancel()
					return
				}
				if err == nil {
					err = g.volumio.Command(sctx, "stop")
				}
				cancel()
				if err == nil {
					return
				}
				g.log.Warn("streamer: stop the DEQX's streamer", "err", err, "attempt", attempt+1)
				time.Sleep(time.Second)
			}
		},
		logf: func(format string, args ...any) { g.log.Warn(fmt.Sprintf(format, args...)) },
		note: func(format string, args ...any) { g.log.Info(fmt.Sprintf(format, args...)) },
	}
}

// readUnitMaster is the unit's own Master, read from the unit: a hold's target and its check.
func (g *Gateway) readUnitMaster(ctx context.Context) (float64, error) {
	c := g.unitClient()
	if c == nil || !g.Snapshot().Connected {
		return 0, errors.New("the DEQX is not connected")
	}
	rctx, cancel := context.WithTimeout(ctx, 2*g.cfg.CallTimeout)
	defer cancel()
	return c.StoredVolume(rctx)
}

// writeHeldMaster is a hold's write of Master: refused once anyone else has set the volume since gen.
func (g *Gateway) writeHeldMaster(ctx context.Context, gen uint64, db float64) error {
	c := g.unitClient()
	if c == nil {
		return errors.New("the DEQX is not connected")
	}
	wctx, cancel := context.WithTimeout(ctx, 4*g.cfg.CallTimeout)
	defer cancel()
	_, err := g.vol.setHold(wctx, db, gen, c.SetVolume)
	return err
}

// playerJoined is the wireless output calling out a connection of the DEQX's streamer (WirelessConfig.OnPlayerJoin):
// whoever made it connect (the gateway's own request, a late start, someone pressing play on the streamer itself, a
// reconnection after a drop), its volume push may be on its way, and the connection hears silence until a hold has
// vouched for Master and released it.
// serveWireless is the wireless output's stream, which the DEQX's streamer fetches by itself. While the output is off
// (wirelessOff) the fetch is refused, so the streamer never connects and nobody holds the unit's Master for it.
func (g *Gateway) serveWireless(w http.ResponseWriter, r *http.Request, format string) {
	if err := g.wirelessOff(); err != nil {
		fail(w, fmt.Errorf("%w: %v", errForbidden, err))
		return
	}
	g.str.wireless.ServeStream(w, r, format)
}

func (g *Gateway) playerJoined(seq int) {
	if err := g.wirelessOff(); err != nil { // serveWireless refuses the connection first; this holds if that changes
		g.str.wireless.Fail(err.Error())
		g.streamerBump()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*g.cfg.CallTimeout)
	defer cancel()
	if _, err := g.str.hold.start(ctx); err != nil {
		g.log.Warn("streamer: the DEQX's streamer connected and its volume cannot be held: its connection stays silent", "err", err, "connection", seq)
		g.str.wireless.Fail(err.Error())
		g.streamerBump()
	}
}

func (p volumioPlayer) Position(ctx context.Context, uri string) (bool, time.Duration, error) {
	np, err := p.g.volumio.NowPlaying(ctx)
	if err != nil {
		return false, 0, err
	}
	return np.Status == "play" && np.URI == uri, time.Duration(np.Seek) * time.Millisecond, nil
}

func (p volumioPlayer) Stop(ctx context.Context, uri string) error {
	np, err := p.g.volumio.NowPlaying(ctx)
	if err != nil {
		return err
	}
	if np.URI != uri || np.Status != "play" {
		return nil // it moved on to something else: not ours to stop
	}
	return p.g.volumio.Command(ctx, "stop")
}

// liveStreamURL is the live stream's address as the DEQX's streamer reaches it. The gateway's address on the
// streamer's network is looked up at most every 30 s (10 s after a failure): the state is read often.
func (g *Gateway) liveStreamURL(ctx context.Context, kind string) (string, error) {
	s := &g.str
	s.baseMu.Lock()
	defer s.baseMu.Unlock()
	age := time.Since(s.baseAt)
	if s.baseAt.IsZero() || (s.baseErr != nil && age > 10*time.Second) || age > 30*time.Second {
		s.base, s.baseErr = "", errors.New("no DEQX streamer is configured (serve --streamer), so the gateway does not know the address to give it; --playback-url sets one")
		if g.cfg.PlaybackBaseURL != "" || g.volumio != nil {
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			s.base, s.baseErr = g.playbackBase(cctx)
			cancel()
		}
		s.baseAt = time.Now()
	}
	if s.baseErr != nil {
		return "", s.baseErr
	}
	return s.base + "/api/streamer/live." + kind, nil
}

// ---- HTTP ----

func (g *Gateway) streamerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/streamer", g.getStreamer)
	mux.HandleFunc("POST /api/streamer/output", g.postStreamerOutput)
	mux.HandleFunc("POST /api/streamer/control", g.postStreamerControl)
	mux.HandleFunc("POST /api/streamer/volume-mode", g.postStreamerVolumeMode)
	mux.HandleFunc("POST /api/streamer/frontend", g.postStreamerFrontend)
	mux.HandleFunc("POST /api/streamer/test", g.notAuditioning(g.postStreamerTest))
	mux.HandleFunc("GET /api/streamer/live.flac", func(w http.ResponseWriter, r *http.Request) { g.serveWireless(w, r, "flac") })
	mux.HandleFunc("GET /api/streamer/live.wav", func(w http.ResponseWriter, r *http.Request) { g.serveWireless(w, r, "wav") })
	mux.HandleFunc("GET /api/streamer/art", g.getStreamerArt)
}

type frontendView struct {
	ID     string          `json:"id"`
	Name   string          `json:"name"`
	On     bool            `json:"on"`
	Status streamer.Status `json:"status"`
}

type streamerOutputView struct {
	Selected string                 `json:"selected"`
	Wired    streamer.WiredState    `json:"wired"`
	Wireless streamer.WirelessState `json:"wireless"`
	// BitPerfect: what plays reaches the DEQX as its source's own samples: nothing resampled on the way (the wired
	// device runs at the track's rate), not attenuated here, and no bits dropped (the wireless stream carries 24).
	// False whenever the gateway cannot tell. On the wired output on macOS it still says nothing about other
	// applications' sound, which CoreAudio mixes in (docs/STREAMER.md); on Linux the gateway has the device alone.
	BitPerfect bool `json:"bitPerfect"`
	// Processed: a filter audition (audition.go) is convolving the stream on its way to the output.
	Processed bool `json:"processed"`
}

type deqxInputView struct {
	Current unit.Source `json:"current"`
	Wanted  unit.Source `json:"wanted"` // the input the selected output plays into; "" with none selected
	Matches bool        `json:"matches"`
}

// sessionView is the session playing, with whether it reaches the DEQX untouched.
type sessionView struct {
	streamer.SessionState
	// BitPerfect is the output's bitPerfect, for the session's format line.
	BitPerfect bool `json:"bitPerfect"`
}

type streamerView struct {
	Name      string               `json:"name"` // the player's name as controllers show it
	Enabled   bool                 `json:"enabled"`
	Frontends []frontendView       `json:"frontends"`
	Session   *sessionView         `json:"session"`
	Output    streamerOutputView   `json:"output"`
	Volume    streamer.VolumeState `json:"volume"`
	DEQXInput deqxInputView        `json:"deqxInput"`
	Roon      roon.Status          `json:"roon"` // the Roon extension (docs/ROON.md)
}

// artPath is where the page fetches the artwork of the track with this art URL: the gateway's proxy, with a
// version that changes with the artwork.
func artPath(artURL string) string {
	if artURL == "" {
		return ""
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(artURL))
	return fmt.Sprintf("/api/streamer/art?v=%08x", h.Sum32())
}

func (g *Gateway) streamerView(ctx context.Context) streamerView {
	s := &g.str
	st := s.hub.State()
	v := streamerView{Name: g.cfg.Streamer.Name, Enabled: len(g.cfg.Streamer.Frontends) > 0, Frontends: []frontendView{}, Volume: st.Volume}
	if st.Session != nil {
		v.Session = &sessionView{SessionState: *st.Session}
	}
	s.mu.Lock()
	for _, fe := range s.fronts {
		fv := frontendView{ID: fe.f.ID(), Name: fe.f.Name(), On: g.frontendOn(fe.f.ID()), Status: streamer.Status{State: "off"}}
		switch {
		case !g.frontendAllowed(fv.ID):
			fv.Status.Detail = "not started with this gateway (serve --frontends)"
		case fe.err != "":
			fv.Status = streamer.Status{State: "error", Detail: fe.err}
		case fe.cancel != nil:
			fv.Status = fe.f.Status()
		}
		v.Frontends = append(v.Frontends, fv)
	}
	s.mu.Unlock()
	v.Output = streamerOutputView{Selected: st.Output, Wired: s.wired.State(ctx), Wireless: s.wireless.State(ctx), Processed: st.Processed}
	if err := g.wirelessOff(); err != nil {
		v.Output.Wireless.Available, v.Output.Wireless.Playing = false, false
		v.Output.Wireless.Error = err.Error()
	}
	switch st.Output {
	case "wired":
		if st.OutputError != "" {
			v.Output.Wired.Error = st.OutputError
		}
		v.DEQXInput.Wanted = unit.USB
	case "wireless":
		if st.OutputError != "" && v.Output.Wireless.Error == "" {
			v.Output.Wireless.Error = st.OutputError
		}
		v.DEQXInput.Wanted = unit.Streaming
	}
	if st.Session != nil {
		st.Session.Meta.ArtURL = artPath(st.Session.Meta.ArtURL)
		if st.OutputOn && !st.Attenuated && !st.Processed {
			switch st.Output {
			case "wired":
				v.Output.BitPerfect = v.Output.Wired.Whole(st.Session.Format)
			case "wireless":
				v.Output.BitPerfect = st.Session.Format.Bits <= 24
			}
		}
		v.Session.Meta.ArtURL = st.Session.Meta.ArtURL
		v.Session.BitPerfect = v.Output.BitPerfect
		g.withRoon(&v.Session.SessionState)
	}
	v.Roon = g.roonStatus()
	snap := g.Snapshot()
	if snap.Connected {
		v.DEQXInput.Current = snap.Source
	}
	v.DEQXInput.Matches = v.DEQXInput.Wanted != "" && v.DEQXInput.Current == v.DEQXInput.Wanted
	return v
}

func (g *Gateway) getStreamer(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, g.streamerView(r.Context()))
}

// streamerPrefs saves a change to the remembered choices.
func (g *Gateway) streamerPrefs(fn func(st *prefs.Streamer)) error {
	return prefsErr(g.prefs.SetStreamer(fn))
}

func (g *Gateway) postStreamerOutput(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Output string  `json:"output"`
		Device *string `json:"device"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	s := &g.str
	device := s.wired.Chosen()
	switch req.Output {
	case "wired":
		if req.Device != nil {
			device = strings.TrimSpace(*req.Device)
		}
		// Never a default: the gateway plays to a device only once the listener has named it.
		if device == "" {
			fail(w, fmt.Errorf("%w: give device, one of the output devices in GET /api/streamer (none is chosen yet)", errBadRequest))
			return
		}
		d, err := s.wired.Find(r.Context(), device)
		if err != nil {
			fail(w, fmt.Errorf("%w: %v", errUnprocessable, err))
			return
		}
		device = d.Name
	case "wireless", "":
		if err := g.wirelessOff(); req.Output == "wireless" && err != nil {
			fail(w, fmt.Errorf("%w: %v", errConflict, err))
			return
		}
		if req.Output == "wireless" && g.volumio == nil {
			fail(w, fmt.Errorf("%w: the wireless output plays through the DEQX's own streamer, and none is configured (serve --streamer): without it nobody holds the unit's volume, so the stream is not offered", errConflict))
			return
		}
		if req.Device != nil {
			fail(w, fmt.Errorf("%w: only the wired output has a device", errBadRequest))
			return
		}
	default:
		fail(w, fmt.Errorf("%w: output %q: want wired or wireless", errBadRequest, req.Output))
		return
	}
	if err := g.streamerPrefs(func(st *prefs.Streamer) { st.Output, st.Device = req.Output, device }); err != nil {
		fail(w, err)
		return
	}
	s.wired.SetDevice(device)
	g.selectOutput(req.Output)
	g.streamerBump()
	writeJSON(w, http.StatusOK, g.streamerView(r.Context()))
}

func (g *Gateway) postStreamerControl(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action     string `json:"action"`
		PositionMs *int64 `json:"positionMs"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	var to time.Duration
	switch {
	case req.Action == "seek" && (req.PositionMs == nil || *req.PositionMs < 0):
		fail(w, fmt.Errorf("%w: seek needs positionMs, 0 or more", errBadRequest))
		return
	case req.Action != "seek" && req.PositionMs != nil:
		fail(w, fmt.Errorf("%w: only seek takes positionMs", errBadRequest))
		return
	case req.PositionMs != nil:
		to = time.Duration(*req.PositionMs) * time.Millisecond
	}
	err := g.str.hub.Control(req.Action, to)
	switch {
	case errors.Is(err, streamer.ErrBadControl):
		err = fmt.Errorf("%w: action %q: want play, pause, next, prev, stop or seek", errBadRequest, req.Action)
	case errors.Is(err, streamer.ErrNoSession):
		err = fmt.Errorf("%w: nothing is playing to the gateway", errConflict)
	case errors.Is(err, streamer.ErrNoControl):
		err = fmt.Errorf("%w: the source playing cannot %s", errConflict, req.Action)
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g.streamerView(r.Context()))
}

func (g *Gateway) postStreamerVolumeMode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode string `json:"mode"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Mode != streamer.VolumeFixed && req.Mode != streamer.VolumeDown {
		fail(w, fmt.Errorf("%w: mode %q: want fixed or down", errBadRequest, req.Mode))
		return
	}
	if err := g.streamerPrefs(func(st *prefs.Streamer) { st.VolumeMode = req.Mode }); err != nil {
		fail(w, err)
		return
	}
	_ = g.str.hub.SetVolumeMode(req.Mode)
	writeJSON(w, http.StatusOK, g.streamerView(r.Context()))
}

func (g *Gateway) postStreamerFrontend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
		On *bool  `json:"on"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.On == nil {
		fail(w, fmt.Errorf("%w: give on: true or false", errBadRequest))
		return
	}
	s := &g.str
	s.mu.Lock()
	var fe *frontend
	for _, c := range s.fronts {
		if c.f.ID() == req.ID {
			fe = c
		}
	}
	s.mu.Unlock()
	switch {
	case fe == nil:
		fail(w, fmt.Errorf("%w: no front end %q", errNotFound, req.ID))
		return
	case *req.On && !g.frontendAllowed(req.ID):
		fail(w, fmt.Errorf("%w: the gateway was started without %s (serve --frontends)", errConflict, req.ID))
		return
	}
	if err := g.streamerPrefs(func(st *prefs.Streamer) { st.Frontends[req.ID] = *req.On }); err != nil {
		fail(w, err)
		return
	}
	if *req.On {
		s.mu.Lock()
		if s.runCtx != nil {
			g.startFrontend(fe)
		}
		s.mu.Unlock()
	} else {
		g.stopFrontend(fe)
	}
	g.streamerBump()
	writeJSON(w, http.StatusOK, g.streamerView(r.Context()))
}

// ---- the test signal: a built-in front end for bring-up ----

const (
	// streamerTestLevelDB is the test signal's level: pink noise at this RMS, a tone at this peak, in dBFS. Quiet,
	// and fixed: the request cannot ask for more.
	streamerTestLevelDB = -30
	streamerTestRate    = 48000
	streamerTestMax     = 60 // seconds
)

func (g *Gateway) postStreamerTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Signal  string   `json:"signal"`
		Seconds *float64 `json:"seconds"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	seconds := 5.0
	if req.Seconds != nil {
		seconds = *req.Seconds
	}
	if !(seconds >= signal.MinSeconds && seconds <= streamerTestMax) {
		fail(w, fmt.Errorf("%w: seconds %g: want %d to %d", errBadRequest, seconds, signal.MinSeconds, streamerTestMax))
		return
	}
	var x []float64
	title := ""
	switch req.Signal {
	case "pink", "":
		p := signal.Noise{FS: streamerTestRate, Seconds: seconds, LevelDB: streamerTestLevelDB, From: 20, To: 20000}
		if err := p.Validate(); err != nil {
			fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
			return
		}
		x, title = p.Samples(), "Pink noise"
	case "sine":
		p := signal.Tone{FS: streamerTestRate, Hz: 1000, Seconds: seconds, LevelDB: streamerTestLevelDB}
		if err := p.Validate(); err != nil {
			fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
			return
		}
		x, title = p.Samples(), "1 kHz tone"
	default:
		fail(w, fmt.Errorf("%w: signal %q: want pink or sine", errBadRequest, req.Signal))
		return
	}
	title = fmt.Sprintf("%s, %d dBFS", title, streamerTestLevelDB)
	s := &g.str
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.runCtx != nil {
		cancel()
		ctx, cancel = context.WithCancel(s.runCtx)
	}
	if s.testEnd != nil {
		s.testEnd() // one test at a time: the newer replaces the older
	}
	s.testEnd = cancel
	s.mu.Unlock()
	stop := func() error { cancel(); return nil }
	sess, err := s.hub.Open("test", "Gateway test signal", streamer.Controls{Stop: stop})
	if err != nil {
		cancel()
		fail(w, fmt.Errorf("%w: %v", errUnavailable, err))
		return
	}
	f := streamer.Format{Rate: streamerTestRate, Channels: 2, Bits: 24}
	wr, err := sess.Begin(f, streamer.Meta{Title: title, Artist: "odx", Duration: time.Duration(seconds * float64(time.Second))})
	if err != nil {
		cancel()
		_ = sess.Close()
		fail(w, err)
		return
	}
	go func() {
		defer cancel()
		// Stop (or a newer test, or shutdown) drops what is buffered; the signal's natural end plays out.
		go func() {
			<-ctx.Done()
			_ = wr.Close()
		}()
		pcm := make([]byte, 0, 8*4800)
		for i := 0; i < len(x) && ctx.Err() == nil; i += 4800 {
			pcm = pcm[:0]
			for _, v := range x[i:min(i+4800, len(x))] {
				q := uint32(int32(math.Round(v*(1<<23))) << 8) // 24 bits, left-justified
				pcm = binary.LittleEndian.AppendUint32(pcm, q)
				pcm = binary.LittleEndian.AppendUint32(pcm, q)
			}
			if _, err := wr.Write(pcm); err != nil {
				break
			}
		}
		if ctx.Err() != nil {
			sess.Flush()
		}
		_ = wr.Close()
		_ = sess.Close()
	}()
	// The full state, as every streamer write answers, and what was started.
	writeJSON(w, http.StatusOK, struct {
		streamerView
		Test map[string]any `json:"test"`
	}{g.streamerView(r.Context()), map[string]any{"signal": title, "seconds": seconds, "levelDbfs": streamerTestLevelDB}})
}

// ---- artwork ----

const (
	artMaxBytes = 8 << 20
	artTimeout  = 10 * time.Second
)

// getStreamerArt serves the artwork of the track playing: the gateway fetches it (a controller's artwork URL may be
// LAN-only or behind a self-signed certificate) and hands on the image. Only the current session's own artwork URL
// is ever fetched, and only an image is ever served.
func (g *Gateway) getStreamerArt(w http.ResponseWriter, r *http.Request) {
	if body, ctype, handled, err := g.roonArtwork(r.Context()); handled {
		if err != nil {
			fail(w, err)
			return
		}
		serveArt(w, body, ctype)
		return
	}
	m, ok := g.str.hub.CurrentMeta()
	if !ok || m.ArtURL == "" {
		fail(w, fmt.Errorf("%w: nothing playing has artwork", errNotFound))
		return
	}
	body, ctype, err := g.artwork(r.Context(), m.ArtURL)
	if err != nil {
		fail(w, err)
		return
	}
	serveArt(w, body, ctype)
}

// serveArt hands on an image already checked to be one.
func serveArt(w http.ResponseWriter, body []byte, ctype string) {
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(body)
}

// artRetry is how long an artwork address that failed is left alone.
const artRetry = 30 * time.Second

// artHTTP is the client the artwork is fetched with: connections only to other hosts on the network (ArtDial), no
// redirects (the address came from an unauthenticated controller, and a redirect could lead anywhere), and no
// certificate checks (a controller on the LAN serves artwork under its own certificate; only an image comes back
// from here, whatever answers).
func (g *Gateway) artHTTP() *http.Client {
	s := &g.str
	if s.artClient == nil {
		guard := g.cfg.Streamer.ArtDial
		if guard == nil {
			guard = streamer.GuardDial
		}
		d := &net.Dialer{Timeout: 5 * time.Second, Control: guard}
		s.artClient = &http.Client{
			Timeout: artTimeout,
			Transport: &http.Transport{
				DialContext:           d.DialContext,
				TLSClientConfig:       &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // see above
				ResponseHeaderTimeout: artTimeout,
				MaxIdleConns:          2,
				IdleConnTimeout:       30 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return s.artClient
}

// artwork fetches (or decodes) the image at artURL, keeping the last one. The lock is not held while fetching: a
// dead address costs its own request ten seconds, not everyone's.
func (g *Gateway) artwork(ctx context.Context, artURL string) ([]byte, string, error) {
	s := &g.str
	s.artMu.Lock()
	if s.artURL == artURL && s.artBody != nil {
		body, ctype := s.artBody, s.artType
		s.artMu.Unlock()
		return body, ctype, nil
	}
	if s.artFailed == artURL && time.Since(s.artFailAt) < artRetry {
		s.artMu.Unlock()
		return nil, "", fmt.Errorf("%w: the artwork could not be fetched a moment ago", errNotFound)
	}
	client := g.artHTTP()
	s.artMu.Unlock()
	body, ctype, err := fetchArtwork(ctx, client, artURL)
	s.artMu.Lock()
	defer s.artMu.Unlock()
	if err != nil {
		s.artFailed, s.artFailAt = artURL, time.Now()
		return nil, "", err
	}
	s.artURL, s.artBody, s.artType = artURL, body, ctype
	return body, ctype, nil
}

func fetchArtwork(ctx context.Context, client *http.Client, artURL string) ([]byte, string, error) {
	var body []byte
	declared := ""
	switch {
	case strings.HasPrefix(artURL, "data:"):
		head, data, found := strings.Cut(strings.TrimPrefix(artURL, "data:"), ",")
		if !found || !strings.HasSuffix(head, ";base64") || base64.StdEncoding.DecodedLen(len(data)) > artMaxBytes {
			return nil, "", fmt.Errorf("%w: the artwork is not a base64 image of at most %d MB", errNotFound, artMaxBytes>>20)
		}
		b, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, "", fmt.Errorf("%w: the artwork does not decode: %v", errNotFound, err)
		}
		body = b
	case strings.HasPrefix(artURL, "http://"), strings.HasPrefix(artURL, "https://"):
		cctx, cancel := context.WithTimeout(ctx, artTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, artURL, nil)
		if err != nil {
			return nil, "", fmt.Errorf("%w: the artwork's address: %v", errNotFound, err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, "", fmt.Errorf("%w: the artwork could not be fetched: %v", errNotFound, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, "", fmt.Errorf("%w: the artwork could not be fetched: HTTP %d", errNotFound, resp.StatusCode)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, artMaxBytes+1))
		if err != nil {
			return nil, "", fmt.Errorf("%w: the artwork could not be fetched: %v", errNotFound, err)
		}
		if len(b) > artMaxBytes {
			return nil, "", fmt.Errorf("%w: the artwork is larger than %d MB", errNotFound, artMaxBytes>>20)
		}
		body, declared = b, resp.Header.Get("Content-Type")
	default:
		return nil, "", fmt.Errorf("%w: the artwork's address is neither http(s) nor data", errNotFound)
	}
	// What the bytes are decides, not what the sender calls them; SVG (which can carry script) is not sniffed as an
	// image and so is refused.
	ctype := http.DetectContentType(body)
	if !strings.HasPrefix(ctype, "image/") {
		return nil, "", fmt.Errorf("%w: the artwork is not an image (%s, sent as %q)", errNotFound, ctype, declared)
	}
	return body, ctype, nil
}
