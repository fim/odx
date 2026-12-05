package mcpserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fim/odx/internal/average"
	"github.com/fim/odx/internal/compare"
	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/mcpserver"
	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/origin"
	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/sweep"
	"github.com/fim/odx/internal/validate"
	"github.com/fim/odx/internal/writes"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stub is a stand-in for the gateway's HTTP API: it records requests and answers from a table.
type stub struct {
	mu   sync.Mutex
	reqs []string // "METHOD /path?query body"
	srv  *httptest.Server
	// answers maps "METHOD /path" to a status and body; anything else answers {}.
	answers map[string]struct {
		code int
		body string
	}
}

func newStub(t *testing.T) *stub {
	s := &stub{answers: map[string]struct {
		code int
		body string
	}{}}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *stub) answer(key string, code int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[key] = struct {
		code int
		body string
	}{code, body}
}

func (s *stub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	if r.Method != http.MethodGet && r.Header.Get("Content-Type") != "application/json" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	s.mu.Lock()
	line := r.Method + " " + r.URL.RequestURI()
	if len(b) > 0 {
		line += " " + strings.TrimSpace(string(b))
	}
	s.reqs = append(s.reqs, line)
	a, ok := s.answers[r.Method+" "+r.URL.Path]
	s.mu.Unlock()
	if !ok {
		a.code, a.body = 200, "{}"
	}
	if strings.HasPrefix(a.body, "event:") {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		io.WriteString(w, a.body)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.code)
	io.WriteString(w, a.body)
}

func (s *stub) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reqs)
}

// connect runs the MCP server for mode over the stub, for a gateway that allows every class of write, and returns a
// connected client session.
func connect(t *testing.T, st *stub, mode mcpserver.Mode) *mcp.ClientSession {
	t.Helper()
	return connectWith(t, st, mode, mcpserver.WithWrites(writes.All()))
}

// connectWith is connect with the server's options given: which classes of writes the gateway allows, or none.
func connectWith(t *testing.T, st *stub, mode mcpserver.Mode, opts ...mcpserver.Option) *mcp.ClientSession {
	t.Helper()
	srv := mcpserver.New(st.srv.Client(), st.srv.URL, mode, opts...)
	ct, sst := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), sst, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func listTools(t *testing.T, cs *mcp.ClientSession) map[string]*mcp.Tool {
	t.Helper()
	out := map[string]*mcp.Tool{}
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		out[tool.Name] = tool
	}
	return out
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args any) (*mcp.CallToolResult, string) {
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
	return res, sb.String()
}

// The tools docs/MCP.md lists, by area. A rename or a dropped tool fails here.
var wantTools = []string{
	"odx_state", "odx_unit_status", "odx_meters_snapshot",
	"odx_volume_set", "odx_volume_step", "odx_mute_set", "odx_source_set", "odx_setup_mode",
	"odx_profile_list", "odx_profile_use", "odx_profile_bypass", "odx_profile_rename", "odx_profile_duplicate",
	"odx_profile_delete", "odx_profile_export", "odx_profile_import",
	"odx_eq_get", "odx_eq_set", "odx_eq_clear", "odx_eq_sets_list", "odx_eq_sets_save", "odx_eq_sets_use",
	"odx_eq_sets_forget", "odx_eq_off", "odx_eq_on", "odx_peq_limits", "odx_undo",
	"odx_trim_set", "odx_polarity_set", "odx_delay_set",
	"odx_measure_list", "odx_measure_show", "odx_measure_sweep", "odx_measure_stop", "odx_measure_delete", "odx_measure_export",
	"odx_measure_groups_list", "odx_measure_group_average", "odx_measurements_find", "odx_validate_report",
	"odx_analysis_response", "odx_analysis_detail", "odx_analysis_waterfall", "odx_analysis_spectrogram", "odx_analysis_decay",
	"odx_roomeq_preview", "odx_roomeq_apply", "odx_correct_preview", "odx_correct_install",
	"odx_import_eq_text", "odx_import_fir", "odx_import_measurement",
	"odx_sweep_info", "odx_measure_recording", "odx_measure_distortion",
	"odx_mic_cal_list", "odx_mic_cal_add", "odx_mic_cal_remove",
	"odx_stream_status", "odx_stream_control", "odx_diag_list", "odx_diag_read",
	"odx_compare_list", "odx_compare_show", "odx_compare_create", "odx_compare_select", "odx_compare_trim",
	"odx_compare_rate", "odx_compare_abx_start", "odx_compare_answer", "odx_compare_end", "odx_compare_abandon",
	"odx_measure_auto", "odx_validate_now", "odx_play", "odx_play_stop", "odx_play_status", "odx_music_list",
	"odx_capture_devices", "odx_capture_test", "odx_live_start", "odx_live_status", "odx_live_stop",
	"odx_prefs_get", "odx_favourite_set", "odx_note_add", "odx_note_edit", "odx_note_delete",
	"odx_notes_orphans_clear", "odx_notes_orphan_restore", "odx_source_rename", "odx_eq_sets_rename",
	"odx_measure_rename", "odx_measure_archive", "odx_measure_group_rename",
}

// Tools that overwrite EQ, install or remove profiles, or delete data must say so.
var wantDestructive = []string{
	"odx_profile_rename", "odx_profile_delete", "odx_profile_import", "odx_eq_set", "odx_eq_clear",
	"odx_eq_sets_use", "odx_eq_off", "odx_roomeq_apply", "odx_correct_install", "odx_import_eq_text",
	"odx_import_fir", "odx_measure_delete", "odx_mic_cal_remove",
	"odx_compare_select", "odx_compare_abandon", "odx_undo",
	"odx_note_edit", "odx_note_delete", "odx_notes_orphans_clear", "odx_eq_sets_rename", "odx_measure_group_rename",
}

