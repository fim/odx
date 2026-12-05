// Package jrpc is a client for flatmax's jrpc-oo protocol: JSON-RPC 2.0 over WebSocket where both ends expose
// methods. See docs/API-MAP.md §2 for the wire contract this implements.
package jrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/fim/odx/internal/netx"
)

// Handler serves a server→client call. args are the raw values of params.args.
type Handler func(ctx context.Context, args []json.RawMessage) (any, error)

var (
	// ErrUnknownMethod is returned without sending anything when the server did not advertise the method.
	ErrUnknownMethod = errors.New("jrpc: method not offered by the server")
	// ErrClosed is returned for calls on a connection that has closed.
	ErrClosed = errors.New("jrpc: connection closed")
)

// RemoteError is a JSON-RPC error returned by the server.
type RemoteError struct {
	Method  string
	Code    int
	Message string
}

func (e *RemoteError) Error() string {
	return fmt.Sprintf("jrpc: %s: remote error %d: %s", e.Method, e.Code, e.Message)
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

const handshakeMethod = "system.listComponents"

// Conn is one jrpc-oo connection. It is safe for concurrent use.
type Conn struct {
	ws        *websocket.Conn
	handlers  map[string]Handler
	advertise map[string]bool

	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan message
	remote  map[string]bool
	err     error

	done   chan struct{}
	cancel context.CancelFunc
}

// DialOptions adjusts Dial.
type DialOptions struct {
	// InsecureTLS accepts the unit's self-signed certificate on its wss services (see netx.InsecureClient).
	InsecureTLS bool
}

// Dial connects to url, completes the handshake and starts serving handlers for server pushes.
// The handshake advertises exactly the handler names, which is what makes the server push to them.
func Dial(ctx context.Context, url string, handlers map[string]Handler) (*Conn, error) {
	return DialWith(ctx, url, handlers, DialOptions{})
}

// DialWith is Dial with options.
func DialWith(ctx context.Context, url string, handlers map[string]Handler, opts DialOptions) (*Conn, error) {
	// netx resolves .local names to IPv4 on every dial: the unit's DHCP address changes across power cycles.
	hc := netx.Client(0)
	if opts.InsecureTLS {
		hc = netx.InsecureClient(0)
	}
	ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		return nil, fmt.Errorf("jrpc: dial %s: %w", url, err)
	}
	ws.SetReadLimit(64 << 20) // profile and diagnostic payloads are large
	loopCtx, cancel := context.WithCancel(context.Background())
	c := &Conn{
		ws:        ws,
		handlers:  handlers,
		advertise: map[string]bool{handshakeMethod: true, "system.extension.dual-batch": true},
		pending:   map[int64]chan message{},
		done:      make(chan struct{}),
		cancel:    cancel,
	}
	for name := range handlers {
		c.advertise[name] = true
	}
	requests := make(chan message, 256)
	go c.serveLoop(loopCtx, requests)
	go c.readLoop(loopCtx, requests)

	res, err := c.call(ctx, handshakeMethod, c.advertise)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("jrpc: handshake with %s: %w", url, err)
	}
	var remote map[string]bool
	if err := json.Unmarshal(res, &remote); err != nil {
		c.Close()
		return nil, fmt.Errorf("jrpc: handshake with %s: bad component list: %w", url, err)
	}
	c.mu.Lock()
	c.remote = remote
	c.mu.Unlock()
	return c, nil
}

// Has reports whether the server advertised method.
func (c *Conn) Has(method string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remote[method]
}

// Call invokes method with positional args and returns the raw result.
func (c *Conn) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if !c.Has(method) {
		select {
		case <-c.done:
			return nil, c.closedErr()
		default:
		}
		return nil, fmt.Errorf("%w: %s", ErrUnknownMethod, method)
	}
	if args == nil {
		args = []any{}
	}
	return c.call(ctx, method, map[string]any{"args": args})
}

func (c *Conn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	p, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("jrpc: %s: encode params: %w", method, err)
	}
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return nil, c.closedErr()
	}
	c.nextID++
	id := c.nextID
	ch := make(chan message, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("jrpc: %s: %w", method, err)
	}
	idJSON, _ := json.Marshal(id)
	if err := c.write(message{JSONRPC: "2.0", Method: method, Params: p, ID: idJSON}); err != nil {
		return nil, err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, &RemoteError{Method: method, Code: m.Error.Code, Message: m.Error.Message}
		}
		return m.Result, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("jrpc: %s: %w", method, ctx.Err())
	case <-c.done:
		return nil, c.closedErr()
	}
}

