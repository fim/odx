package upnp

import (
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/fim/odx/internal/streamer"
)

// serverHeader is the SERVER the device names itself with in SSDP and HTTP: "OS/version UPnP/1.0 product/version".
var serverHeader = runtime.GOOS + "/1 UPnP/1.0 odx-gateway/1"

// device is the MediaRenderer: its three services over one HTTP handler.
type device struct {
	name string
	udn  string // "uuid:…"
	avt  *transport
	rcs  *rendering
	cm   *eventer
	mux  *http.ServeMux
}

func newDevice(cfg streamer.Config, opt options, udn string) *device {
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	d := &device{name: cfg.Name, udn: udn, mux: http.NewServeMux()}
	if opt.thisMachine == nil {
		opt.thisMachine = ownAddress
	}
	d.rcs = newRendering(opt, logf)
	d.avt = newTransport(cfg, opt, logf, d.rcs.level)
	d.rcs.apply = d.avt.setVolume
	d.cm = newEventer("", opt, logf, func() []kv {
		return []kv{{name: "SourceProtocolInfo"}, {name: "SinkProtocolInfo", value: sinkProtocolInfo}, {name: "CurrentConnectionIDs", value: "0"}}
	})

	defs := []*serviceDef{&avTransportDef, &renderingControlDef, &connectionManagerDef}
	description := deviceDescription(cfg.Name, udn, defs)
	d.mux.HandleFunc(pathDevice, func(w http.ResponseWriter, r *http.Request) { serveDocument(w, r, description) })
	for _, s := range []struct {
		def    *serviceDef
		invoke func(*call) error
		events *eventer
	}{
		{&avTransportDef, d.avt.invoke, d.avt.ev},
		{&renderingControlDef, d.rcs.invoke, d.rcs.ev},
		{&connectionManagerDef, invokeConnectionManager, d.cm},
	} {
		scpd := s.def.scpd()
		d.mux.HandleFunc(pathSCPD+s.def.name+".xml", func(w http.ResponseWriter, r *http.Request) { serveDocument(w, r, scpd) })
		d.mux.HandleFunc(pathControl+s.def.name, func(w http.ResponseWriter, r *http.Request) { serveControl(w, r, s.def, s.invoke) })
		d.mux.HandleFunc(pathEvent+s.def.name, s.events.serveHTTP)
	}
	return d
}

// handler is the device's HTTP server: description, control and eventing.
func (d *device) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", serverHeader)
		// A control point is no browser. A web page open on some machine of the LAN can make its browser POST here;
		// a browser says where such a request comes from, and that is refused.
		if r.Header.Get("Origin") != "" {
			http.Error(w, "not for browsers", http.StatusForbidden)
			return
		}
		d.mux.ServeHTTP(w, r)
	})
}

// close stops playback, gives the session back and ends every subscription.
func (d *device) close() {
	d.avt.close()
	d.rcs.ev.close()
	d.cm.close()
}

// playing reports whether a control point is playing to the renderer (paused counts).
func (d *device) playing() bool {
	d.avt.mu.Lock()
	defer d.avt.mu.Unlock()
	return d.avt.activeLocked()
}

func serveDocument(w http.ResponseWriter, r *http.Request, doc []byte) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(doc)))
	if r.Method == http.MethodGet {
		w.Write(doc)
	}
}

// ---- RenderingControl ----

// rendering is RenderingControl: the volume and mute a control point set. The renderer reports them back as set
// (a control point's slider otherwise jumps) and passes the level to the session as Session.Volume, 0…1; whether it
// is followed, and that it can only ever attenuate, is the hub's rule (docs/STREAMER.md, Safety).
type rendering struct {
	ev    *eventer
	apply func(level float64)

	mu     sync.Mutex
	volume int // 0…100
	mute   bool
}

func newRendering(opt options, logf func(string, ...any)) *rendering {
	r := &rendering{volume: 100}
	r.ev = newEventer("urn:schemas-upnp-org:metadata-1-0/RCS/", opt, logf, r.vars)
	return r
}

// level is what the session is told: the volume as a fraction, zero when muted.
func (r *rendering) level() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.levelLocked()
}

func (r *rendering) levelLocked() float64 {
	if r.mute {
		return 0
	}
	return float64(r.volume) / 100
}

func (r *rendering) vars() []kv {
	r.mu.Lock()
	defer r.mu.Unlock()
	return []kv{{"Volume", strconv.Itoa(r.volume), "Master"}, {"Mute", boolString(r.mute), "Master"}, {name: "PresetNameList", value: "FactoryDefaults"}}
}

