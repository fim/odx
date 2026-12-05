// Package roontest is a fake Roon Core for tests: a websocket server on 127.0.0.1 that speaks MOO/1 as the official
// node-roon-api library expects a Core to (docs/ROON.md): registry info and register (held until Approve when the
// extension's token is not one it issued), transport subscribe_zones with Subscribed and Changed, image get_image, and
// requests of its own to the extension (ping). It never touches the network beyond loopback.
package roontest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Image is an image the fake serves for an image_key.
type Image struct {
	ContentType string
	Data        []byte
}

// Core is the fake. Its fields are set before the extension connects.
type Core struct {
	ID, Name string
	// Approved: register succeeds at once. When false, a register without a token this Core issued is held until
	// Approve, as a real Core holds it until the owner enables the extension in Settings → Extensions.
	Approved bool

	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	conns    map[*conn]bool
	zones    []any
	images   map[string]Image
	issued   string           // the token handed out on registration
	regs     []map[string]any // every register request's body
	held     []*heldReg
	imgReqs  []map[string]any
	subs     map[*conn]string // the Request-Id of each connection's zone subscription
	statuses []map[string]any // status bodies the extension sent
}

type heldReg struct {
	c  *conn
	id string
}

type conn struct {
	ws      *websocket.Conn
	wmu     sync.Mutex
	mu      sync.Mutex
	nextID  int
	pending map[string]chan Msg
}

// Msg is one MOO message as the fake parsed it.
type Msg struct {
	Verb, Name, ID, ContentType string
	Body                        []byte
}

// New starts a fake Core and stops it when the test ends.
func New(t *testing.T) *Core {
	t.Helper()
	c := &Core{ID: "core-1", Name: "Fake Core", t: t, conns: map[*conn]bool{}, images: map[string]Image{}, subs: map[*conn]string{}, issued: "token-for-core-1"}
	c.srv = httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(func() { c.Drop(); c.srv.Close() })
	return c
}

// Addr is host:port of the Core's websocket (ws://Addr/api).
func (c *Core) Addr() string { return strings.TrimPrefix(c.srv.URL, "http://") }

// Port is the Core's port.
func (c *Core) Port() int {
	_, p, _ := net.SplitHostPort(c.Addr())
	n, _ := strconv.Atoi(p)
	return n
}

// Token is the token the Core issues.
func (c *Core) Token() string { return c.issued }

// SetZones sets what a new zone subscription is answered with (Subscribed {zones}).
func (c *Core) SetZones(zones ...any) {
	c.mu.Lock()
	c.zones = zones
	c.mu.Unlock()
}

// SetImage serves data for key.
func (c *Core) SetImage(key, ctype string, data []byte) {
	c.mu.Lock()
	c.images[key] = Image{ctype, data}
	c.mu.Unlock()
}

// Registrations are the register requests' bodies so far.
func (c *Core) Registrations() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.regs...)
}

// ImageRequests are the get_image requests' bodies so far.
func (c *Core) ImageRequests() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.imgReqs...)
}

// Connections is how many extensions are connected now.
func (c *Core) Connections() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.conns)
}

// Subscribed reports whether some extension holds a zone subscription.
func (c *Core) Subscribed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.subs) > 0
}

// Approve enables the extension: held registrations complete.
func (c *Core) Approve() {
	c.mu.Lock()
	c.Approved = true
	held := c.held
	c.held = nil
	c.mu.Unlock()
	for _, h := range held {
		c.registered(h.c, h.id)
	}
}

// Changed sends a zone subscription's CONTINUE Changed with body to every subscriber.
func (c *Core) Changed(body any) {
	c.mu.Lock()
	subs := map[*conn]string{}
	for k, v := range c.subs {
		subs[k] = v
	}
	c.mu.Unlock()
	for k, id := range subs {
		k.send("CONTINUE", "Changed", id, body)
	}
}

// Request sends a request of the Core's own to every connected extension (com.roonlabs.ping:1/ping, say) and
// returns the first answer.
func (c *Core) Request(name string, body any) (Msg, error) {
	c.mu.Lock()
	var cs []*conn
	for k := range c.conns {
		cs = append(cs, k)
	}
	c.mu.Unlock()
	if len(cs) == 0 {
		return Msg{}, fmt.Errorf("no extension connected")
	}
	k := cs[0]
	k.mu.Lock()
	id := strconv.Itoa(k.nextID)
	k.nextID++
	ch := make(chan Msg, 4)
	k.pending[id] = ch
	k.mu.Unlock()
	k.send("REQUEST", name, id, body)
	select {
	case m := <-ch:
		return m, nil
	case <-time.After(3 * time.Second):
		return Msg{}, fmt.Errorf("no answer to %s", name)
	}
}

// Drop closes every extension's connection, as a Core that restarts.
func (c *Core) Drop() {
	c.mu.Lock()
	var cs []*conn
	for k := range c.conns {
		cs = append(cs, k)
	}
	c.held = nil
	c.mu.Unlock()
	for _, k := range cs {
		k.ws.CloseNow()
	}
}

