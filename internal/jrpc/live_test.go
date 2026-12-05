//go:build live

package jrpc_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/fim/odx/internal/jrpc"
)

// Read-only check against the real unit: ODX_RPC_URL=ws://127.0.0.1:19001 go test -tags live ./internal/jrpc/
func TestLiveGetState(t *testing.T) {
	url := os.Getenv("ODX_RPC_URL")
	if url == "" {
		t.Skip("ODX_RPC_URL not set")
	}
	c, err := jrpc.Dial(ctx(t), url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	res, err := c.Call(ctx(t), "Mixer.getState")
	if err != nil {
		t.Fatal(err)
	}
	var s string
	if err := json.Unmarshal(res, &s); err != nil {
		t.Fatal(err)
	}
	var elems []map[string]any
	if err := json.Unmarshal([]byte(s), &elems); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d mixer elements; first %v", len(elems), elems[0]["name"])
}