func boolString(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func (r *rendering) invoke(c *call) error {
	if id := c.arg("InstanceID"); id != "" && id != "0" {
		return errUPnP(702, "Invalid InstanceID")
	}
	switch c.action {
	case "ListPresets":
		c.out["CurrentPresetNameList"] = "FactoryDefaults"
		return nil
	case "SelectPreset":
		// The one preset the service must offer. It changes nothing: there is no state here that a factory would
		// have set otherwise, and raising the volume to "default" is not something a preset may do.
		if c.arg("PresetName") != "FactoryDefaults" {
			return errUPnP(701, "Invalid Name")
		}
		return nil
	}
	if ch := c.arg("Channel"); ch != "" && ch != "Master" {
		return errInvalidArgs
	}
	switch c.action {
	case "GetVolume":
		r.mu.Lock()
		c.out["CurrentVolume"] = strconv.Itoa(r.volume)
		r.mu.Unlock()
	case "GetMute":
		r.mu.Lock()
		c.out["CurrentMute"] = boolString(r.mute)
		r.mu.Unlock()
	case "SetVolume":
		v, err := strconv.Atoi(c.arg("DesiredVolume"))
		if err != nil {
			return errInvalidArgs
		}
		if v < 0 || v > 100 {
			return errUPnP(601, "Argument Value Out of Range")
		}
		r.set(func() { r.volume = v }, kv{"Volume", strconv.Itoa(v), "Master"})
	case "SetMute":
		var m bool
		switch strings.ToLower(c.arg("DesiredMute")) {
		case "1", "true", "yes":
			m = true
		case "0", "false", "no":
		default:
			return errInvalidArgs
		}
		r.set(func() { r.mute = m }, kv{"Mute", boolString(m), "Master"})
	default:
		return errInvalidAction
	}
	return nil
}

// set changes the state, tells the session and events the change, in that order for every caller.
func (r *rendering) set(change func(), changed kv) {
	r.mu.Lock()
	defer r.mu.Unlock()
	before := r.levelLocked()
	change()
	if level := r.levelLocked(); level != before && r.apply != nil {
		r.apply(level)
	}
	r.ev.notify([]kv{changed})
}

// ---- ConnectionManager ----

// sinkProtocolInfo lists what the renderer plays: what the gateway's decoder (ffmpeg) reads, and raw PCM, which the
// renderer converts itself. The DLNA profile entries are for control points that match on them.
var sinkProtocolInfo = func() string {
	var p []string
	for _, m := range []string{"audio/flac", "audio/x-flac", "audio/wav", "audio/x-wav", "audio/wave", "audio/mpeg", "audio/mp3", "audio/mp4",
		"audio/x-m4a", "audio/m4a", "audio/aac", "audio/aacp", "audio/x-aac", "audio/vnd.dlna.adts", "audio/ogg", "audio/x-ogg", "application/ogg",
		"audio/aiff", "audio/x-aiff"} {
		p = append(p, "http-get:*:"+m+":*")
	}
	for _, bits := range []string{"L16", "L24"} {
		for _, rate := range []int{44100, 48000, 88200, 96000, 176400, 192000} {
			for _, ch := range []int{1, 2} {
				p = append(p, fmt.Sprintf("http-get:*:audio/%s;rate=%d;channels=%d:*", bits, rate, ch))
			}
		}
	}
	p = append(p,
		"http-get:*:audio/L16;rate=44100;channels=2:DLNA.ORG_PN=LPCM", "http-get:*:audio/L16;rate=48000;channels=2:DLNA.ORG_PN=LPCM",
		"http-get:*:audio/L16;rate=44100;channels=1:DLNA.ORG_PN=LPCM", "http-get:*:audio/mpeg:DLNA.ORG_PN=MP3",
		"http-get:*:audio/mp4:DLNA.ORG_PN=AAC_ISO", "http-get:*:audio/vnd.dlna.adts:DLNA.ORG_PN=AAC_ADTS")
	return strings.Join(p, ",")
}()

func invokeConnectionManager(c *call) error {
	switch c.action {
	case "GetProtocolInfo":
		c.out["Source"], c.out["Sink"] = "", sinkProtocolInfo
	case "GetCurrentConnectionIDs":
		c.out["ConnectionIDs"] = "0"
	case "GetCurrentConnectionInfo":
		if id := c.arg("ConnectionID"); id != "0" {
			return errUPnP(706, "Invalid connection reference")
		}
		c.out = map[string]string{"RcsID": "0", "AVTransportID": "0", "ProtocolInfo": "", "PeerConnectionManager": "", "PeerConnectionID": "-1",
			"Direction": "Input", "Status": "OK"}
	default:
		return errInvalidAction
	}
	return nil
}
