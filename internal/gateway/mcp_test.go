package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/mcpserver"
	"github.com/fim/odx/internal/origin"
	"github.com/fim/odx/internal/writes"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func startMCP(t *testing.T, mode mcpserver.Mode) *harness {
	t.Helper()
	return startWith(t, newFakeUnit(t), gateway.Config{MCP: func(api http.Handler) http.Handler {
		return mcpserver.Handler(api, mode, origin.New(nil), mcpserver.WithWrites(writes.All()))
	}})
}

// mcpClient connects an SDK client to the gateway's /mcp over Streamable HTTP, as Claude Code would.
func mcpClient(t *testing.T, h *harness) *mcp.ClientSession {
	t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).
		Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: h.http.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func toolText(t *testing.T, cs *mcp.ClientSession, name string, args any) (bool, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return res.IsError, sb.String()
}

func TestMCPEndToEnd(t *testing.T) {
	h := startMCP(t, mcpserver.Full)
	cs := mcpClient(t, h)
	if cs.InitializeResult().ServerInfo.Name != "odx" {
		t.Fatalf("server info = %+v", cs.InitializeResult().ServerInfo)
	}
	found := false
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		found = found || tool.Name == "odx_volume_set"
	}
	if !found {
		t.Fatal("tools/list has no odx_volume_set")
	}
	// A read.
	if isErr, text := toolText(t, cs, "odx_state", map[string]any{}); isErr || !strings.Contains(text, `"volumeDb":-32.5`) || !strings.Contains(text, `"maxVolumeDb":-10`) {
		t.Fatalf("state: %v %s", isErr, text)
	}
	// A write within the ceiling reaches the fake unit.
	if isErr, text := toolText(t, cs, "odx_volume_set", map[string]any{"db": -30}); isErr || text != `{"volumeDb":-30}` {
		t.Fatalf("volume -30: %v %s", isErr, text)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.VolumeDB == -30 })
	// A write above the ceiling is refused by the gateway's own check and never sent.
	isErr, text := toolText(t, cs, "odx_volume_set", map[string]any{"db": -5})
	if !isErr || !strings.Contains(text, "422") || !strings.Contains(text, "ceiling") {
		t.Fatalf("volume -5: %v %s", isErr, text)
	}
	if got := h.unit.calls("Mixer.setPlaybackChVolDBJSON"); strings.Join(got, " ") != `["Master",0,-30]` {
		t.Fatalf("volume calls on the unit = %v", got)
	}
	// Profile checks apply too: an unknown profile is refused before the unit.
	if isErr, text := toolText(t, cs, "odx_profile_delete", map[string]any{"name": "nope"}); !isErr || !strings.Contains(text, "404") {
		t.Fatalf("delete unknown profile: %v %s", isErr, text)
	}
}

func TestMCPReadModeCannotWrite(t *testing.T) {
	h := startMCP(t, mcpserver.Read)
	cs := mcpClient(t, h)
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		if !tool.Annotations.ReadOnlyHint {
			t.Errorf("read mode lists %s", tool.Name)
		}
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "odx_volume_set", Arguments: map[string]any{"db": -30}})
	if err == nil && !res.IsError {
		t.Fatal("odx_volume_set ran in read mode")
	}
	if n := len(h.unit.calls("Mixer.setPlaybackChVolDBJSON")); n != 0 {
		t.Fatalf("%d volume writes reached the unit", n)
	}
}

func TestMCPEndpointOriginAndWriteGuard(t *testing.T) {
	h := startMCP(t, mcpserver.Full)
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	hdr := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
	if code, _ := h.doWith("POST", "/mcp", init, hdr); code != 200 {
		t.Fatalf("no Origin: %d", code)
	}
	hdr["Origin"] = h.http.URL
	if code, _ := h.doWith("POST", "/mcp", init, hdr); code != 200 {
		t.Fatalf("same origin: %d", code)
	}
	hdr["Origin"] = "https://evil.example"
	if code, _ := h.doWith("POST", "/mcp", init, hdr); code != http.StatusForbidden {
		t.Fatalf("foreign origin: %d", code)
	}
	// The JSON write guard is for /api; it must not stand in the way of the transport's own methods.
	if code, _ := h.doWith("DELETE", "/mcp", "", map[string]string{}); code == http.StatusUnsupportedMediaType {
		t.Fatal("DELETE /mcp hit the /api write guard")
	}
	// /api keeps its guard.
	if code, _ := h.doWith("POST", "/api/source", `{"source":"aes"}`, map[string]string{"Content-Type": "application/json", "Origin": "https://evil.example"}); code != http.StatusForbidden {
		t.Fatalf("cross-origin /api write: %d", code)
	}
}