// Tools that only read, whatever they are called with.
var wantReadOnly = []string{
	"odx_state", "odx_unit_status", "odx_meters_snapshot", "odx_profile_list", "odx_profile_export", "odx_eq_get",
	"odx_eq_sets_list", "odx_peq_limits", "odx_measure_list", "odx_measure_show", "odx_measure_export", "odx_analysis_response",
	"odx_analysis_detail", "odx_analysis_waterfall", "odx_analysis_spectrogram", "odx_analysis_decay",
	"odx_roomeq_preview", "odx_correct_preview", "odx_stream_status", "odx_diag_list", "odx_diag_read",
	"odx_sweep_info", "odx_measure_distortion", "odx_mic_cal_list",
	"odx_measure_groups_list", "odx_measure_group_average", "odx_measurements_find", "odx_validate_report",
	"odx_compare_list", "odx_compare_show", "odx_prefs_get",
	"odx_play_status", "odx_music_list", "odx_capture_devices", "odx_capture_test", "odx_live_status",
}

func TestEveryToolHasASchemaAndAnnotations(t *testing.T) {
	tools := listTools(t, connect(t, newStub(t), mcpserver.Full))
	for _, name := range wantTools {
		if tools[name] == nil {
			t.Errorf("missing tool %s", name)
		}
	}
	if len(tools) != len(wantTools) {
		t.Errorf("%d tools, want %d", len(tools), len(wantTools))
	}
	for name, tool := range tools {
		if !strings.HasPrefix(name, "odx_") {
			t.Errorf("%s: not in the odx_ namespace", name)
		}
		if len(tool.Description) < 40 || tool.Title == "" {
			t.Errorf("%s: description %q / title %q too thin for an AI caller", name, tool.Description, tool.Title)
		}
		a := tool.Annotations
		if a == nil {
			t.Errorf("%s: no annotations", name)
			continue
		}
		if a.Title == "" || a.OpenWorldHint == nil || *a.OpenWorldHint {
			t.Errorf("%s: annotations %+v", name, a)
		}
		if !a.ReadOnlyHint && a.DestructiveHint == nil {
			t.Errorf("%s: a write tool must state destructiveHint", name)
		}
		schema, _ := tool.InputSchema.(map[string]any)
		if schema["type"] != "object" {
			t.Errorf("%s: input schema %v", name, tool.InputSchema)
			continue
		}
		propsOf, _ := schema["properties"].(map[string]any)
		for p, ps := range propsOf {
			m, _ := ps.(map[string]any)
			if d, _ := m["description"].(string); len(d) < 8 {
				t.Errorf("%s.%s: no description", name, p)
			}
			if typ, ok := m["type"].([]any); ok && slices.Contains(typ, "null") {
				t.Errorf("%s.%s: null type left in the schema", name, p)
			}
		}
	}
	for _, name := range wantDestructive {
		if a := tools[name].Annotations; a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
			t.Errorf("%s: want destructiveHint, got %+v", name, a)
		}
	}
	for _, name := range wantReadOnly {
		if !tools[name].Annotations.ReadOnlyHint {
			t.Errorf("%s: want readOnlyHint", name)
		}
	}
	for name, tool := range tools {
		if tool.Annotations.ReadOnlyHint != slices.Contains(wantReadOnly, name) {
			t.Errorf("%s: readOnlyHint %v is not what the test lists", name, tool.Annotations.ReadOnlyHint)
		}
	}
}

func TestReadModeExposesNoWriteTool(t *testing.T) {
	cs := connect(t, newStub(t), mcpserver.Read)
	tools := listTools(t, cs)
	var names []string
	for name, tool := range tools {
		names = append(names, name)
		if !tool.Annotations.ReadOnlyHint {
			t.Errorf("read mode offers write tool %s", name)
		}
	}
	slices.Sort(names)
	want := slices.Sorted(slices.Values(wantReadOnly))
	if !slices.Equal(names, want) {
		t.Errorf("read mode tools = %v, want %v", names, want)
	}
	// A write tool is not merely hidden: calling it fails.
	if res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "odx_volume_set", Arguments: map[string]any{"db": -30}}); err == nil && !res.IsError {
		t.Fatal("odx_volume_set ran in read mode")
	}
}

