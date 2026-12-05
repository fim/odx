package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/origin"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// startStdioMCP runs `odx mcp` with args against gw, wired to an SDK client over pipes as Claude Desktop would
// run it, and returns the client session and the command's exit code.
func startStdioMCP(t *testing.T, gw string, args ...string) (*mcp.ClientSession, <-chan int, *bytes.Buffer) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var errb bytes.Buffer
	exit := make(chan int, 1)
	go func() {
		code := mcpStdio(args, gw, inR, outW, &errb)
		outW.Close()
		exit <- code
	}()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).
		Connect(context.Background(), &mcp.IOTransport{Reader: outR, Writer: inW}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	return cs, exit, &errb
}

func TestMCPStdioProxiesToTheGateway(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"POST /api/volume": `{"volumeDb":-30}`, "GET /api/info": `{"writes":["level"]}`})
	cs, exit, _ := startStdioMCP(t, gw.URL, "--mcp", "full")
	names := map[string]bool{}
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names[tool.Name] = true
	}
	if !names["odx_state"] || !names["odx_volume_set"] {
		t.Fatalf("tools = %v", names)
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "odx_state", Arguments: map[string]any{}})
	if err != nil || res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, `"volumeDb":-32.5`) {
		t.Fatalf("state: %v %+v", err, res)
	}
	res, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "odx_volume_set", Arguments: map[string]any{"db": -30}})
	if err != nil || res.IsError {
		t.Fatalf("volume: %v %+v", err, res)
	}
	last := (*got)[len(*got)-1]
	if last.method != "POST" || last.path != "/api/volume" || last.body != `{"db":-30}` || last.contentType != "application/json" {
		t.Fatalf("request = %+v", last)
	}
	cs.Close()
	select {
	case code := <-exit:
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("odx mcp did not exit when the client closed stdin")
	}
}

func TestMCPStdioReadMode(t *testing.T) {
	gw, _ := fakeGateway(t, nil)
	cs, _, _ := startStdioMCP(t, gw.URL, "--mcp", "read")
	defer cs.Close()
	n := 0
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		n++
		if !tool.Annotations.ReadOnlyHint {
			t.Errorf("read mode lists %s", tool.Name)
		}
	}
	if n == 0 {
		t.Fatal("no tools in read mode")
	}
}

func TestAllowedHostsAreTheMDNSNamePlusExtras(t *testing.T) {
	h, err := os.Hostname()
	if err != nil {
		t.Skip(err)
	}
	got := allowedHosts([]string{"Studio.lan"})
	if !slices.Contains(got, origin.MDNSName(h)) || !slices.Contains(got, "studio.lan") {
		t.Fatalf("allowed hosts = %v (host name %q)", got, h)
	}
}

func TestMCPFlagIsChecked(t *testing.T) {
	var out, errb bytes.Buffer
	if code := mcpStdio([]string{"--mcp", "off"}, "http://127.0.0.1:1", strings.NewReader(""), &out, &errb); code != 2 {
		t.Errorf("odx mcp --mcp off: exit %d", code)
	}
	errb.Reset()
	if code := run(append([]string{"serve", "--mcp", "rw"}, offline...), &out, &errb); code != 2 || !strings.Contains(errb.String(), "--mcp") {
		t.Errorf("serve --mcp rw: exit %d, stderr %q", code, errb.String())
	}
}
