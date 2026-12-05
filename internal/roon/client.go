// Package roon makes the gateway a read-only Roon extension (docs/ROON.md): it registers with a Roon Core over the
// Core's websocket API, speaking MOO/1 as RoonLabs' node-roon-api does, subscribes to the zones and keeps what each
// plays, and fetches now-playing artwork through the Core's image service. Roon sends a Squeezebox or an AirPlay
// player audio only; this is where the gateway learns the title, artist, album and artwork of what Roon plays to it.
//
// It never sends Roon anything but registration, the zone subscription and image requests: no transport control.
package roon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// What the gateway registers as. Nothing personal: Roon shows these in Settings → Extensions.
const (
	ExtensionID    = "io.odx.gateway"
	displayName    = "odx"
	publisher      = "odx"
	email          = "noreply@localhost"
	displayVersion = "1.0"
)

// The services: the gateway requires the Core's transport and image services and provides ping (which every
// node-roon-api extension provides, lib.js init_services) and status (the line Roon shows under the extension).
const (
	svcRegistry  = "com.roonlabs.registry:1"
	svcTransport = "com.roonlabs.transport:2"
	svcImage     = "com.roonlabs.image:1"
	svcPing      = "com.roonlabs.ping:1"
	svcStatus    = "com.roonlabs.status:1"
)

// ImageSize is the width and height artwork is asked for at (scale "fit", JPEG).
const ImageSize = 600

// maxImage bounds an image the Core sends.
const maxImage = 4 << 20

// DefaultPorts are tried, in turn, when no port is configured and SOOD finds none.
var DefaultPorts = []int{9330, 9100}

// Config configures a Client; zero values take the defaults.
type Config struct {
	// Host is the Core's address. Default 127.0.0.1 (the Core runs on the gateway's own Mac).
	Host string
	// Port is the Core's websocket port; 0: ask the host by SOOD, then try Ports.
	Port     int
	SoodPort int           // default SoodPort (9003)
	SoodWait time.Duration // how long a SOOD answer is waited for; default 1.5 s
	Ports    []int         // default DefaultPorts
	// DataDir keeps the token the Core issues (roon.json, 0600); empty: in memory only.
	DataDir string
	// OnChange is called (with no lock held) when the zones or the status changed. It must not block.
	OnChange func()
	Logf     func(format string, args ...any)
	// Backoff is the first wait before connecting again, doubling to MaxBackoff. Defaults 1 s and 30 s.
	Backoff, MaxBackoff time.Duration
	// Grace is how long a registration may take before the status says it waits for approval. Default 1 s.
	Grace time.Duration
	// Heartbeat is how often the websocket is pinged; a ping unanswered for as long drops it. Default 10 s
	// (transport-websocket.js).
	Heartbeat time.Duration
}

