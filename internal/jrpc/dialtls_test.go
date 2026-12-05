package jrpc_test

import (
	"context"
	"testing"
	"time"

	"github.com/fim/odx/internal/jrpc"
	"github.com/fim/odx/internal/jrpc/jrpctest"
)

// The unit's measurement server (wss :9000) presents a self-signed certificate (CN buildroot.deqxbox). Plain Dial
// must refuse it; DialWith{InsecureTLS} accepts it, and only it.
func TestSelfSignedTLSIsRefusedUnlessAskedFor(t *testing.T) {
	srv := jrpctest.NewTLS(t, map[string]jrpctest.Method{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if c, err := jrpc.Dial(ctx, srv.URL, nil); err == nil {
		c.Close()
		t.Fatal("plain Dial accepted a self-signed certificate")
	}
	c, err := jrpc.DialWith(ctx, srv.URL, nil, jrpc.DialOptions{InsecureTLS: true})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}
