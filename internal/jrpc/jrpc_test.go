package jrpc_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/jrpc"
	"github.com/fim/odx/internal/jrpc/jrpctest"
)

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func echo(args []json.RawMessage) (any, error) { return args, nil }

func TestHandshakeLearnsRemoteMethods(t *testing.T) {
	for _, mode := range []jrpctest.FrameMode{jrpctest.FrameSingle, jrpctest.FrameArray, jrpctest.FrameDualBatch} {
		srv := jrpctest.New(t, map[string]jrpctest.Method{"Mixer.getState": echo})
		srv.Frame = mode
		c, err := jrpc.Dial(ctx(t), srv.URL, nil)
		if err != nil {
			t.Fatalf("mode %d: dial: %v", mode, err)
		}
		if !c.Has("Mixer.getState") {
			t.Errorf("mode %d: remote method not learned", mode)
		}
		if c.Has("Mixer.nonexistent") {
			t.Errorf("mode %d: unknown method reported as present", mode)
		}
		c.Close()
	}
}

func TestCallSendsArgsAndReturnsResult(t *testing.T) {
	srv := jrpctest.New(t, map[string]jrpctest.Method{
		"Mixer.setPlaybackChVolDBJSON": func(args []json.RawMessage) (any, error) {
			return `{"name":"Master","channel":0,"val":-32}`, nil
		},
	})
	c, err := jrpc.Dial(ctx(t), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	res, err := c.Call(ctx(t), "Mixer.setPlaybackChVolDBJSON", "Master", 0, -32.0)
	if err != nil {
		t.Fatal(err)
	}
	var s string
	if err := json.Unmarshal(res, &s); err != nil || s != `{"name":"Master","channel":0,"val":-32}` {
		t.Fatalf("result = %s (%v)", res, err)
	}
	calls := srv.Calls()
	if len(calls) != 1 || calls[0].Method != "Mixer.setPlaybackChVolDBJSON" {
		t.Fatalf("calls = %+v", calls)
	}
	got := []string{string(calls[0].Args[0]), string(calls[0].Args[1]), string(calls[0].Args[2])}
	if strings.Join(got, ",") != `"Master",0,-32` {
		t.Fatalf("args = %v", got)
	}
}

func TestCallWithNoArgsSendsEmptyArgsArray(t *testing.T) {
	srv := jrpctest.New(t, map[string]jrpctest.Method{"Mixer.getState": func(args []json.RawMessage) (any, error) {
		if args == nil {
			return nil, errors.New("args missing")
		}
		return len(args), nil
	}})
	c, err := jrpc.Dial(ctx(t), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	res, err := c.Call(ctx(t), "Mixer.getState")
	if err != nil {
		t.Fatal(err)
	}
	if string(res) != "0" {
		t.Fatalf("result = %s", res)
	}
}

func TestCallUnknownMethodFailsLocally(t *testing.T) {
	srv := jrpctest.New(t, map[string]jrpctest.Method{})
	c, err := jrpc.Dial(ctx(t), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = c.Call(ctx(t), "Mixer.getState")
	if !errors.Is(err, jrpc.ErrUnknownMethod) {
		t.Fatalf("err = %v, want ErrUnknownMethod", err)
	}
	if len(srv.Calls()) != 0 {
		t.Fatal("unknown method was sent to the server")
	}
}

func TestCallRemoteErrorIsTyped(t *testing.T) {
	srv := jrpctest.New(t, map[string]jrpctest.Method{"FilterManager.deleteFilter": func([]json.RawMessage) (any, error) {
		return nil, &jrpctest.Error{Code: -32000, Message: "nope"}
	}})
	c, err := jrpc.Dial(ctx(t), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = c.Call(ctx(t), "FilterManager.deleteFilter", "x")
	var re *jrpc.RemoteError
	if !errors.As(err, &re) || re.Code != -32000 || !strings.Contains(re.Message, "nope") {
		t.Fatalf("err = %#v", err)
	}
}

func TestCallTimesOutWithContext(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	srv := jrpctest.New(t, map[string]jrpctest.Method{"Mixer.getState": func([]json.RawMessage) (any, error) {
		<-block
		return nil, nil
	}})
	c, err := jrpc.Dial(ctx(t), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	short, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = c.Call(short, "Mixer.getState")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("timeout not honoured promptly")
	}
}

func TestPushesReachAdvertisedHandlers(t *testing.T) {
	srv := jrpctest.New(t, map[string]jrpctest.Method{})
	got := make(chan string, 1)
	handlers := map[string]jrpc.Handler{
		"MixerBase.clientSync": func(ctx context.Context, args []json.RawMessage) (any, error) {
			var s string
			_ = json.Unmarshal(args[0], &s)
			got <- s
			return "ok", nil
		},
	}
	c, err := jrpc.Dial(ctx(t), srv.URL, handlers)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	srv.WaitJoined(2 * time.Second)
	n, err := srv.Push(ctx(t), "MixerBase.clientSync", `{"name":"Master"}`)
	if err != nil || n != 1 {
		t.Fatalf("push n=%d err=%v", n, err)
	}
	select {
	case s := <-got:
		if s != `{"name":"Master"}` {
			t.Fatalf("payload = %q", s)
		}
	case <-time.After(time.Second):
		t.Fatal("handler not called")
	}
	// Not advertised → the server does not push it.
	if n, _ := srv.Push(ctx(t), "FilterManager.refreshProfile", "x.wav"); n != 0 {
		t.Fatalf("pushed to a non-advertised method")
	}
}

func TestDoneClosesWhenServerDrops(t *testing.T) {
	srv := jrpctest.New(t, map[string]jrpctest.Method{"Mixer.getState": echo})
	c, err := jrpc.Dial(ctx(t), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.WaitJoined(2 * time.Second)
	srv.DropClients()
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done not closed after server dropped the connection")
	}
	if _, err := c.Call(ctx(t), "Mixer.getState"); !errors.Is(err, jrpc.ErrClosed) {
		t.Fatalf("call after drop: %v", err)
	}
}

func TestConcurrentCallsAreMatchedByID(t *testing.T) {
	srv := jrpctest.New(t, map[string]jrpctest.Method{"Mixer.getElementState": func(args []json.RawMessage) (any, error) {
		var name string
		_ = json.Unmarshal(args[0], &name)
		if name == "slow" {
			time.Sleep(150 * time.Millisecond)
		}
		return name, nil
	}})
	c, err := jrpc.Dial(ctx(t), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	type r struct{ in, out string }
	ch := make(chan r, 2)
	for _, name := range []string{"slow", "fast"} {
		go func(name string) {
			res, err := c.Call(ctx(t), "Mixer.getElementState", name)
			var out string
			if err == nil {
				_ = json.Unmarshal(res, &out)
			}
			ch <- r{name, out}
		}(name)
	}
	for i := 0; i < 2; i++ {
		x := <-ch
		if x.in != x.out {
			t.Fatalf("call %q got %q", x.in, x.out)
		}
	}
}

func TestPushesAreHandledInOrder(t *testing.T) {
	srv := jrpctest.New(t, map[string]jrpctest.Method{})
	const n = 200
	got := make(chan int, n)
	handlers := map[string]jrpc.Handler{
		"MixerBase.clientSync": func(_ context.Context, args []json.RawMessage) (any, error) {
			var i int
			_ = json.Unmarshal(args[0], &i)
			got <- i
			return "ok", nil
		},
	}
	c, err := jrpc.Dial(ctx(t), srv.URL, handlers)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	srv.WaitJoined(2 * time.Second)
	for i := 0; i < n; i++ {
		srv.Notify(ctx(t), "MixerBase.clientSync", i)
	}
	for want := 0; want < n; want++ {
		select {
		case i := <-got:
			if i != want {
				t.Fatalf("push %d handled when %d was expected", i, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("push %d never handled", want)
		}
	}
}

// A call whose context expires during the write must fail alone: the WebSocket library closes the whole connection
// when a write's context ends, so the client must not hand the call's deadline to the write.
func TestExpiredCallDoesNotCloseTheConnection(t *testing.T) {
	srv := jrpctest.New(t, map[string]jrpctest.Method{"Mixer.getState": func([]json.RawMessage) (any, error) { return "ok", nil }})
	c, err := jrpc.Dial(ctx(t), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Call(expired, "Mixer.getState", strings.Repeat("x", 1<<20)); err == nil {
		t.Fatal("call with an expired context succeeded")
	}
	select {
	case <-c.Done():
		t.Fatalf("connection closed by one expired call: %v", c.Err())
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := c.Call(ctx(t), "Mixer.getState"); err != nil {
		t.Fatalf("next call failed: %v", err)
	}
}