func (c *Core) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api" {
		http.NotFound(w, r)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(16 << 20)
	k := &conn{ws: ws, pending: map[string]chan Msg{}}
	c.mu.Lock()
	c.conns[k] = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.conns, k)
		delete(c.subs, k)
		c.mu.Unlock()
		ws.CloseNow()
	}()
	for {
		_, b, err := ws.Read(context.Background())
		if err != nil {
			return
		}
		m, err := Parse(b)
		if err != nil {
			c.t.Errorf("fake core: the extension sent a bad message: %v: %q", err, b)
			return
		}
		if m.Verb != "REQUEST" {
			k.mu.Lock()
			ch := k.pending[m.ID]
			if m.Verb == "COMPLETE" {
				delete(k.pending, m.ID)
			}
			k.mu.Unlock()
			if ch != nil {
				ch <- m
			}
			continue
		}
		c.request(k, m)
	}
}

func (c *Core) request(k *conn, m Msg) {
	var body map[string]any
	if len(m.Body) > 0 {
		if m.ContentType != "application/json" {
			k.send("COMPLETE", "InvalidRequest", m.ID, map[string]any{"error": "want json"})
			return
		}
		if err := json.Unmarshal(m.Body, &body); err != nil {
			k.send("COMPLETE", "InvalidRequest", m.ID, map[string]any{"error": err.Error()})
			return
		}
	}
	switch m.Name {
	case "com.roonlabs.registry:1/info":
		k.send("COMPLETE", "Success", m.ID, map[string]any{"core_id": c.ID, "display_name": c.Name, "display_version": "2.0 (fake)"})
	case "com.roonlabs.registry:1/register":
		c.mu.Lock()
		c.regs = append(c.regs, body)
		tok, _ := body["token"].(string)
		ok := c.Approved || tok == c.issued
		if !ok {
			c.held = append(c.held, &heldReg{k, m.ID})
		}
		c.mu.Unlock()
		if ok {
			c.registered(k, m.ID)
		}
	case "com.roonlabs.transport:2/subscribe_zones":
		c.mu.Lock()
		c.subs[k] = m.ID
		zones := c.zones
		c.mu.Unlock()
		if zones == nil {
			zones = []any{}
		}
		k.send("CONTINUE", "Subscribed", m.ID, map[string]any{"zones": zones})
	case "com.roonlabs.image:1/get_image":
		key, _ := body["image_key"].(string)
		c.mu.Lock()
		c.imgReqs = append(c.imgReqs, body)
		img, ok := c.images[key]
		c.mu.Unlock()
		if !ok {
			k.send("COMPLETE", "NotFound", m.ID, nil)
			return
		}
		k.sendRaw("COMPLETE", "Success", m.ID, img.ContentType, img.Data)
	default:
		k.send("COMPLETE", "InvalidRequest", m.ID, map[string]any{"error": "unknown request " + m.Name})
	}
}

func (c *Core) registered(k *conn, id string) {
	k.send("COMPLETE", "Registered", id, map[string]any{
		"core_id": c.ID, "display_name": c.Name, "display_version": "2.0 (fake)", "token": c.issued,
		"provided_services": []string{"com.roonlabs.transport:2", "com.roonlabs.image:1"}, "http_port": c.Port(),
	})
}

func (k *conn) send(verb, name, id string, body any) {
	if body == nil {
		k.sendRaw(verb, name, id, "", nil)
		return
	}
	b, _ := json.Marshal(body)
	k.sendRaw(verb, name, id, "application/json", b)
}

func (k *conn) sendRaw(verb, name, id, ctype string, body []byte) {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "MOO/1 %s %s\nRequest-Id: %s\n", verb, name, id)
	if body != nil {
		fmt.Fprintf(&buf, "Content-Length: %d\nContent-Type: %s\n", len(body), ctype)
	}
	buf.WriteString("\n")
	buf.Write(body)
	k.wmu.Lock()
	defer k.wmu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = k.ws.Write(ctx, websocket.MessageBinary, buf.Bytes())
}

// Parse reads one MOO/1 message, independently of the package under test (moo.js's parse, docs/ROON.md).
func Parse(b []byte) (Msg, error) {
	head, rest, ok := bytes.Cut(b, []byte("\n\n"))
	if !ok {
		return Msg{}, fmt.Errorf("no blank line after the header")
	}
	lines := strings.Split(string(head), "\n")
	f := strings.SplitN(lines[0], " ", 3)
	if len(f) != 3 || f[0] != "MOO/1" {
		return Msg{}, fmt.Errorf("bad first line %q", lines[0])
	}
	m := Msg{Verb: f[1], Name: f[2]}
	n := -1
	for _, l := range lines[1:] {
		k, v, ok := strings.Cut(l, ": ")
		if !ok {
			return Msg{}, fmt.Errorf("bad header %q", l)
		}
		switch k {
		case "Request-Id":
			m.ID = v
		case "Content-Type":
			m.ContentType = v
		case "Content-Length":
			n, _ = strconv.Atoi(v)
		}
	}
	if m.ID == "" {
		return Msg{}, fmt.Errorf("no Request-Id")
	}
	if n >= 0 {
		if n > len(rest) || m.ContentType == "" {
			return Msg{}, fmt.Errorf("Content-Length %d with %d bytes, type %q", n, len(rest), m.ContentType)
		}
		m.Body = rest[:n]
	} else if len(rest) > 0 {
		return Msg{}, fmt.Errorf("a body without Content-Length")
	}
	return m, nil
}