// Done is closed when the connection ends.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err returns why the connection ended, or nil while it is open.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close ends the connection.
func (c *Conn) Close() error {
	c.shutdown(ErrClosed)
	return c.ws.Close(websocket.StatusNormalClosure, "")
}

func (c *Conn) closedErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil || errors.Is(c.err, ErrClosed) {
		return ErrClosed
	}
	return fmt.Errorf("%w: %v", ErrClosed, c.err)
}

func (c *Conn) shutdown(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.err = err
	c.cancel()
	close(c.done)
}

// writeTimeout bounds one frame write. It is deliberately not the caller's deadline: the WebSocket library closes
// the whole connection when a write's context ends, so a slow or cancelled call must never reach the write with
// its own context. Only a write that is genuinely stuck for this long takes the connection down.
const writeTimeout = 10 * time.Second

func (c *Conn) write(m message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("jrpc: encode: %w", err)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := c.ws.Write(ctx, websocket.MessageText, b); err != nil {
		return fmt.Errorf("jrpc: write: %w", err)
	}
	return nil
}

// serveLoop answers server→client calls one at a time, in arrival order: pushes describe successive states, so
// handling them concurrently could apply an older state after a newer one.
func (c *Conn) serveLoop(ctx context.Context, requests <-chan message) {
	for {
		select {
		case m := <-requests:
			c.serve(ctx, m)
		case <-ctx.Done():
			return
		}
	}
}

func (c *Conn) readLoop(ctx context.Context, requests chan<- message) {
	for {
		typ, data, err := c.ws.Read(ctx)
		if err != nil {
			c.shutdown(err)
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		msgs, err := decodeFrame(data)
		if err != nil {
			continue // a malformed frame must not take the connection down
		}
		for _, m := range msgs {
			if m.Method != "" {
				select {
				case requests <- m:
				case <-ctx.Done():
					return
				}
				continue
			}
			var id int64
			if json.Unmarshal(m.ID, &id) != nil {
				continue
			}
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id) // a duplicate response for the same id is dropped, never blocks the loop
			c.mu.Unlock()
			if ch != nil {
				ch <- m // buffered, and only ever sent once
			}
		}
	}
}

func (c *Conn) serve(ctx context.Context, m message) {
	var result any
	var rerr *rpcError
	switch {
	case m.Method == handshakeMethod:
		result = c.advertise
	case c.handlers[m.Method] != nil:
		var p struct {
			Args []json.RawMessage `json:"args"`
		}
		_ = json.Unmarshal(m.Params, &p)
		res, err := c.handlers[m.Method](ctx, p.Args)
		if err != nil {
			rerr = &rpcError{Code: -32000, Message: err.Error()}
		} else {
			result = res
		}
	default:
		rerr = &rpcError{Code: -32601, Message: "Unknown method"}
	}
	if len(m.ID) == 0 || string(m.ID) == "null" {
		return // notification: no reply
	}
	reply := message{JSONRPC: "2.0", ID: m.ID, Error: rerr}
	if rerr == nil {
		b, err := json.Marshal(result)
		if err != nil {
			reply.Error = &rpcError{Code: -32603, Message: err.Error()}
		} else {
			reply.Result = b
		}
	}
	_ = c.write(reply)
}

// decodeFrame accepts the three framings jrpc-oo uses: a single object, an array batch, and the dual-batch object
// {"requests":[...],"responses":[...]}.
func decodeFrame(data []byte) ([]message, error) {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '[' {
		var ms []message
		if err := json.Unmarshal(data, &ms); err != nil {
			return nil, err
		}
		return ms, nil
	}
	var probe struct {
		JSONRPC   string    `json:"jsonrpc"`
		Requests  []message `json:"requests"`
		Responses []message `json:"responses"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, err
	}
	if probe.JSONRPC == "" && (probe.Requests != nil || probe.Responses != nil) {
		return append(probe.Responses, probe.Requests...), nil
	}
	var m message
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return []message{m}, nil
}
