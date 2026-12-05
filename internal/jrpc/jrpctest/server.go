// Package jrpctest is an in-process fake of the unit's jrpc-oo WebSocket server, for tests.
//
// It reproduces the handshake recorded from the real server (fixtures/, docs/API-MAP.md §2): on connect the server
// calls system.listComponents on the client twice (once with its own method map, once with []), and answers the
// client's system.listComponents with its method map. Pushes go only to clients that advertised the method.
package jrpctest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Method implements one server-side RPC. args are the raw values of params.args.
type Method func(args []json.RawMessage) (any, error)

// Error is returned by a Method to produce a JSON-RPC error response.
type Error struct {
	Code    int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

// Call is one recorded client→server call.
type Call struct {
	Method string
	Args   []json.RawMessage
}

// FrameMode selects how the fake server frames its outgoing messages.
type FrameMode int

const (
	// FrameSingle sends each message as its own JSON object.
	FrameSingle FrameMode = iota
	// FrameArray sends handshake messages as one JSON array batch.
	FrameArray
	// FrameDualBatch sends handshake messages as {"requests":[...],"responses":[...]}.
	FrameDualBatch
)

type Server struct {
	URL   string
	Frame FrameMode

	t       testing.TB
	http    *httptest.Server
	mu      sync.Mutex
	methods map[string]Method
	calls   []Call
	conns   []*conn
	joined  chan struct{}
}

type conn struct {
	ws        *websocket.Conn
	writeMu   sync.Mutex
	mu        sync.Mutex
	nextID    int
	advertise map[string]bool
	pending   map[int]chan message
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	ID      *int            `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// New starts a fake server exposing methods. It is closed when the test ends.
func New(t testing.TB, methods map[string]Method) *Server {
	t.Helper()
	s := &Server{t: t, methods: methods, joined: make(chan struct{}, 64)}
	s.http = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = "ws" + strings.TrimPrefix(s.http.URL, "http")
	t.Cleanup(s.Close)
	return s
}

// NewTLS is New over TLS with httptest's self-signed certificate, standing in for the unit's own self-signed
// certificate on wss :9000. Its URL starts with wss://.
func NewTLS(t testing.TB, methods map[string]Method) *Server {
	t.Helper()
	s := &Server{t: t, methods: methods, joined: make(chan struct{}, 64)}
	s.http = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	s.URL = "wss" + strings.TrimPrefix(s.http.URL, "https")
	t.Cleanup(s.Close)
	return s
}

// Close disconnects every client and stops the server.
func (s *Server) Close() {
	s.mu.Lock()
	conns := s.conns
	s.conns = nil
	s.mu.Unlock()
	for _, c := range conns {
		c.ws.Close(websocket.StatusGoingAway, "server closing")
	}
	s.http.Close()
}

// DropClients closes every client connection but keeps the server listening, to exercise reconnects.
func (s *Server) DropClients() {
	s.mu.Lock()
	conns := s.conns
	s.conns = nil
	s.mu.Unlock()
	for _, c := range conns {
		c.ws.Close(websocket.StatusGoingAway, "dropped")
	}
}

// SetMethod adds or replaces a method while the server runs.
func (s *Server) SetMethod(name string, m Method) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.methods[name] = m
}

// Clients returns the number of connected clients.
func (s *Server) Clients() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// Calls returns the client calls received so far, excluding the handshake.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// WaitJoined blocks until a client has completed its handshake.
func (s *Server) WaitJoined(timeout time.Duration) {
	s.t.Helper()
	select {
	case <-s.joined:
	case <-time.After(timeout):
		s.t.Fatalf("jrpctest: no client joined within %v", timeout)
	}
}

// Notify sends method to every client that advertised it without waiting for replies. Successive calls arrive in
// order, which lets tests check that the client handles pushes in order.
func (s *Server) Notify(ctx context.Context, method string, args ...any) {
	s.mu.Lock()
	conns := append([]*conn(nil), s.conns...)
	s.mu.Unlock()
	if args == nil {
		args = []any{}
	}
	for _, c := range conns {
		c.mu.Lock()
		ok := c.advertise[method]
		c.nextID++
		id := c.nextID
		c.mu.Unlock()
		if ok {
			c.write(ctx, message{JSONRPC: "2.0", Method: method, Params: mustJSON(map[string]any{"args": args}), ID: &id})
		}
	}
}

// Push calls method on every connected client that advertised it and waits for their replies.
// It returns the number of clients that were called.
func (s *Server) Push(ctx context.Context, method string, args ...any) (int, error) {
	s.mu.Lock()
	conns := append([]*conn(nil), s.conns...)
	s.mu.Unlock()
	n := 0
	for _, c := range conns {
		c.mu.Lock()
		ok := c.advertise[method]
		c.mu.Unlock()
		if !ok {
			continue
		}
		if args == nil {
			args = []any{}
		}
		if _, err := c.request(ctx, method, map[string]any{"args": args}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func (s *Server) componentMap() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := map[string]bool{"system.listComponents": true, "system.extension.dual-batch": true}
	for name := range s.methods {
		m[name] = true
	}
	return m
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(64 << 20)
	c := &conn{ws: ws, advertise: map[string]bool{}, pending: map[int]chan message{}}
	s.mu.Lock()
	s.conns = append(s.conns, c)
	s.mu.Unlock()
	ctx := r.Context()

	// Server side of the handshake, as recorded: two listComponents requests to the client.
	comps := s.componentMap()
	c.mu.Lock()
	id1, id2 := c.nextID+1, c.nextID+2
	c.nextID += 2
	ch1, ch2 := make(chan message, 1), make(chan message, 1)
	c.pending[id1], c.pending[id2] = ch1, ch2
	c.mu.Unlock()
	reqs := []message{
		{JSONRPC: "2.0", Method: "system.listComponents", Params: mustJSON(comps), ID: &id1},
		{JSONRPC: "2.0", Method: "system.listComponents", Params: json.RawMessage(`[]`), ID: &id2},
	}
	switch s.Frame {
	case FrameArray:
		c.write(ctx, reqs)
	case FrameDualBatch:
		c.write(ctx, map[string]any{"requests": reqs, "responses": []message{}})
	default:
		for _, m := range reqs {
			c.write(ctx, m)
		}
	}
	go func() {
		for _, ch := range []chan message{ch1, ch2} {
			select {
			case m := <-ch:
				var adv map[string]bool
				if json.Unmarshal(m.Result, &adv) == nil {
					c.mu.Lock()
					for k, v := range adv {
						c.advertise[k] = v
					}
					c.mu.Unlock()
				}
			case <-ctx.Done():
				return
			}
		}
		s.joined <- struct{}{}
	}()

	defer func() {
		s.mu.Lock()
		for i, x := range s.conns {
			if x == c {
				s.conns = append(s.conns[:i], s.conns[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
	}()
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			return
		}
		for _, m := range decode(data) {
			switch {
			case m.Method != "":
				go s.handle(ctx, c, m)
			case m.ID != nil:
				c.mu.Lock()
				ch := c.pending[*m.ID]
				delete(c.pending, *m.ID)
				c.mu.Unlock()
				if ch != nil {
					ch <- m
				}
			}
		}
	}
}

func (s *Server) handle(ctx context.Context, c *conn, m message) {
	if m.Method == "system.listComponents" {
		var adv map[string]bool
		if json.Unmarshal(m.Params, &adv) == nil {
			c.mu.Lock()
			for k, v := range adv {
				c.advertise[k] = v
			}
			c.mu.Unlock()
		}
		if m.ID != nil {
			c.write(ctx, message{JSONRPC: "2.0", ID: m.ID, Result: mustJSON(s.componentMap())})
		}
		return
	}
	var p struct {
		Args []json.RawMessage `json:"args"`
	}
	_ = json.Unmarshal(m.Params, &p)
	s.mu.Lock()
	s.calls = append(s.calls, Call{Method: m.Method, Args: p.Args})
	fn := s.methods[m.Method]
	s.mu.Unlock()
	if m.ID == nil {
		return
	}
	reply := message{JSONRPC: "2.0", ID: m.ID}
	if fn == nil {
		reply.Error = &struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}{-32601, "Unknown remote method"}
	} else if res, err := fn(p.Args); err != nil {
		code := -32000
		if e, ok := err.(*Error); ok {
			code = e.Code
		}
		reply.Error = &struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}{code, err.Error()}
	} else {
		reply.Result = mustJSON(res)
	}
	c.write(ctx, reply)
}

func (c *conn) request(ctx context.Context, method string, params any) (message, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan message, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	c.write(ctx, message{JSONRPC: "2.0", Method: method, Params: mustJSON(params), ID: &id})
	select {
	case m := <-ch:
		if m.Error != nil {
			return m, fmt.Errorf("client error %d: %s", m.Error.Code, m.Error.Message)
		}
		return m, nil
	case <-ctx.Done():
		return message{}, ctx.Err()
	}
}

func (c *conn) write(ctx context.Context, v any) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.Write(ctx, websocket.MessageText, mustJSON(v))
}

func decode(data []byte) []message {
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "[") {
		var ms []message
		_ = json.Unmarshal(data, &ms)
		return ms
	}
	var batch struct {
		Requests  []message `json:"requests"`
		Responses []message `json:"responses"`
	}
	if json.Unmarshal(data, &batch) == nil && (batch.Requests != nil || batch.Responses != nil) {
		return append(batch.Requests, batch.Responses...)
	}
	var m message
	if json.Unmarshal(data, &m) != nil {
		return nil
	}
	return []message{m}
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
