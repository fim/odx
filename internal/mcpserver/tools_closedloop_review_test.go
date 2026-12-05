package mcpserver_test

import (
	"testing"

	"github.com/fim/odx/internal/mcpserver"
)

func TestValidateNowTakesTheComparison(t *testing.T) {
	st := newStub(t)
	st.answer("POST /api/validate/now", 200, `{"measurements":[]}`)
	cs := connect(t, st, mcpserver.Full)
	if res, text := callTool(t, cs, "odx_validate_now", map[string]any{"compare": "c9"}); res.IsError {
		t.Fatal(text)
	}
	if got := st.requests(); len(got) != 1 || got[0] != `POST /api/validate/now {"compare":"c9"}` {
		t.Fatalf("requests %v", got)
	}
}
