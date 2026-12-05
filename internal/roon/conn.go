package roon

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// mooConn is one websocket to a Core carrying MOO/1: requests out (numbered from 0, answered by CONTINUE and
// COMPLETE with the same Request-Id) and the Core's requests in. Frames are sent binary, as
// transport-websocket.js sends them; text and binary frames are both read.
type mooConn struct {
	ws     *websocket.Conn
	ctx    context.Context // ends when the connection does
	cancel context.CancelFunc
	serve  func(*mooConn, message)

	wmu sync.Mutex

	mu      sync.Mutex
	next    int64
	pending map[int64]func(message)
}

func newMooConn(parent context.Context, ws *websocket.Conn, serve func(*mooConn, message)) *mooConn {
	ctx, cancel := context.WithCancel(parent)
	return &mooConn{ws: ws, ctx: ctx, cancel: cancel, serve: serve, pending: map[int64]func(message){}}
}

func (mc *mooConn) close() {
	mc.cancel()
	mc.ws.CloseNow()
}

func (mc *mooConn) write(b []byte) error {
	mc.wmu.Lock()
	defer mc.wmu.Unlock()
	ctx, cancel := context.WithTimeout(mc.ctx, 10*time.Second)
	defer cancel()
	err := mc.ws.Write(ctx, websocket.MessageBinary, b)
	if err != nil {
		mc.close()
	}
	return err
}

func jsonBody(body any) (string, []byte, error) {
	if body == nil {
		return "", nil, nil
	}
	b, err := json.Marshal(body)
	return "application/json", b, err
}

// request sends a request whose every answer goes to cb (in the read loop: cb must not block).
func (mc *mooConn) request(name string, body any, cb func(message)) error {
	ctype, b, err := jsonBody(body)
	if err != nil {
		return err
	}
	mc.mu.Lock()
	id := mc.next
	mc.next++
	mc.pending[id] = cb
	mc.mu.Unlock()
	return mc.write(encode("REQUEST", name, id, ctype, b))
}

var errClosed = errors.New("the connection to the Roon Core closed")

// call sends a request and waits for its first answer.
func (mc *mooConn) call(ctx context.Context, name string, body any) (message, error) {
	got := make(chan message, 1)
	if err := mc.request(name, body, func(m message) {
		select {
		case got <- m:
		default:
		}
	}); err != nil {
		return message{}, err
	}
	select {
	case m := <-got:
		return m, nil
	case <-ctx.Done():
		return message{}, ctx.Err()
	case <-mc.ctx.Done():
		return message{}, errClosed
	}
}

// reply answers one of the Core's requests.
func (mc *mooConn) reply(verb, name string, id int64, body any) {
	ctype, b, err := jsonBody(body)
	if err != nil {
		return
	}
	_ = mc.write(encode(verb, name, id, ctype, b))
}

// readLoop reads until the connection ends; a message it cannot parse, or an answer to no request, ends it (as
// lib.js closes the transport then).
func (mc *mooConn) readLoop() error {
	defer mc.close()
	for {
		_, b, err := mc.ws.Read(mc.ctx)
		if err != nil {
			if mc.ctx.Err() != nil {
				return nil
			}
			return errClosed
		}
		m, err := parse(b)
		if err != nil {
			return err
		}
		if m.verb == "REQUEST" {
			mc.serve(mc, m)
			continue
		}
		mc.mu.Lock()
		cb, ok := mc.pending[m.id]
		if m.verb == "COMPLETE" {
			delete(mc.pending, m.id)
		}
		mc.mu.Unlock()
		if !ok {
			return errors.New("the Roon Core answered a request that was not made")
		}
		if cb != nil {
			cb(m)
		}
	}
}

// heartbeat pings the websocket every period and drops it when a ping goes unanswered (transport-websocket.js).
func (mc *mooConn) heartbeat(period time.Duration) {
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-mc.ctx.Done():
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(mc.ctx, period)
		err := mc.ws.Ping(ctx)
		cancel()
		if err != nil {
			mc.close()
			return
		}
	}
}