func TestToolsCallTheGatewayAPI(t *testing.T) {
	st := newStub(t)
	st.answer("POST /api/volume", 200, `{"volumeDb":-30}`)
	cs := connect(t, st, mcpserver.Full)
	res, text := callTool(t, cs, "odx_volume_set", map[string]any{"db": -30})
	if res.IsError || text != `{"volumeDb":-30}` {
		t.Fatalf("volume: %v %s", res.IsError, text)
	}
	callTool(t, cs, "odx_trim_set", map[string]any{"channel": 2, "db": -1.5})
	callTool(t, cs, "odx_polarity_set", map[string]any{"channel": 3, "inverted": true})
	callTool(t, cs, "odx_eq_sets_use", map[string]any{"name": "warm room"})
	callTool(t, cs, "odx_measure_delete", map[string]any{"id": "m1"})
	callTool(t, cs, "odx_eq_set", map[string]any{"bands": []any{}})
	callTool(t, cs, "odx_stream_control", map[string]any{"command": "next"})
	callTool(t, cs, "odx_profile_bypass", map[string]any{"on": true})
	want := []string{
		`POST /api/volume {"db":-30}`,
		`POST /api/trim {"channel":2,"db":-1.5}`,
		`POST /api/trim {"channel":3,"inverted":true}`,
		`POST /api/peq/sets/warm%20room/apply {}`,
		`DELETE /api/measure/m1 {}`,
		`PUT /api/peq {"bands":[]}`,
		`POST /api/stream/next {}`,
		`POST /api/profile/bypass {"on":true}`, // the gateway resolves the active profile itself: no read first
	}
	if got := st.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestAGatewayRefusalIsAnErrorResultWithTheReason(t *testing.T) {
	st := newStub(t)
	st.answer("POST /api/volume", 422, `{"error":"unit: -5.0 dB is above the ceiling of -10.0 dB"}`)
	res, text := callTool(t, connect(t, st, mcpserver.Full), "odx_volume_set", map[string]any{"db": -5})
	if !res.IsError || !strings.Contains(text, "422") || !strings.Contains(text, "ceiling") {
		t.Fatalf("got %v %q", res.IsError, text)
	}
}

func TestSchemaRangesAreEnforcedBeforeTheGateway(t *testing.T) {
	st := newStub(t)
	cs := connect(t, st, mcpserver.Full)
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"odx_trim_set", map[string]any{"channel": 9, "db": 0}},
		{"odx_delay_set", map[string]any{"channel": 1, "samples": 50000}},
		{"odx_measure_sweep", map[string]any{"channel": 6, "levelDb": -40}},
		{"odx_stream_control", map[string]any{"command": "reboot"}},
		{"odx_volume_set", map[string]any{}},
	} {
		if res, _ := callTool(t, cs, c.tool, c.args); !res.IsError {
			t.Errorf("%s %v accepted", c.tool, c.args)
		}
	}
	if got := st.requests(); len(got) != 0 {
		t.Fatalf("invalid calls reached the gateway: %v", got)
	}
}

func TestAnalysisAsksForFewPointsAndRounds(t *testing.T) {
	st := newStub(t)
	freqs, db := make([]float64, 96), make([]float64, 96)
	for i := range freqs {
		freqs[i], db[i] = 20+float64(i)*207.6143, -3.14159265
	}
	b, _ := json.Marshal(map[string]any{"id": "m1", "freqs": freqs, "db": db, "gateMs": 5.123456})
	st.answer("GET /api/measure/m1/response", 200, string(b))
	_, text := callTool(t, connect(t, st, mcpserver.Full), "odx_analysis_response", map[string]any{"id": "m1", "fullRecord": true, "eq": "unit"})
	var out struct {
		Freqs  []float64
		DB     []float64
		GateMs float64
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Freqs) != 96 || len(out.DB) != 96 || out.Freqs[0] != 20 || out.Freqs[95] != 19740 {
		t.Fatalf("thinned to %d/%d, ends %v..%v", len(out.Freqs), len(out.DB), out.Freqs[0], out.Freqs[len(out.Freqs)-1])
	}
	if out.DB[0] != -3.142 || out.GateMs != 5.123 {
		t.Fatalf("not rounded: %v %v", out.DB[0], out.GateMs)
	}
	reqs := st.requests()
	if len(reqs) != 1 || !strings.Contains(reqs[0], "gate=max") || !strings.Contains(reqs[0], "points=96") || !strings.Contains(reqs[0], "eq=unit") {
		t.Fatalf("request = %v", reqs)
	}
}

