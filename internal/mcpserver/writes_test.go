package mcpserver_test

import (
	"strings"
	"testing"

	"github.com/fim/odx/internal/mcpserver"
	"github.com/fim/odx/internal/writes"
)

// With --mcp full, a write tool is offered only when the gateway allows its class: an AI client is not shown a tool
// that can only fail. Tools that write only the gateway's own files need no class.
func TestFullModeOffersWriteToolsOnlyForAllowedClasses(t *testing.T) {
	tools := listTools(t, connectWith(t, newStub(t), mcpserver.Full, mcpserver.WithWrites(writes.Only(writes.Level))))
	for _, name := range []string{"odx_volume_set", "odx_mute_set", "odx_source_set", "odx_note_add", "odx_measure_delete", "odx_eq_sets_save", "odx_state"} {
		if tools[name] == nil {
			t.Errorf("%s not offered with level allowed", name)
		}
	}
	for _, name := range []string{"odx_trim_set", "odx_eq_set", "odx_profile_use", "odx_setup_mode", "odx_play", "odx_compare_select", "odx_undo"} {
		if tools[name] != nil {
			t.Errorf("%s offered with only level allowed", name)
		}
	}
	for _, name := range wantReadOnly {
		if tools[name] == nil {
			t.Errorf("read tool %s missing", name)
		}
	}
}

// A tool whose route needs several classes is offered only when all of them are allowed (playback: a test signal is
// measure, through the streamer stream, its Master level).
func TestAToolNeedingSeveralClassesNeedsThemAll(t *testing.T) {
	tools := listTools(t, connectWith(t, newStub(t), mcpserver.Full, mcpserver.WithWrites(writes.Only(writes.Measure))))
	for _, name := range []string{"odx_measure_auto", "odx_validate_now", "odx_measure_sweep"} {
		if tools[name] != nil {
			t.Errorf("%s offered with only measure allowed", name)
		}
	}
	if tools["odx_setup_mode"] == nil || tools["odx_live_start"] == nil {
		t.Error("measure-only tools missing")
	}
	tools = listTools(t, connectWith(t, newStub(t), mcpserver.Full, mcpserver.WithWrites(writes.Only(writes.Measure, writes.Stream, writes.Level))))
	for _, name := range []string{"odx_measure_auto", "odx_validate_now", "odx_measure_sweep", "odx_play"} {
		if tools[name] == nil {
			t.Errorf("%s not offered with measure, stream and level allowed", name)
		}
	}
}

// Without being told what the gateway allows, full mode offers no tool of any class.
func TestFullModeWithoutWritesOffersNoClassedTool(t *testing.T) {
	tools := listTools(t, connectWith(t, newStub(t), mcpserver.Full))
	for _, name := range []string{"odx_volume_set", "odx_trim_set", "odx_profile_use", "odx_setup_mode", "odx_play"} {
		if tools[name] != nil {
			t.Errorf("%s offered with no classes allowed", name)
		}
	}
	if tools["odx_note_add"] == nil {
		t.Error("odx_note_add (the gateway's own files) not offered")
	}
}

// A refusal for a class that is off reaches the AI client as the gateway's reason.
func TestAWriteClassRefusalReadsAsTheGatewaysReason(t *testing.T) {
	st := newStub(t)
	st.answer("POST /api/volume", 403, `{"error":"`+writes.Refusal(writes.Level)+`","class":"level"}`)
	res, text := callTool(t, connect(t, st, mcpserver.Full), "odx_volume_set", map[string]any{"db": -30})
	if !res.IsError || !strings.Contains(text, writes.Flag+" level") {
		t.Fatalf("got %v %q", res.IsError, text)
	}
}