// Status is the extension's state for the Play page.
type Status struct {
	State  string `json:"state"` // "off", "looking", "waiting for approval", "connected"
	Core   string `json:"core,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// Client is the extension. Its methods are safe for concurrent use.
type Client struct {
	cfg Config

	mu      sync.Mutex
	status  Status
	zones   map[string]zoneEntry
	cur     *mooConn
	tokens  map[string]string // when there is no DataDir
	images  map[string]image
	imgKeys []string // oldest first
}

type zoneEntry struct {
	z  Zone
	at time.Time // when its seek position arrived
}

type image struct {
	body  []byte
	ctype string
}

// New makes a client; Run connects it.
func New(cfg Config) *Client {
	if cfg.Host == "" {
		cfg.Host = "127.0.0.1"
	}
	if cfg.SoodPort == 0 {
		cfg.SoodPort = SoodPort
	}
	if cfg.SoodWait == 0 {
		cfg.SoodWait = 1500 * time.Millisecond
	}
	if cfg.Ports == nil {
		cfg.Ports = DefaultPorts
	}
	if cfg.Backoff == 0 {
		cfg.Backoff = time.Second
	}
	if cfg.MaxBackoff == 0 {
		cfg.MaxBackoff = 30 * time.Second
	}
	if cfg.Grace == 0 {
		cfg.Grace = time.Second
	}
	if cfg.Heartbeat == 0 {
		cfg.Heartbeat = 10 * time.Second
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &Client{cfg: cfg, status: Status{State: "looking", Detail: "Starting"}, zones: map[string]zoneEntry{},
		tokens: map[string]string{}, images: map[string]image{}}
}

// Status is the extension's state now.
func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// Zones are the Core's zones now, by zone id.
func (c *Client) Zones() []Zone {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Zone, 0, len(c.zones))
	for _, e := range c.zones {
		out = append(out, e.z)
	}
	slices.SortFunc(out, func(a, b Zone) int {
		if a.ZoneID < b.ZoneID {
			return -1
		}
		if a.ZoneID > b.ZoneID {
			return 1
		}
		return 0
	})
	return out
}

// NowPlaying is what Roon plays to the player (Match: by name, or with fallback the one zone playing).
func (c *Client) NowPlaying(player string, fallback bool) (Track, bool) {
	zones := c.Zones()
	z, ok := Match(zones, player, fallback)
	if !ok {
		return Track{}, false
	}
	c.mu.Lock()
	at := c.zones[z.ZoneID].at
	c.mu.Unlock()
	return z.track(at, time.Now()), true
}

func (c *Client) setStatus(s Status) {
	c.mu.Lock()
	same := c.status == s
	c.status = s
	c.mu.Unlock()
	if !same {
		if s.State != "looking" || s.Detail != "" {
			c.cfg.Logf("roon: %s %s %s", s.State, s.Core, s.Detail)
		}
		c.changed()
	}
}

func (c *Client) changed() {
	if c.cfg.OnChange != nil {
		c.cfg.OnChange()
	}
}

// Run connects to the Core and keeps connecting again after it drops, until ctx is cancelled; it returns nil then.
func (c *Client) Run(ctx context.Context) error {
	defer c.setStatus(Status{State: "off"})
	wait := c.cfg.Backoff
	for {
		registered, err := c.session(ctx)
		c.mu.Lock()
		hadZones := len(c.zones) > 0
		c.zones = map[string]zoneEntry{}
		c.cur = nil
		c.mu.Unlock()
		if hadZones {
			c.changed()
		}
		if ctx.Err() != nil {
			return nil
		}
		if registered {
			wait = c.cfg.Backoff
		}
		detail := "the Roon Core went away"
		if err != nil {
			detail = err.Error()
		}
		c.setStatus(Status{State: "looking", Detail: detail})
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		wait = min(2*wait, c.cfg.MaxBackoff)
	}
}

// dial finds the Core's port and opens its websocket.
func (c *Client) dial(ctx context.Context) (*websocket.Conn, string, error) {
	ports := []int{c.cfg.Port}
	if c.cfg.Port == 0 {
		if p, err := discoverPort(ctx, c.cfg.Host, c.cfg.SoodPort, c.cfg.SoodWait); err == nil {
			ports = []int{p}
		} else {
			ports = c.cfg.Ports
		}
	}
	var last error
	for _, p := range ports {
		addr := net.JoinHostPort(c.cfg.Host, strconv.Itoa(p))
		dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ws, _, err := websocket.Dial(dctx, "ws://"+addr+"/api", nil)
		cancel()
		if err == nil {
			return ws, addr, nil
		}
		last = err
	}
	return nil, "", fmt.Errorf("no Roon Core at %s (%v)", c.cfg.Host, last)
}

// session is one connection: registration, the zone subscription, and the Core's requests, until it drops.
func (c *Client) session(ctx context.Context) (registered bool, err error) {
	ws, addr, err := c.dial(ctx)
	if err != nil {
		return false, err
	}
	ws.SetReadLimit(maxImage + 1<<20)
	mc := newMooConn(ctx, ws, c.serveRequest)
	defer mc.close()
	readDone := make(chan error, 1)
	go func() { readDone <- mc.readLoop() }()
	go mc.heartbeat(c.cfg.Heartbeat)

	ictx, cancel := context.WithTimeout(ctx, 10*time.Second)
	m, err := mc.call(ictx, svcRegistry+"/info", nil)
	cancel()
	if err != nil {
		return false, fmt.Errorf("the Roon Core at %s did not answer: %v", addr, err)
	}
	var info struct {
		CoreID      string `json:"core_id"`
		DisplayName string `json:"display_name"`
	}
	if err := json.Unmarshal(m.body, &info); err != nil || info.CoreID == "" {
		return false, fmt.Errorf("the Roon Core's info is not understood: %s", m.body)
	}
	reg := regInfo{
		ExtensionID: ExtensionID, DisplayName: displayName, DisplayVersion: displayVersion, Publisher: publisher, Email: email,
		RequiredServices: []string{svcTransport, svcImage}, OptionalServices: []string{}, ProvidedServices: []string{svcStatus, svcPing},
		Token: c.loadToken(info.CoreID),
	}
	regs := make(chan message, 4)
	if err := mc.request(svcRegistry+"/register", reg, func(m message) {
		select {
		case regs <- m:
		default:
		}
	}); err != nil {
		return false, err
	}
	grace := time.NewTimer(c.cfg.Grace)
	defer grace.Stop()
	for {
		select {
		case <-ctx.Done():
			return registered, nil
		case err := <-readDone:
			return registered, err
		case <-grace.C:
			if !registered {
				c.setStatus(Status{State: "waiting for approval", Core: info.DisplayName,
					Detail: "Enable “" + displayName + "” in Roon → Settings → Extensions"})
			}
		case m := <-regs:
			if m.name != "Registered" {
				return false, fmt.Errorf("the Roon Core refused the extension: %s %s", m.name, m.body)
			}
			var r struct {
				CoreID      string `json:"core_id"`
				DisplayName string `json:"display_name"`
				Token       string `json:"token"`
			}
			if err := json.Unmarshal(m.body, &r); err != nil || r.CoreID == "" {
				return false, fmt.Errorf("the Roon Core's registration is not understood: %s", m.body)
			}
			if r.Token != "" {
				if err := c.saveToken(r.CoreID, r.Token); err != nil {
					c.cfg.Logf("roon: the token could not be kept: %v", err)
				}
			}
			registered = true
			c.mu.Lock()
			c.cur = mc
			c.mu.Unlock()
			c.setStatus(Status{State: "connected", Core: r.DisplayName})
			if err := mc.request(svcTransport+"/subscribe_zones", map[string]any{"subscription_key": 0}, c.onZones(mc)); err != nil {
				return registered, err
			}
		}
	}
}

type regInfo struct {
	ExtensionID      string   `json:"extension_id"`
	DisplayName      string   `json:"display_name"`
	DisplayVersion   string   `json:"display_version"`
	Publisher        string   `json:"publisher"`
	Email            string   `json:"email"`
	RequiredServices []string `json:"required_services"`
	OptionalServices []string `json:"optional_services"`
	ProvidedServices []string `json:"provided_services"`
	Token            string   `json:"token,omitempty"`
}

// onZones follows the zone subscription (node-roon-api-transport subscribe_zones).
func (c *Client) onZones(mc *mooConn) func(message) {
	return func(m message) {
		now := time.Now()
		switch m.name {
		case "Subscribed":
			var b struct {
				Zones []Zone `json:"zones"`
			}
			if err := json.Unmarshal(m.body, &b); err != nil {
				c.cfg.Logf("roon: zones not understood: %v", err)
				return
			}
			c.mu.Lock()
			c.zones = map[string]zoneEntry{}
			for _, z := range b.Zones {
				c.zones[z.ZoneID] = zoneEntry{z, now}
			}
			c.mu.Unlock()
			c.changed()
		case "Changed":
			var b struct {
				Removed []string `json:"zones_removed"`
				Added   []Zone   `json:"zones_added"`
				Changed []Zone   `json:"zones_changed"`
				Seek    []struct {
					ZoneID       string   `json:"zone_id"`
					SeekPosition *float64 `json:"seek_position"`
				} `json:"zones_seek_changed"`
			}
			if err := json.Unmarshal(m.body, &b); err != nil {
				c.cfg.Logf("roon: a zone change not understood: %v", err)
				return
			}
			c.mu.Lock()
			for _, id := range b.Removed {
				delete(c.zones, id)
			}
			for _, z := range slices.Concat(b.Added, b.Changed) {
				c.zones[z.ZoneID] = zoneEntry{z, now}
			}
			for _, s := range b.Seek {
				e, ok := c.zones[s.ZoneID]
				if !ok || s.SeekPosition == nil {
					continue
				}
				// Replaced, not changed in place: Zones hands out copies that share these pointers.
				pos := *s.SeekPosition
				e.z.SeekPosition = &pos
				if e.z.NowPlaying != nil {
					np := *e.z.NowPlaying
					np.SeekPosition = &pos
					e.z.NowPlaying = &np
				}
				e.at = now
				c.zones[s.ZoneID] = e
			}
			c.mu.Unlock()
			if len(b.Removed)+len(b.Added)+len(b.Changed) > 0 {
				c.changed()
			}
		default:
			if m.verb == "COMPLETE" {
				c.cfg.Logf("roon: the zone subscription ended: %s %s", m.name, m.body)
				mc.close()
			}
		}
	}
}

// serveRequest answers the Core's own requests: ping and status; anything else is refused as lib.js refuses it.
func (c *Client) serveRequest(mc *mooConn, m message) {
	switch {
	case m.service == svcPing && m.name == "ping":
		mc.reply("COMPLETE", "Success", m.id, nil)
	case m.service == svcStatus:
		st := map[string]any{"message": "Showing what Roon plays on the gateway's Play page", "is_error": false}
		switch m.name {
		case "subscribe_status":
			mc.reply("CONTINUE", "Subscribed", m.id, st)
		case "get_status":
			mc.reply("COMPLETE", "Success", m.id, st)
		case "unsubscribe_status":
			mc.reply("COMPLETE", "Unsubscribed", m.id, nil)
		default:
			mc.reply("COMPLETE", "InvalidRequest", m.id, map[string]any{"error": "unknown request name (" + m.service + ") : " + m.name})
		}
	default:
		mc.reply("COMPLETE", "InvalidRequest", m.id, map[string]any{"error": "unknown service: " + m.service})
	}
}

var errNotConnected = errors.New("roon: not connected to a Roon Core")

// Image is the artwork for key from the Core's image service, at most ImageSize square, as JPEG. The last few are
// kept. Only an image is ever returned.
func (c *Client) Image(ctx context.Context, key string) ([]byte, string, error) {
	if key == "" {
		return nil, "", fmt.Errorf("roon: no image key")
	}
	c.mu.Lock()
	if img, ok := c.images[key]; ok {
		c.mu.Unlock()
		return img.body, img.ctype, nil
	}
	mc := c.cur
	c.mu.Unlock()
	if mc == nil {
		return nil, "", errNotConnected
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	m, err := mc.call(cctx, svcImage+"/get_image", map[string]any{"image_key": key, "scale": "fit", "width": ImageSize, "height": ImageSize, "format": "image/jpeg"})
	if err != nil {
		return nil, "", fmt.Errorf("roon: the image: %v", err)
	}
	if m.name != "Success" {
		return nil, "", fmt.Errorf("roon: the image: %s", m.name)
	}
	if len(m.body) == 0 || len(m.body) > maxImage {
		return nil, "", fmt.Errorf("roon: the image is empty or larger than %d MB", maxImage>>20)
	}
	ctype := http.DetectContentType(m.body)
	if len(ctype) < 6 || ctype[:6] != "image/" {
		return nil, "", fmt.Errorf("roon: the image is not one (%s, sent as %q)", ctype, m.contentType)
	}
	body := append([]byte(nil), m.body...)
	c.mu.Lock()
	if _, ok := c.images[key]; !ok {
		c.images[key] = image{body, ctype}
		c.imgKeys = append(c.imgKeys, key)
		for len(c.imgKeys) > 16 {
			delete(c.images, c.imgKeys[0])
			c.imgKeys = c.imgKeys[1:]
		}
	}
	c.mu.Unlock()
	return body, ctype, nil
}

// ---- the token ----

// tokenFile mirrors lib.js's persisted state: {"tokens": {core_id: token}}.
// tokenFile keeps the tokens the Cores issued, by Core id, to the extension named in it: a file for another id (one
// from before the rename to odx names none) holds tokens issued to that extension, which are neither sent nor kept.
type tokenFile struct {
	ExtensionID string            `json:"extension_id,omitempty"`
	Tokens      map[string]string `json:"tokens"`
}

func (c *Client) tokenPath() string { return filepath.Join(c.cfg.DataDir, "roon.json") }

func (c *Client) loadToken(coreID string) string {
	if c.cfg.DataDir == "" {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.tokens[coreID]
	}
	var f tokenFile
	b, err := os.ReadFile(c.tokenPath())
	if err != nil || json.Unmarshal(b, &f) != nil || f.ExtensionID != ExtensionID {
		return ""
	}
	return f.Tokens[coreID]
}

func (c *Client) saveToken(coreID, token string) error {
	if c.cfg.DataDir == "" {
		c.mu.Lock()
		c.tokens[coreID] = token
		c.mu.Unlock()
		return nil
	}
	var f tokenFile
	if b, err := os.ReadFile(c.tokenPath()); err == nil {
		_ = json.Unmarshal(b, &f)
	}
	if f.Tokens == nil || f.ExtensionID != ExtensionID {
		f = tokenFile{ExtensionID: ExtensionID, Tokens: map[string]string{}}
	}
	if f.Tokens[coreID] == token {
		return nil
	}
	f.Tokens[coreID] = token
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.cfg.DataDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.cfg.DataDir, ".roon-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), c.tokenPath())
}
