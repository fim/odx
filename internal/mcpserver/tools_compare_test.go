package mcpserver_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/fim/odx/internal/mcpserver"
)

func TestCompareToolsCallTheGatewayAPI(t *testing.T) {
	st := newStub(t)
	cs := connect(t, st, mcpserver.Full)
	calls := []struct {
		tool string
		args map[string]any
	}{
		{"odx_compare_create", map[string]any{"mode": "blind", "contenders": []any{
			map[string]any{"profile": "maple_a1_room", "eq": "micstand 9 Nov"}, map[string]any{"profile": "maple_v3_micstand", "eq": "micstand 9 Nov"},
		}}},
		{"odx_compare_select", map[string]any{"id": "c1", "label": "2"}},
		{"odx_compare_trim", map[string]any{"id": "c1", "label": "1", "db": -0.5}},
		{"odx_compare_rate", map[string]any{"id": "c1", "label": "1", "rating": 4}},
		{"odx_compare_abx_start", map[string]any{"id": "c2", "trials": 12}},
		{"odx_compare_answer", map[string]any{"id": "c2", "answer": "B"}},
		{"odx_compare_end", map[string]any{"id": "c2"}},
		{"odx_compare_abandon", map[string]any{"id": "c1"}},
		{"odx_compare_show", map[string]any{"id": "c 3"}},
		{"odx_compare_list", map[string]any{}},
	}
	for _, c := range calls {
		if res, text := callTool(t, cs, c.tool, c.args); res.IsError {
			t.Fatalf("%s: %s", c.tool, text)
		}
	}
	want := []string{
		`POST /api/compare {"mode":"blind","contenders":[{"profile":"maple_a1_room","eq":"micstand 9 Nov"},{"profile":"maple_v3_micstand","eq":"micstand 9 Nov"}]}`,
		`POST /api/compare/c1/select {"label":"2"}`,
		`POST /api/compare/c1/trim {"db":-0.5,"label":"1"}`,
		`POST /api/compare/c1/rate {"label":"1","rating":4}`,
		`POST /api/compare/c2/abx {"trials":12}`,
		`POST /api/compare/c2/answer {"answer":"B"}`,
		`POST /api/compare/c2/end {}`,
		`DELETE /api/compare/c1 {}`,
		`GET /api/compare/c%203`,
		`GET /api/compare`,
	}
	if got := st.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestCompareSchemasRefuseBeforeTheGateway(t *testing.T) {
	st := newStub(t)
	cs := connect(t, st, mcpserver.Full)
	one := []any{map[string]any{"profile": "a"}}
	five := []any{map[string]any{"profile": "a"}, map[string]any{"profile": "b"}, map[string]any{"profile": "c"}, map[string]any{"profile": "d"}, map[string]any{"profile": "e"}}
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"odx_compare_create", map[string]any{"contenders": one}},
		{"odx_compare_create", map[string]any{"contenders": five}},
		{"odx_compare_create", map[string]any{"mode": "mushra", "contenders": one}},
		{"odx_compare_create", map[string]any{"contenders": []any{map[string]any{"eq": "x"}, map[string]any{"profile": "b"}}}},
		{"odx_compare_abx_start", map[string]any{"id": "c1", "trials": 3}},
		{"odx_compare_answer", map[string]any{"id": "c1", "answer": "X"}},
		{"odx_compare_trim", map[string]any{"id": "c1", "label": "A", "db": 9}},
		{"odx_compare_rate", map[string]any{"id": "c1", "label": "A", "rating": 6}},
	} {
		if res, _ := callTool(t, cs, c.tool, c.args); !res.IsError {
			t.Errorf("%s %v accepted", c.tool, c.args)
		}
	}
	if got := st.requests(); len(got) != 0 {
		t.Fatalf("invalid calls reached the gateway: %v", got)
	}
}