// A schema bound that disagrees with the validator behind it either hides a legal value from the model or invites
// one the gateway refuses. Each bound is probed against the enforcing package: legal at the bound, refused beyond.
func TestSchemaBoundsMatchTheValidators(t *testing.T) {
	tools := listTools(t, connect(t, newStub(t), mcpserver.Full))
	corr := func(set func(*correct.Params, float64)) func(float64) error {
		return func(v float64) error {
			p := correct.Params{GateMs: 5, MaxHz: 20000, BoostDB: 3, CutDB: 20}
			set(&p, v)
			return p.Validate()
		}
	}
	room := func(set func(*roomeq.Params, float64)) func(float64) error {
		return func(v float64) error {
			p := roomeq.Defaults()
			set(&p, v)
			return p.Validate()
		}
	}
	type probe struct {
		prop  string
		step  float64 // the smallest step past a bound
		check func(float64) error
	}
	correction := []probe{
		{"boostDb", 0.01, corr(func(p *correct.Params, v float64) { p.BoostDB = v })},
		{"cutDb", 0.01, corr(func(p *correct.Params, v float64) { p.CutDB = v })},
		{"smoothOctaves", 0.001, corr(func(p *correct.Params, v float64) { p.SmoothOctaves = v })},
	}
	centre := func(v float64) error { return average.ValidCentreWeight(v) }
	roomEQ := []probe{
		{"maxCutDb", 0.01, room(func(p *roomeq.Params, v float64) { p.MaxCutDB = v })},
		{"maxBands", 1, room(func(p *roomeq.Params, v float64) { p.MaxBands = int(v) })},
		{"roomGainDb", 0.01, room(func(p *roomeq.Params, v float64) { p.RoomGainDB = v })},
		{"toleranceDb", 0.01, room(func(p *roomeq.Params, v float64) { p.ToleranceDB = v })},
		{"kneeHz", 0.01, room(func(p *roomeq.Params, v float64) { p.KneeHz = v })},
		{"tiltDbPerOct", 0.01, room(func(p *roomeq.Params, v float64) { p.TiltDBPerOct = v })},
		{"average.centreWeight", 0.01, centre},
	}
	sw := func(set func(*sweep.Params, float64)) func(float64) error {
		return func(v float64) error {
			p := sweep.Defaults()
			set(&p, v)
			return p.Validate()
		}
	}
	sweepProbes := []probe{
		// A start at 1 Hz synchronises only for a long sweep: the bound is probed with one that can.
		{"from", 0.01, sw(func(p *sweep.Params, v float64) { p.From, p.Seconds = v, 10 })},
		{"seconds", 0.01, sw(func(p *sweep.Params, v float64) { p.Seconds = v })},
		{"level", 0.01, sw(func(p *sweep.Params, v float64) { p.LevelDB = v })},
		{"silence", 0.01, sw(func(p *sweep.Params, v float64) { p.Silence = v })},
		{"tail", 0.01, sw(func(p *sweep.Params, v float64) { p.Tail = v })},
	}
	recording := append(slices.Clone(sweepProbes), probe{"irSeconds", 0.001, sweep.ValidIRSeconds})
	dist := func(set func(*measure.DistortionOptions, float64)) func(float64) error {
		return func(v float64) error {
			o := measure.DistortionOptions{}
			set(&o, v)
			return o.Validate()
		}
	}
	pair := []compare.Contender{{Profile: "a"}, {Profile: "b"}}
	abxTrials := func(v float64) error {
		_, err := compare.New("x", compare.ABX, pair, int(v), time.Now(), func(int) int { return 0 })
		return err
	}
	cmpTrim := func(v float64) error {
		s, _ := compare.New("x", compare.Labelled, pair, 0, time.Now(), func(int) int { return 0 })
		return s.SetTrim("A", v)
	}
	cmpRate := func(v float64) error {
		s, _ := compare.New("x", compare.Labelled, pair, 0, time.Now(), func(int) int { return 0 })
		return s.Rate("A", int(v))
	}
	distortion := []probe{
		{"order", 1, dist(func(o *measure.DistortionOptions, v float64) { o.MaxOrder = int(v) })},
		{"smooth", 0.001, dist(func(o *measure.DistortionOptions, v float64) { o.SmoothOctaves = v })},
		// 0 below the minimum of 1 means "default" to the validator, and the tool never sends it (it omits zeros),
		// so the step past the bound skips it.
		{"pointsPerOctave", 2, dist(func(o *measure.DistortionOptions, v float64) { o.PointsPerOctave = int(v) })},
		{"windowMs", 0.01, dist(func(o *measure.DistortionOptions, v float64) { o.MaxWindowMs = v })},
	}
	for tool, probes := range map[string][]probe{
		"odx_correct_preview": correction, "odx_correct_install": correction,
		"odx_roomeq_preview": roomEQ, "odx_roomeq_apply": roomEQ,
		"odx_measure_group_average": {{"centreWeight", 0.01, centre}},
		"odx_sweep_info":            sweepProbes, "odx_measure_recording": recording,
		"odx_measure_distortion": distortion,
		"odx_validate_report": {
			{"roomGainDb", 0.01, room(func(p *roomeq.Params, v float64) { p.RoomGainDB = v })},
			{"tiltDbPerOct", 0.01, room(func(p *roomeq.Params, v float64) { p.TiltDBPerOct = v })},
			{"smooth", 0.001, room(func(p *roomeq.Params, v float64) { p.SmoothOctaves = v })},
			{"preRingLimitDb", 0.01, func(v float64) error { return validate.CheckPreRing(validate.PreRingParams{GuardMs: 0.5, LimitDB: v}) }},
		},
		"odx_compare_create":    {{"trials", 1, abxTrials}},
		"odx_compare_abx_start": {{"trials", 1, abxTrials}},
		"odx_compare_trim":      {{"db", 0.01, cmpTrim}},
		"odx_compare_rate":      {{"rating", 1, cmpRate}},
	} {
		for _, pr := range probes {
			s := tools[tool].InputSchema.(map[string]any)
			for _, part := range strings.Split(pr.prop, ".") {
				props, _ := s["properties"].(map[string]any)
				s, _ = props[part].(map[string]any)
			}
			bounds := 0
			if v, ok := s["minimum"].(float64); ok {
				bounds++
				if pr.check(v) != nil || pr.check(v-pr.step) == nil {
					t.Errorf("%s.%s: minimum %v disagrees with the validator", tool, pr.prop, v)
				}
			}
			if v, ok := s["exclusiveMinimum"].(float64); ok {
				bounds++
				if pr.check(v) == nil || pr.check(v+pr.step) != nil {
					t.Errorf("%s.%s: exclusiveMinimum %v disagrees with the validator", tool, pr.prop, v)
				}
			}
			if v, ok := s["maximum"].(float64); ok {
				bounds++
				if pr.check(v) != nil || pr.check(v+pr.step) == nil {
					t.Errorf("%s.%s: maximum %v disagrees with the validator", tool, pr.prop, v)
				}
			}
			if bounds == 0 {
				t.Errorf("%s.%s: no bound in the schema", tool, pr.prop)
			}
		}
	}
}