func TestMCPOffServesNothing(t *testing.T) {
	h := start(t)
	if code, _ := h.do("POST", "/mcp", `{}`); code != http.StatusNotFound {
		t.Fatalf("/mcp with MCP off: %d", code)
	}
}

// Every analysis and design tool's parameters must be ones the real handlers accept: run each against an imported
// impulse through the gateway, not a stub.
func TestMCPAnalysisToolsAgainstTheRealHandlers(t *testing.T) {
	h := startMCP(t, mcpserver.Full)
	cs := mcpClient(t, h)
	ir := make([]float64, 24000) // 500 ms at 48 kHz: a direct sound, a reflection and a decaying tail
	ir[480] = 0.5
	ir[480+4*48] = 0.1
	seed := uint32(1)
	for i := 600; i < len(ir); i++ {
		seed = seed*1664525 + 1013904223
		ir[i] += (float64(seed)/float64(1<<32) - 0.5) * 0.02 * math.Exp(-float64(i-600)/4800)
	}
	isErr, text := toolText(t, cs, "odx_import_measurement", map[string]any{"name": "seat L", "channel": -1, "wavBase64": b64(floatWAV(48000, ir))})
	if isErr {
		t.Fatalf("import: %s", text)
	}
	var m struct{ ID string }
	if err := json.Unmarshal([]byte(text), &m); err != nil || m.ID == "" {
		t.Fatalf("import result %s (%v)", text, err)
	}
	// A second position, a little louder, and a group of the two (groups are made in the UI or the CLI).
	ir2 := make([]float64, len(ir))
	for i, v := range ir {
		ir2[i] = v * 1.2
	}
	isErr, text = toolText(t, cs, "odx_import_measurement", map[string]any{"name": "seat L 2", "channel": -1, "wavBase64": b64(floatWAV(48000, ir2))})
	var m2 struct{ ID string }
	if err := json.Unmarshal([]byte(text), &m2); isErr || err != nil {
		t.Fatalf("import 2: %s", text)
	}
	if code, out := h.do("PUT", "/api/measure-groups/seat", `{"left":["`+m.ID+`","`+m2.ID+`"]}`); code != 200 {
		t.Fatalf("group: %d %v", code, out)
	}
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"odx_measure_list", map[string]any{}, `"seat L"`},
		{"odx_measure_groups_list", map[string]any{}, `"seat"`},
		{"odx_measure_group_average", map[string]any{"name": "seat", "method": "db", "centreWeight": 2, "lo": 20, "hi": 2000}, `"std"`},
		{"odx_roomeq_preview", map[string]any{"group": "seat", "average": map[string]any{"method": "power", "normalize": "band"}}, `"sides"`},
		{"odx_measure_show", map[string]any{"id": m.ID, "impulseSamples": 10, "gateMs": 3}, `"impulse"`},
		{"odx_analysis_response", map[string]any{"id": m.ID, "fullRecord": true, "smooth": 0.167}, `"freqs"`},
		{"odx_analysis_response", map[string]any{"id": m.ID, "gateMs": 3.5, "lo": 200, "hi": 20000}, `"freqs"`},
		{"odx_analysis_detail", map[string]any{"id": m.ID}, `"groupDelayMs"`},
		{"odx_analysis_waterfall", map[string]any{"id": m.ID, "preset": "room"}, `"times"`},
		{"odx_analysis_spectrogram", map[string]any{"id": m.ID, "preset": "speaker"}, `"times"`},
		{"odx_analysis_decay", map[string]any{"id": m.ID, "fraction": 3}, `"bands"`},
		{"odx_analysis_decay", map[string]any{"id": m.ID, "eq": "unit"}, `"after"`},
		{"odx_roomeq_preview", map[string]any{"left": m.ID}, `"sides"`},
		{"odx_roomeq_preview", map[string]any{"left": m.ID, "kneeHz": 80, "tiltDbPerOct": -0.5, "bands": []any{map[string]any{"Fc": 40, "dB": -3, "Q": 4}}}, `"sides"`},
		{"odx_peq_limits", map[string]any{}, `"qMax":30`},
		{"odx_correct_preview", map[string]any{"left": m.ID, "gateMs": 3.5}, `"sides"`},
	} {
		isErr, text := toolText(t, cs, c.tool, c.args)
		if isErr || !strings.Contains(text, c.want) {
			t.Errorf("%s %v: error %v, %.300s", c.tool, c.args, isErr, text)
		}
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "odx_measure_export", Arguments: map[string]any{"id": m.ID, "inline": true}})
	if err != nil || res.IsError {
		t.Fatalf("export: %v %+v", err, res)
	}
	if emb, ok := res.Content[0].(*mcp.EmbeddedResource); !ok || !bytes.HasPrefix(emb.Resource.Blob, []byte("RIFF")) {
		t.Fatalf("export content %#v", res.Content[0])
	}
	if isErr, text := toolText(t, cs, "odx_measure_delete", map[string]any{"id": m.ID}); isErr {
		t.Fatalf("delete: %s", text)
	}
}

