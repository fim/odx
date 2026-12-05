package gateway_test

import (
	"net/http"
	"strings"
	"testing"
)

// While a blind or ABX test runs no comparison's curves are given, an earlier ended one's included: they are computed
// now, from what the unit holds now (for a contender "as stored", the bands of the variant playing), so an earlier
// comparison's curves could show what the running test plays. (Code review, 2026-11-14.)
func TestNoCompareCurvesWhileABlindTestRuns(t *testing.T) {
	for _, mode := range []string{"blind", "abx"} {
		t.Run(mode, func(t *testing.T) {
			h := startCompare(t)
			// An earlier, labelled comparison with a contender "as stored", ended.
			old := create(t, h, `{"contenders":[{"profile":"flat"},{"profile":"loud","eq":"off"}]}`)
			if code, out := h.do("POST", "/api/compare/"+old+"/end", `{}`); code != 200 {
				t.Fatalf("end: %d %v", code, out)
			}
			if code, out := h.do("GET", "/api/compare/"+old+"/curves", ""); code != 200 {
				t.Fatalf("curves of the ended comparison with nothing running: %d %v", code, out)
			}
			id := create(t, h, `{"mode":"`+mode+`","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"off"}]}`)
			for _, which := range []string{old, id, "nope"} {
				code, out := h.do("GET", "/api/compare/"+which+"/curves", "")
				msg, _ := out["error"].(string)
				if code != http.StatusConflict || !strings.Contains(msg, "in progress") {
					t.Fatalf("curves of %s while the %s test runs: %d %s", which, mode, code, msg)
				}
				// The refusal says nothing of what plays.
				for _, leak := range []string{"flat", "loud", "bass"} {
					if strings.Contains(msg, leak) {
						t.Fatalf("the refusal names %q: %s", leak, msg)
					}
				}
			}
			if code, out := h.do("POST", "/api/compare/"+id+"/end", `{}`); code != 200 {
				t.Fatalf("end: %d %v", code, out)
			}
			for _, which := range []string{old, id} {
				if code, out := h.do("GET", "/api/compare/"+which+"/curves", ""); code != 200 {
					t.Fatalf("curves of %s once the test has ended: %d %v", which, code, out)
				}
			}
		})
	}
}