// Rounding is for measured values: indices, counts and other whole numbers must come back exact.
func TestRoundingLeavesWholeNumbersAndIndicesAlone(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/measure/m1", 200, `{"id":"m1","fs":48000,"channel":-1,"analysis":{"peakIndex":12345,"peakMs":257.1875123,"gateMs":3.456789},`+
		`"total":123457,"start":98765,"n":1048576,"taps":4096,"index":77777.5,"response":[{"hz":19953.123,"db":-3.14159}]}`)
	_, text := callTool(t, connect(t, st, mcpserver.Full), "odx_measure_show", map[string]any{"id": "m1"})
	for _, want := range []string{`"peakIndex":12345`, `"fs":48000`, `"total":123457`, `"start":98765`, `"n":1048576`,
		`"taps":4096`, `"index":77777.5`, `"peakMs":257.2`, `"gateMs":3.457`, `"hz":19950`, `"db":-3.142`} {
		if !strings.Contains(text, want) {
			t.Errorf("result lacks %s: %s", want, text)
		}
	}
}

// Zero is a value a caller may ask for (no smoothing, a frame at time zero); only leaving a field out means default.
func TestAZeroParameterReachesTheGateway(t *testing.T) {
	st := newStub(t)
	cs := connect(t, st, mcpserver.Full)
	callTool(t, cs, "odx_analysis_response", map[string]any{"id": "m1", "smooth": 0})
	callTool(t, cs, "odx_analysis_spectrogram", map[string]any{"id": "m1", "startMs": 0})
	callTool(t, cs, "odx_analysis_response", map[string]any{"id": "m1"})
	reqs := st.requests()
	if !strings.Contains(reqs[0], "smooth=0") || !strings.Contains(reqs[1], "start=0") || strings.Contains(reqs[2], "smooth") {
		t.Fatalf("requests = %v", reqs)
	}
}

func TestProfileExportIsFetchedOnceForSummaryAndResource(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/profile/export", 200, `{"profileName":"listening room","filters":[1,2,3]}`)
	cs := connect(t, st, mcpserver.Full)
	res, text := callTool(t, cs, "odx_profile_export", map[string]any{"name": "listening room"})
	if res.IsError || !strings.Contains(text, "array of 3") {
		t.Fatalf("summary: %s", text)
	}
	link := res.Content[len(res.Content)-1].(*mcp.ResourceLink)
	rr, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: link.URI})
	if err != nil || !strings.Contains(rr.Contents[0].Text, `"filters":[1,2,3]`) {
		t.Fatalf("resource %s: %v %+v", link.URI, err, rr)
	}
	n := 0
	for _, r := range st.requests() {
		if strings.HasPrefix(r, "GET /api/profile/export") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("the unit exported the profile %d times: %v", n, st.requests())
	}
	// A write tool may have changed the profile: the next read asks the unit again.
	callTool(t, cs, "odx_eq_clear", map[string]any{})
	if _, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: link.URI}); err != nil {
		t.Fatal(err)
	}
	n = 0
	for _, r := range st.requests() {
		if strings.HasPrefix(r, "GET /api/profile/export") {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("after a write: %d exports, want 2: %v", n, st.requests())
	}
}

func TestMeasureShowLeavesTheImpulseOutUnlessAsked(t *testing.T) {
	st := newStub(t)
	h := make([]float64, 1000)
	h[500] = 1
	b, _ := json.Marshal(map[string]any{"id": "m1", "fs": 48000, "analysis": map[string]any{"peakIndex": 500}, "response": []any{}})
	st.answer("GET /api/measure/m1", 200, string(b))
	st.answer("GET /api/measure/m1/wav", 200, string(measure.WAV(h, 48000)))
	cs := connect(t, st, mcpserver.Full)
	_, text := callTool(t, cs, "odx_measure_show", map[string]any{"id": "m1"})
	if strings.Contains(text, `"h"`) || strings.Contains(text, "impulse") {
		t.Fatalf("impulse returned unasked: %.200s", text)
	}
	_, text = callTool(t, cs, "odx_measure_show", map[string]any{"id": "m1", "impulseSamples": 100})
	var out struct {
		Impulse struct {
			Start, Total int
			Samples      []float64
		}
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if out.Impulse.Start != 452 || len(out.Impulse.Samples) != 100 || out.Impulse.Samples[48] != 1 || out.Impulse.Total != 1000 {
		t.Fatalf("impulse = %+v", out.Impulse)
	}
	if reqs := st.requests(); reqs[0] != "GET /api/measure/m1?h=0" || reqs[1] != "GET /api/measure/m1?h=0" || reqs[2] != "GET /api/measure/m1/wav" {
		t.Fatalf("requests = %v", reqs)
	}
}

func TestMetersSnapshotReadsTheFirstFrame(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/levels", 200, "event: levels\ndata: {\"in\":[-20.123456],\"out\":[-30]}\n\n")
	res, text := callTool(t, connect(t, st, mcpserver.Full), "odx_meters_snapshot", map[string]any{})
	if res.IsError || text != `{"in":[-20.12],"out":[-30]}` {
		t.Fatalf("got %v %s", res.IsError, text)
	}
}

func TestExportsLinkByDefaultAndInlineOnRequest(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/measure/m1/wav", 200, "RIFF....WAVE")
	st.answer("GET /api/measure", 200, `{"measurements":[{"id":"m1"}]}`)
	cs := connect(t, st, mcpserver.Full)
	if res, _ := callTool(t, cs, "odx_measure_export", map[string]any{"id": "m2"}); !res.IsError {
		t.Fatal("a link to a measurement that does not exist")
	}
	res, _ := callTool(t, cs, "odx_measure_export", map[string]any{"id": "m1"})
	for _, r := range st.requests() {
		if strings.HasSuffix(r, "/wav") {
			t.Fatalf("the link built the WAV: %v", st.requests())
		}
	}
	link, ok := res.Content[len(res.Content)-1].(*mcp.ResourceLink)
	if !ok || link.URI != "odx://measurements/m1/impulse.wav" {
		t.Fatalf("content = %#v", res.Content)
	}
	res, _ = callTool(t, cs, "odx_measure_export", map[string]any{"id": "m1", "inline": true})
	emb, ok := res.Content[0].(*mcp.EmbeddedResource)
	if !ok || string(emb.Resource.Blob) != "RIFF....WAVE" || emb.Resource.MIMEType != "audio/wav" {
		t.Fatalf("content = %#v", res.Content)
	}
	rr, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: link.URI})
	if err != nil || string(rr.Contents[0].Blob) != "RIFF....WAVE" {
		t.Fatalf("resource: %v %v", err, rr)
	}
}

