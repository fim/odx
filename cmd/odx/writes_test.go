package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/writes"
)

func TestServeTakesWritesAndDefaultsToNone(t *testing.T) {
	var errb bytes.Buffer
	if code := serve([]string{"--help"}, &errb); code != 2 {
		t.Fatalf("--help: exit %d", code)
	}
	help := errb.String()
	for _, want := range []string{"-writes", "ODX_WRITES", `(default "none")`, "level,stream,tone,profile,measure"} {
		if !strings.Contains(help, want) {
			t.Errorf("serve --help lacks %q", want)
		}
	}
	if !strings.Contains(help, "-mcp") || !regexpDefault(help, "mcp", "read") {
		t.Errorf("serve --help: --mcp's default is not read")
	}
}

// regexpDefault reports whether the flag's help in usage ends with (default "want").
func regexpDefault(usage, flag, want string) bool {
	i := strings.Index(usage, "  -"+flag+" ")
	if i < 0 {
		return false
	}
	rest := usage[i+3:]
	if j := strings.Index(rest, "\n  -"); j >= 0 {
		rest = rest[:j]
	}
	return strings.Contains(rest, `(default "`+want+`")`)
}

func TestServeRefusesAnUnknownWritesClass(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(append([]string{"serve", "--writes", "volume"}, offline...), &out, &errb); code != 2 || !strings.Contains(errb.String(), "--writes") {
		t.Errorf("serve --writes volume: exit %d, stderr %q", code, errb.String())
	}
	errb.Reset()
	t.Setenv("ODX_WRITES", "everything")
	if code := run(append([]string{"serve"}, offline...), &out, &errb); code != 2 || !strings.Contains(errb.String(), "ODX_WRITES") {
		t.Errorf("ODX_WRITES=everything: exit %d, stderr %q", code, errb.String())
	}
}

func TestServeWritesFromFlagAndEnv(t *testing.T) {
	for _, c := range []struct {
		flag  string
		given bool
		env   string
		want  writes.Set
	}{
		{"", false, "", 0},
		{"level,tone", true, "", writes.Only(writes.Level, writes.Tone)},
		{"", false, "all", writes.All()},
		{"none", true, "all", 0}, // the flag wins
	} {
		got, err := serveWrites(c.flag, c.given, c.env)
		if err != nil || got != c.want {
			t.Errorf("serveWrites(%q, %v, %q) = %s, %v; want %s", c.flag, c.given, c.env, got, err, c.want)
		}
	}
	// A flag given empty is a mistake, not "use the environment": it is refused.
	if _, err := serveWrites("", true, "all"); err == nil {
		t.Error(`--writes "" with ODX_WRITES=all accepted`)
	}
	var out, errb bytes.Buffer
	t.Setenv("ODX_WRITES", "all")
	if code := run(append([]string{"serve", "--writes", ""}, offline...), &out, &errb); code != 2 || !strings.Contains(errb.String(), "--writes") {
		t.Errorf(`serve --writes "": exit %d, stderr %q`, code, errb.String())
	}
}

// readOnlyGateway is a real gateway that allows no writes, with no unit (it never connects).
func readOnlyGateway(t *testing.T) *httptest.Server {
	t.Helper()
	gw := gateway.New(gateway.Config{RPCURL: "ws://127.0.0.1:1", Limits: unit.Limits{MaxVolumeDB: -10}, Backoff: time.Hour,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { gw.Run(ctx); close(done) }()
	srv := httptest.NewServer(gw.Handler())
	t.Cleanup(func() { srv.Close(); cancel(); <-done })
	return srv
}

// The CLI's writes against a read-only gateway say what is off and how to allow it, in one line.
func TestCLIWritesOnAReadOnlyGatewaySayWhy(t *testing.T) {
	srv := readOnlyGateway(t)
	for _, c := range []struct {
		args  []string
		class writes.Class
	}{
		{[]string{"vol", "-30"}, writes.Level},
		{[]string{"mute", "on"}, writes.Level},
		{[]string{"setup", "on"}, writes.Measure},
		{[]string{"undo"}, writes.Tone},
		{[]string{"stream", "pause"}, writes.Stream},
	} {
		code, out, errs := runCLI(t, srv.URL, c.args...)
		want := "odx: " + writes.Refusal(c.class) + "\n"
		if code != 1 || errs != want {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want %q", c.args, code, out, errs, want)
		}
	}
}

func TestStatusSaysWhatTheGatewayMayWrite(t *testing.T) {
	srv := readOnlyGateway(t)
	_, out, _ := runCLI(t, srv.URL, "status")
	if !strings.Contains(out, "writes   none (read-only)") {
		t.Errorf("status of a read-only gateway:\n%s", out)
	}
	gw, _ := fakeGateway(t, map[string]string{"GET /api/state": strings.Replace(stateJSON, `"connected":true,`, `"connected":true,"writes":["level","tone"],`, 1)})
	_, out, _ = runCLI(t, gw.URL, "status")
	if !strings.Contains(out, "writes   level,tone") {
		t.Errorf("status of a gateway allowing level and tone:\n%s", out)
	}
	old, _ := fakeGateway(t, nil) // a gateway from before write classes says nothing about them
	if _, out, _ = runCLI(t, old.URL, "status"); strings.Contains(out, "writes") {
		t.Errorf("status of an older gateway:\n%s", out)
	}
}

// stdioTools lists the tools `odx mcp` offers with args against gw.
func stdioTools(t *testing.T, gw string, args ...string) map[string]bool {
	t.Helper()
	cs, _, _ := startStdioMCP(t, gw, args...)
	defer cs.Close()
	names := map[string]bool{}
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names[tool.Name] = true
	}
	return names
}

// odx mcp offers read tools unless asked for more, and with full only the write tools of the classes the gateway
// allows, as the gateway's own /mcp does.
func TestMCPStdioOffersWriteToolsTheGatewayAllows(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"GET /api/info": `{"writes":["level"]}`})
	if names := stdioTools(t, gw.URL); names["odx_volume_set"] || names["odx_note_add"] || !names["odx_state"] {
		t.Errorf("default mode offers %v", names)
	}
	names := stdioTools(t, gw.URL, "--mcp", "full")
	if !names["odx_volume_set"] || !names["odx_note_add"] || names["odx_trim_set"] || names["odx_setup_mode"] {
		t.Errorf("full against a gateway allowing level offers %v", names)
	}
	// A gateway that does not say (one from before the classes, or unreachable) is taken to allow none.
	old, _ := fakeGateway(t, nil)
	if names := stdioTools(t, old.URL, "--mcp", "full"); names["odx_volume_set"] || !names["odx_note_add"] {
		t.Errorf("full against a gateway that does not say offers %v", names)
	}
}
