package gateway_test

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/fim/odx/internal/gateway"
)

// A group of one position is that sweep: its room EQ proposal is exactly the single-sweep one (`roomeq --group` of
// one sweep equals `roomeq --left` of it).
func TestOnePositionGroupEqualsTheSweep(t *testing.T) {
	h, _, _ := startGroups(t)
	if code, out := h.do("PUT", "/api/measure-groups/one", `{"left":["pos-L1"],"right":["pos-R1"]}`); code != 200 {
		t.Fatalf("create: %d %v", code, out)
	}
	_, single := h.do("POST", "/api/roomeq/preview", `{"left":"pos-L1","right":"pos-R1"}`)
	_, group := h.do("POST", "/api/roomeq/preview", `{"group":"one"}`)
	ss, gs := single["sides"].([]any), group["sides"].([]any)
	if len(ss) != 2 || len(gs) != 2 {
		t.Fatalf("sides: single %v, group %v", single, group)
	}
	for i := range ss {
		s, g := ss[i].(map[string]any), gs[i].(map[string]any)
		for _, key := range []string{"channel", "levelDb", "bands", "before", "after"} {
			if !reflect.DeepEqual(s[key], g[key]) {
				t.Errorf("side %d %s differs:\nsweep %v\ngroup %v", i, key, s[key], g[key])
			}
		}
	}
}

// A groups file that cannot be written is the gateway's own storage failing: 500, not a unit error (502).
func TestGroupSaveFailureIs500(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a directory whatever its mode (a container's tests run as root)")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "m")
	storePositions(t, dir, []float64{1}, nil)
	// The file does not exist yet (so it loads as empty) and its directory cannot be written: only the save fails.
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	h := startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir, GroupsPath: filepath.Join(locked, "groups.json")})
	if code, out := h.do("GET", "/api/measure-groups", ""); code != 200 {
		t.Fatalf("the empty file must load: %d %v", code, out)
	}
	if code, out := h.do("PUT", "/api/measure-groups/g", `{"left":["pos-L1"]}`); code != 500 {
		t.Fatalf("save under a file: %d %v", code, out)
	}
}