func TestResourcesAndPrompts(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/state", 200, `{"connected":true,"volumeDb":-32.5}`)
	cs := connect(t, st, mcpserver.Read)
	var uris []string
	for r, err := range cs.Resources(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		uris = append(uris, r.URI)
	}
	slices.Sort(uris)
	if want := []string{"odx://docs/design", "odx://docs/mcp", "odx://measurements", "odx://state"}; !slices.Equal(uris, want) {
		t.Fatalf("resources = %v", uris)
	}
	rr, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "odx://state"})
	if err != nil || rr.Contents[0].Text != `{"connected":true,"volumeDb":-32.5}` {
		t.Fatalf("state resource: %v %+v", err, rr)
	}
	rr, err = cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "odx://docs/design"})
	if err != nil || !strings.Contains(rr.Contents[0].Text, "Volume ceiling") {
		t.Fatalf("design resource: %v", err)
	}
	p, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "room-eq-review", Arguments: map[string]string{"left": "m1"}})
	if err != nil {
		t.Fatal(err)
	}
	text := p.Messages[0].Content.(*mcp.TextContent).Text
	if !strings.Contains(text, "left = m1") || !strings.Contains(text, "Do not write anything") {
		t.Fatalf("prompt = %s", text)
	}
}

// mcpPost sends one JSON-RPC message to an MCP endpoint, as a client of the Streamable HTTP transport does.
func mcpPost(t *testing.T, url, origin, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

func TestHTTPHandlerValidatesOrigin(t *testing.T) {
	st := newStub(t)
	srv := httptest.NewServer(mcpserver.Handler(st, mcpserver.Full, origin.New(nil)))
	defer srv.Close()
	for _, c := range []struct {
		origin string
		want   int
	}{
		{"", 200},                     // a non-browser client sends none
		{srv.URL, 200},                // a page served by the gateway itself
		{"https://evil.example", 403}, // DNS rebinding / a foreign page
		{"null", 403},                 // a sandboxed or file: page
		{"http://" + strings.TrimPrefix(srv.URL, "http://") + ".evil.example", 403},
	} {
		code, body := mcpPost(t, srv.URL, c.origin, initialize)
		if code != c.want {
			t.Errorf("Origin %q: %d %s, want %d", c.origin, code, body, c.want)
		}
		if code == 403 && !strings.Contains(body, `"jsonrpc":"2.0"`) {
			t.Errorf("Origin %q: refusal is not a JSON-RPC error: %s", c.origin, body)
		}
	}
	if mcpserver.Handler(st, mcpserver.Off, origin.New(nil)) != nil {
		t.Fatal("mode off still served MCP")
	}
}

func TestInProcessClientStreamsAndCancels(t *testing.T) {
	ended := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(ended)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: x\ndata: 1\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	c := mcpserver.InProcess(h)
	resp, err := c.Get("http://in.process/stream")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
	buf := make([]byte, 18)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "event: x\ndata: 1\n\n" {
		t.Fatalf("read %q %v", buf, err)
	}
	resp.Body.Close()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("closing the body did not end the handler")
	}
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]mcpserver.Mode{"off": mcpserver.Off, "READ": mcpserver.Read, " full ": mcpserver.Full} {
		if got, err := mcpserver.ParseMode(in); err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	if _, err := mcpserver.ParseMode("rw"); err == nil {
		t.Error("rw accepted")
	}
}