// A blind comparison started over MCP hides what plays from the MCP state tools as from the page, until it ends.
func TestMCPBlindComparisonIsMaskedInTheStateTools(t *testing.T) {
	h := startCompareWith(t, gateway.Config{MCP: func(api http.Handler) http.Handler {
		return mcpserver.Handler(api, mcpserver.Full, origin.New(nil), mcpserver.WithWrites(writes.All()))
	}})
	cs := mcpClient(t, h)
	isErr, text := toolText(t, cs, "odx_compare_create", map[string]any{"mode": "abx", "trials": 5,
		"contenders": []any{map[string]any{"profile": "flat", "eq": "bass"}, map[string]any{"profile": "loud", "eq": "bass"}}})
	if isErr {
		t.Fatalf("create: %s", text)
	}
	var created struct{ ID string }
	if err := json.Unmarshal([]byte(text), &created); err != nil {
		t.Fatal(err)
	}
	if isErr, text := toolText(t, cs, "odx_compare_select", map[string]any{"id": created.ID, "label": "X"}); isErr || strings.Contains(text, "masterDb") {
		t.Fatalf("select X: %v %s", isErr, text)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == "flat" || s.Profile == "loud" })
	for _, tool := range []string{"odx_state", "odx_profile_list", "odx_eq_get"} {
		isErr, text := toolText(t, cs, tool, map[string]any{})
		var out map[string]any
		if err := json.Unmarshal([]byte(text), &out); isErr || err != nil {
			t.Fatalf("%s: %v %s", tool, err, text)
		}
		if out["blind"] != true {
			t.Errorf("%s does not say blind: %s", tool, text)
		}
		for _, k := range []string{"profile", "active"} {
			if v, ok := out[k]; ok && v != "" {
				t.Errorf("%s shows %s = %v during the test", tool, k, v)
			}
		}
		for _, k := range []string{"peq", "bands"} {
			if v, ok := out[k]; ok && len(v.([]any)) != 0 {
				t.Errorf("%s shows the EQ during the test: %v", tool, v)
			}
		}
	}
	if isErr, text := toolText(t, cs, "odx_compare_show", map[string]any{"id": created.ID}); isErr || strings.Contains(text, `"log"`) {
		t.Fatalf("show: %v %s", isErr, text)
	}
	if isErr, text := toolText(t, cs, "odx_compare_end", map[string]any{"id": created.ID}); isErr || !strings.Contains(text, `"pValue"`) {
		t.Fatalf("end: %v %s", isErr, text)
	}
	if _, text := toolText(t, cs, "odx_state", map[string]any{}); !strings.Contains(text, `"blind":false`) || !strings.Contains(text, `"profile":"`+h.gw.Snapshot().Profile+`"`) {
		t.Fatalf("after the end: %s", text)
	}
}