// The room EQ tools take the EQ designer's target settings (knee, tilt); the preview also takes bands to fit on top
// of, which apply does not offer (the gateway refuses them there). odx_peq_limits reads the band limits.
func TestRoomEQToolsTakeTheDesignerSettings(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/peq/limits", 200, `{"fcMinHz":10,"fcMaxHz":24000,"gainMinDb":-24,"gainMaxDb":24,"qMin":0.1,"qMax":30,"channels":["","L","R"]}`)
	cs := connect(t, st, mcpserver.Full)
	tools := listTools(t, cs)
	prop := func(tool, name string) bool {
		b, _ := json.Marshal(tools[tool].InputSchema)
		var sc struct{ Properties map[string]any }
		_ = json.Unmarshal(b, &sc)
		_, ok := sc.Properties[name]
		return ok
	}
	for _, tool := range []string{"odx_roomeq_preview", "odx_roomeq_apply"} {
		for _, f := range []string{"kneeHz", "tiltDbPerOct"} {
			if !prop(tool, f) {
				t.Errorf("%s has no %s", tool, f)
			}
		}
	}
	if !prop("odx_roomeq_preview", "bands") || prop("odx_roomeq_apply", "bands") {
		t.Error("bands belong to the preview only")
	}
	res, _ := callTool(t, cs, "odx_roomeq_preview", map[string]any{
		"left": "m1", "kneeHz": 80, "tiltDbPerOct": -0.5, "points": 0,
		"bands": []any{map[string]any{"Fc": 39, "dB": -6, "Q": 4.3, "channel": "L"}},
	})
	if res.IsError {
		t.Fatalf("preview refused: %v", res.Content)
	}
	callTool(t, cs, "odx_roomeq_apply", map[string]any{"left": "m1", "kneeHz": 70, "tiltDbPerOct": 0})
	res, text := callTool(t, cs, "odx_peq_limits", map[string]any{})
	if res.IsError || !strings.Contains(text, `"qMax":30`) {
		t.Fatalf("limits: %v %s", res.IsError, text)
	}
	want := []string{
		`POST /api/roomeq/preview {"bands":[{"Fc":39,"dB":-6,"Q":4.3,"channel":"L"}],"kneeHz":80,"left":"m1","tiltDbPerOct":-0.5}`,
		`POST /api/roomeq/apply {"kneeHz":70,"left":"m1","tiltDbPerOct":0}`,
		`GET /api/peq/limits`,
	}
	if got := st.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, args := range []map[string]any{{"left": "m1", "tiltDbPerOct": 4}, {"left": "m1", "kneeHz": 5}} {
		if res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "odx_roomeq_preview", Arguments: args}); err == nil && !res.IsError {
			t.Errorf("%v accepted", args)
		}
	}
}

// A key named like a count ("points") can hold a list of measured values, as the distortion result's does: the
// values inside are still rounded, only the key's own number is left alone.
func TestAnExactKeyHoldingObjectsIsStillRounded(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/measure/m1/distortion", 200, `{"fs":48000,"orders":[2,3],"points":[{"hz":1000.123456,"thdPct":0.123456,"h":[-61.23456,null]}]}`)
	_, text := callTool(t, connect(t, st, mcpserver.Full), "odx_measure_distortion", map[string]any{"id": "m1"})
	for _, want := range []string{`"hz":1000`, `"thdPct":0.1235`, `"h":[-61.23,null]`, `"orders":[2,3]`} {
		if !strings.Contains(text, want) {
			t.Errorf("result lacks %s: %s", want, text)
		}
	}
}

func TestMeasurementGroupTools(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/measure-groups", 200, `{"groups":[{"name":"seat","left":["a","b"],"right":["c"],"missing":[]}]}`)
	hz := make([]float64, 200)
	for i := range hz {
		hz[i] = 20 * float64(i+1)
	}
	side := map[string]any{"channel": "L", "members": []any{map[string]any{"id": "a", "offsetDb": 0.123456}}, "hz": hz, "db": hz, "min": hz, "max": hz, "std": hz}
	b, _ := json.Marshal(map[string]any{"name": "seat", "method": "power", "sides": []any{side}})
	st.answer("GET /api/measure-groups/seat/average", 200, string(b))
	cs := connect(t, st, mcpserver.Read) // both are reads
	if res, text := callTool(t, cs, "odx_measure_groups_list", map[string]any{}); res.IsError || !strings.Contains(text, `"seat"`) {
		t.Fatalf("list: %s", text)
	}
	_, text := callTool(t, cs, "odx_measure_group_average", map[string]any{"name": "seat", "method": "db", "centreWeight": 2, "smooth": 0})
	var out struct {
		Sides []struct {
			Hz, DB, Min, Max, Std []float64
			Members               []struct {
				OffsetDB float64 `json:"offsetDb"`
			}
		}
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	s := out.Sides[0]
	if len(s.Hz) != 96 || len(s.DB) != 96 || len(s.Min) != 96 || len(s.Max) != 96 || len(s.Std) != 96 || s.Hz[95] != 4000 {
		t.Fatalf("not thinned to 96 in step: %d %d %v", len(s.Hz), len(s.Std), s.Hz[len(s.Hz)-1])
	}
	if s.Members[0].OffsetDB != 0.1235 {
		t.Fatalf("offset not rounded: %v", s.Members[0].OffsetDB)
	}
	reqs := st.requests()
	last := reqs[len(reqs)-1]
	for _, want := range []string{"GET /api/measure-groups/seat/average?", "method=db", "centreWeight=2", "smooth=0"} {
		if !strings.Contains(last, want) {
			t.Fatalf("request %q lacks %q", last, want)
		}
	}
}

// The correction tools take engine "room" (the in-room correction from seat sweeps) with its own settings, and send
// no speaker params with it; the speaker's window, upper limit, smoothing and phase switch are refused with it. Boost and
// cut arrive at their schema defaults (+3/-20, the room's too) when left out.
func TestCorrectToolsTakeTheRoomEngine(t *testing.T) {
	st := newStub(t)
	st.answer("POST /api/correct/preview", 200, `{"sides":[]}`)
	st.answer("POST /api/correct/install", 200, `{"profile":"room_correction_1"}`)
	cs := connect(t, st, mcpserver.Full)
	args := map[string]any{"engine": "room", "left": "s1", "right": "s2", "boostDb": 2,
		"room": map[string]any{"highHz": 400, "target": "harman2013", "positions": map[string]any{"left": []string{"s3"}}, "phase": map[string]any{"on": true}}}
	if res, text := callTool(t, cs, "odx_correct_preview", args); res.IsError {
		t.Fatalf("preview: %s", text)
	}
	install := map[string]any{"name": "room_correction_1"}
	maps.Copy(install, args)
	if res, text := callTool(t, cs, "odx_correct_install", install); res.IsError {
		t.Fatalf("install: %s", text)
	}
	want := map[string]any{"engine": "room", "left": "s1", "right": "s2",
		"room": map[string]any{"boostDb": 2.0, "cutDb": 20.0, "highHz": 400.0, "target": map[string]any{"id": "harman2013"}, "positions": map[string]any{"left": []any{"s3"}}, "phase": map[string]any{"on": true}}}
	reqs := st.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests %v", reqs)
	}
	for i, path := range []string{"POST /api/correct/preview ", "POST /api/correct/install "} {
		var got map[string]any
		if !strings.HasPrefix(reqs[i], path) || json.Unmarshal([]byte(strings.TrimPrefix(reqs[i], path)), &got) != nil {
			t.Fatalf("request %q", reqs[i])
		}
		if i == 1 {
			if got["name"] != "room_correction_1" {
				t.Fatalf("install name %v", got["name"])
			}
			delete(got, "name")
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s body %v, want %v", path, got, want)
		}
	}
	// Boost 0 is cuts only and cut 0 boosts only: both reach the gateway as asked, not as its defaults.
	if res, text := callTool(t, cs, "odx_correct_preview", map[string]any{"engine": "room", "left": "s1", "boostDb": 0, "cutDb": 0}); res.IsError {
		t.Fatalf("boost 0: %s", text)
	}
	var zero map[string]any
	last := st.requests()[2]
	if err := json.Unmarshal([]byte(strings.TrimPrefix(last, "POST /api/correct/preview ")), &zero); err != nil {
		t.Fatal(err)
	}
	if room := zero["room"].(map[string]any); room["boostDb"] != 0.0 || room["cutDb"] != 0.0 {
		t.Fatalf("boost/cut 0 sent as %v / %v", room["boostDb"], room["cutDb"])
	}
	for _, bad := range []map[string]any{
		{"engine": "room", "left": "s1", "gateMs": 3.2},
		{"engine": "room", "left": "s1", "linearPhase": true},
		{"engine": "room", "left": "s1", "maxHz": 16000},
		{"left": "s1", "room": map[string]any{"highHz": 400}},
		{"engine": "matlab", "left": "s1"},
	} {
		if res, _ := callTool(t, cs, "odx_correct_preview", bad); !res.IsError {
			t.Errorf("%v accepted", bad)
		}
	}
	if n := len(st.requests()); n != 3 {
		t.Fatalf("a refused call reached the gateway: %d requests", n)
	}
}

func TestRoomEQTakesAGroupAndAveraging(t *testing.T) {
	st := newStub(t)
	st.answer("POST /api/roomeq/preview", 200, `{"sides":[]}`)
	st.answer("POST /api/roomeq/apply", 200, `{"sides":[]}`)
	cs := connect(t, st, mcpserver.Full)
	args := map[string]any{"group": "seat", "average": map[string]any{"method": "db", "normalize": "none", "centreWeight": 2}}
	callTool(t, cs, "odx_roomeq_preview", args)
	callTool(t, cs, "odx_roomeq_apply", args)
	want := `{"average":{"method":"db","normalize":"none","centreWeight":2},"group":"seat"}`
	reqs := st.requests()
	if len(reqs) != 2 || reqs[0] != "POST /api/roomeq/preview "+want || reqs[1] != "POST /api/roomeq/apply "+want {
		t.Fatalf("requests = %v", reqs)
	}
	if res, _ := callTool(t, cs, "odx_roomeq_preview", map[string]any{"group": "seat", "average": map[string]any{"method": "median"}}); !res.IsError {
		t.Fatal("an averaging method the gateway does not know was accepted")
	}
}

// The import tools never send the old flag that switched the tweeter rule off; they pass the statement that the
// high outputs drive full-range speakers, or a raised tweeter edge, only when asked.
func TestImportToolsCarryTheTweeterFieldsOnlyWhenAsked(t *testing.T) {
	st := newStub(t)
	cs := connect(t, st, mcpserver.Full)
	callTool(t, cs, "odx_import_fir", map[string]any{"name": "two way", "wavBase64": "UklGRg==", "channels": map[string]any{"0": 2, "1": 6}})
	callTool(t, cs, "odx_import_fir", map[string]any{"name": "edge", "wavBase64": "UklGRg==", "tweeterProtectHz": 2000})
	callTool(t, cs, "odx_import_fir", map[string]any{"name": "wired", "wavBase64": "UklGRg==", "fullRangeOnHighOutputs": true})
	callTool(t, cs, "odx_profile_import", map[string]any{"profile": map[string]any{"profileName": "p"}, "name": "q"})
	callTool(t, cs, "odx_profile_import", map[string]any{"profile": map[string]any{"profileName": "p"}, "name": "r", "fullRangeOnHighOutputs": true})
	want := []string{
		`POST /api/import/fir {"channels":{"0":2,"1":6},"name":"two way","wav":"UklGRg=="}`,
		`POST /api/import/fir {"name":"edge","tweeterProtectHz":2000,"wav":"UklGRg=="}`,
		`POST /api/import/fir {"fullRangeOnHighOutputs":true,"name":"wired","wav":"UklGRg=="}`,
		`POST /api/profile/import {"profile":{"profileName":"p"},"name":"q"}`,
		`POST /api/profile/import {"profile":{"profileName":"p"},"name":"r","fullRangeOnHighOutputs":true}`,
	}
	if got := st.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
