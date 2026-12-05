package gateway_test

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/roomeq"
)

// storePositions writes in-room "positions" built from the 2026-11-08 seat sweeps into dir: the left sweep at the
// given gains (a mic a little nearer or further) as pos-L1.., the right sweep as pos-R1...
func storePositions(t *testing.T, dir string, leftGains, rightGains []float64) {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/room-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct{ Left, Right []float64 }
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	put := func(id string, ch int, src []float64, gain float64) {
		h := make([]float64, len(src))
		for i, v := range src {
			h[i] = v * gain
		}
		m := gateway.Measurement{ID: id, Name: "seat " + id, Channel: ch, LevelDB: -32, Filter: "flat", At: time.Now(), FS: 48000, H: h}
		doc, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(dir, id+".json"), doc, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i, g := range leftGains {
		put("pos-L"+string(rune('1'+i)), -1, fx.Left, g)
	}
	for i, g := range rightGains {
		put("pos-R"+string(rune('1'+i)), -2, fx.Right, g)
	}
}

func startGroups(t *testing.T) (*harness, string, string) {
	t.Helper()
	root := t.TempDir()
	dir, groups := filepath.Join(root, "measurements"), filepath.Join(root, "measurement-groups.json")
	storePositions(t, dir, []float64{1, 0.8, 1.25}, []float64{1, 0.9})
	h := startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir, GroupsPath: groups})
	return h, dir, groups
}

func TestMeasurementGroupsAreCreatedListedAndPersisted(t *testing.T) {
	h, dir, path := startGroups(t)
	code, out := h.do("PUT", "/api/measure-groups/seat%20avg", `{"left":["pos-L1","pos-L2","pos-L3"],"right":["pos-R1","pos-R2"]}`)
	if code != 200 || out["name"] != "seat avg" {
		t.Fatalf("create: %d %v", code, out)
	}
	code, out = h.do("GET", "/api/measure-groups", "")
	groups, _ := out["groups"].([]any)
	if code != 200 || len(groups) != 1 {
		t.Fatalf("list: %d %v", code, out)
	}
	g := groups[0].(map[string]any)
	if l, _ := g["left"].([]any); len(l) != 3 || l[0] != "pos-L1" {
		t.Fatalf("left members %v", g)
	}
	if m, _ := g["missing"].([]any); len(m) != 0 {
		t.Fatalf("nothing is missing, got %v", g)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("groups file not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "measurement-groups.json")); err == nil {
		t.Fatal("the groups file must not live in the measurements folder")
	}

	// A second gateway on the same file sees the group.
	h2 := startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir, GroupsPath: path})
	if code, out := h2.do("GET", "/api/measure-groups", ""); code != 200 || len(out["groups"].([]any)) != 1 {
		t.Fatalf("after restart: %d %v", code, out)
	}

	// Replacing keeps one group; deleting removes it.
	if code, out := h.do("PUT", "/api/measure-groups/seat%20avg", `{"left":["pos-L1","pos-L2"]}`); code != 200 {
		t.Fatalf("replace: %d %v", code, out)
	}
	if code, _ := h.do("DELETE", "/api/measure-groups/seat%20avg", ""); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := h.do("DELETE", "/api/measure-groups/seat%20avg", ""); code != 404 {
		t.Fatalf("second delete: %d", code)
	}
}

func TestMeasurementGroupsRefuseBadMembers(t *testing.T) {
	h, _, _ := startGroups(t)
	for body, want := range map[string]int{
		`{"left":["pos-L1","nope"]}`:            404, // no such measurement
		`{"left":["pos-R1"]}`:                   400, // a right-side sweep on the left
		`{"right":["pos-L1"]}`:                  400,
		`{"left":["pos-L1","pos-L1"]}`:          400, // twice
		`{}`:                                    400, // empty
		`{"left":[],"right":[]}`:                400,
		`{"left":["pos-L1"],"centre":"pos-L2"}`: 400, // unknown field
	} {
		if code, out := h.do("PUT", "/api/measure-groups/g", body); code != want {
			t.Errorf("%s: %d %v, want %d", body, code, out, want)
		}
	}
	for _, name := range []string{"%20", "a%2Fb", "x%01"} {
		if code, _ := h.do("PUT", "/api/measure-groups/"+name, `{"left":["pos-L1"]}`); code != 400 {
			t.Errorf("name %q: %d", name, code)
		}
	}
}

func farr(t *testing.T, v any) []float64 {
	t.Helper()
	a, ok := v.([]any)
	if !ok {
		t.Fatalf("not an array: %v", v)
	}
	out := make([]float64, len(a))
	for i, x := range a {
		out[i] = x.(float64)
	}
	return out
}

// The positions are one sweep at three gains: matched at the reference band they are identical, so the spread is
// zero and the offsets undo the gains; unmatched, the spread is the gain spread and the average sits between.
func TestGroupAverageNormalisesAndReportsTheSpread(t *testing.T) {
	h, _, _ := startGroups(t)
	if code, out := h.do("PUT", "/api/measure-groups/seat", `{"left":["pos-L1","pos-L2","pos-L3"],"right":["pos-R1","pos-R2"]}`); code != 200 {
		t.Fatalf("create: %d %v", code, out)
	}
	code, out := h.do("GET", "/api/measure-groups/seat/average", "")
	if code != 200 {
		t.Fatalf("average: %d %v", code, out)
	}
	if out["method"] != "power" || out["normalize"] != "band" {
		t.Fatalf("defaults: %v", out)
	}
	sides := out["sides"].([]any)
	if len(sides) != 2 {
		t.Fatalf("sides %v", sides)
	}
	l := sides[0].(map[string]any)
	if l["channel"] != "L" {
		t.Fatalf("first side %v", l["channel"])
	}
	hz, db, std, lo, hi := farr(t, l["hz"]), farr(t, l["db"]), farr(t, l["std"]), farr(t, l["min"]), farr(t, l["max"])
	if hz[0] != 20 || hz[len(hz)-1] < 19000 || len(db) != len(hz) || len(std) != len(hz) || len(lo) != len(hz) || len(hi) != len(hz) {
		t.Fatalf("grid %g..%g, %d/%d/%d points", hz[0], hz[len(hz)-1], len(hz), len(db), len(std))
	}
	for i := range std {
		if std[i] > 0.02 || hi[i]-lo[i] > 0.05 {
			t.Fatalf("matched copies of one sweep spread %.3f dB at %.0f Hz", std[i], hz[i])
		}
	}
	members := l["members"].([]any)
	if len(members) != 3 {
		t.Fatalf("members %v", members)
	}
	wantOff := []float64{20 * math.Log10(1), 20 * math.Log10(0.8), 20 * math.Log10(1.25)}
	mean := (wantOff[0] + wantOff[1] + wantOff[2]) / 3
	for i, m := range members {
		mm := m.(map[string]any)
		if got := mm["offsetDb"].(float64); math.Abs(got-(mean-wantOff[i])) > 0.02 {
			t.Errorf("member %d offset %.3f, want %.3f", i, got, mean-wantOff[i])
		}
		if mm["id"] != "pos-L"+string(rune('1'+i)) || mm["name"] == "" {
			t.Errorf("member %d: %v", i, mm)
		}
	}

	code, out = h.do("GET", "/api/measure-groups/seat/average?normalize=none&method=db", "")
	if code != 200 {
		t.Fatalf("unnormalised: %d %v", code, out)
	}
	l = out["sides"].([]any)[0].(map[string]any)
	spread := farr(t, l["max"])[100] - farr(t, l["min"])[100]
	if want := 20 * math.Log10(1.25/0.8); math.Abs(spread-want) > 0.05 {
		t.Fatalf("unmatched spread %.2f dB, want %.2f", spread, want)
	}

	for _, q := range []string{"method=vector", "normalize=maybe", "smooth=3", "centreWeight=-1", "lo=100&hi=50", "refLo=600&refHi=300", "hi=1.79e308", "lo=0.001", "hi=30000"} {
		if code, _ := h.do("GET", "/api/measure-groups/seat/average?"+q, ""); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
	if code, _ := h.do("GET", "/api/measure-groups/none/average", ""); code != 404 {
		t.Errorf("unknown group: %d", code)
	}
}

// A member deleted after the group was made: the listing says so and the average refuses rather than quietly
// averaging fewer positions.
func TestGroupWithADeletedMember(t *testing.T) {
	h, _, _ := startGroups(t)
	h.do("PUT", "/api/measure-groups/seat", `{"left":["pos-L1","pos-L2"]}`)
	if code, _ := h.do("DELETE", "/api/measure/pos-L2", ""); code != 200 {
		t.Fatal("delete failed")
	}
	_, out := h.do("GET", "/api/measure-groups", "")
	g := out["groups"].([]any)[0].(map[string]any)
	if m, _ := g["missing"].([]any); len(m) != 1 || m[0] != "pos-L2" {
		t.Fatalf("missing %v", g)
	}
	if code, out := h.do("GET", "/api/measure-groups/seat/average", ""); code != 409 {
		t.Fatalf("average with a member gone: %d %v", code, out)
	}
}

// A groups file that cannot be read is never overwritten: saves fail until it is fixed.
func TestUnreadableGroupsFileIsKept(t *testing.T) {
	root := t.TempDir()
	dir, path := filepath.Join(root, "m"), filepath.Join(root, "measurement-groups.json")
	storePositions(t, dir, []float64{1}, nil)
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir, GroupsPath: path})
	if code, _ := h.do("PUT", "/api/measure-groups/g", `{"left":["pos-L1"]}`); code != 500 {
		t.Fatalf("save over an unreadable file: %d", code)
	}
	if code, _ := h.do("GET", "/api/measure-groups", ""); code != 500 {
		t.Fatalf("listing an unreadable file: %d", code)
	}
	if b, _ := os.ReadFile(path); string(b) != "{not json" {
		t.Fatalf("file overwritten: %q", b)
	}
}

func TestRoomEQFromAGroup(t *testing.T) {
	h, _, _ := startGroups(t)
	h.do("PUT", "/api/measure-groups/seat", `{"left":["pos-L1","pos-L2","pos-L3"],"right":["pos-R1","pos-R2"]}`)
	code, out := h.do("POST", "/api/roomeq/preview", `{"group":"seat"}`)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, out)
	}
	sides := out["sides"].([]any)
	if len(sides) != 2 {
		t.Fatalf("sides %v", out)
	}
	for i, ch := range []string{"L", "R"} {
		sd := sides[i].(map[string]any)
		if sd["channel"] != ch || sd["group"] != "seat" {
			t.Fatalf("side %d: channel %v group %v", i, sd["channel"], sd["group"])
		}
		if m, _ := sd["members"].([]any); len(m) != 3-i {
			t.Fatalf("side %s members %v", ch, sd["members"])
		}
		bands, _ := sd["bands"].([]any)
		if len(bands) == 0 {
			t.Fatalf("side %s: no cuts from the averaged seat", ch)
		}
		for _, b := range bands {
			if bm := b.(map[string]any); bm["channel"] != ch || bm["dB"].(float64) >= 0 {
				t.Fatalf("band %v", bm)
			}
		}
		if pts, _ := sd["before"].([]any); len(pts) < 100 {
			t.Fatalf("before has %d points", len(pts))
		}
	}
	// The same sweep at every position averages to that sweep: the left cuts match the single-sweep proposal.
	_, single := h.do("POST", "/api/roomeq/preview", `{"left":"pos-L1"}`)
	sb := single["sides"].([]any)[0].(map[string]any)["bands"].([]any)
	gb := sides[0].(map[string]any)["bands"].([]any)
	f0 := func(v any) float64 { return v.(map[string]any)["Fc"].(float64) }
	if math.Abs(f0(sb[0])-f0(gb[0])) > 0.05*f0(sb[0]) {
		t.Errorf("biggest cut from the group %v, from the sweep %v", gb[0], sb[0])
	}

	for body, want := range map[string]int{
		`{"group":"seat","left":"pos-L1"}`:                                               400,
		`{"group":"none"}`:                                                               404,
		`{"group":"seat","average":{"method":"vector"}}`:                                 400,
		`{"group":"seat","average":{"centreWeight":0}}`:                                  400,
		`{"group":"seat","average":{"method":"db","normalize":"none","centreWeight":2}}`: 200,
		`{"left":"pos-L1","average":{"method":"db"}}`:                                    400, // averaging settings belong to a group
	} {
		if code, out := h.do("POST", "/api/roomeq/preview", body); code != want {
			t.Errorf("%s: %d %v, want %d", body, code, out, want)
		}
	}

	code, out = h.do("POST", "/api/roomeq/apply", `{"group":"seat"}`)
	if code != 200 {
		t.Fatalf("apply: %d %v", code, out)
	}
	if bands, _ := out["bands"].([]any); len(bands) == 0 || len(h.gw.Snapshot().PEQ) != len(bands) {
		t.Fatalf("applied bands %v, snapshot %v", out["bands"], h.gw.Snapshot().PEQ)
	}
}

// The EQ designer's settings work on a group as on one sweep: knee and tilt shape the target of the averaged
// proposal, and "bands" go on every position first, so what they already cut is not cut again while the positions'
// spread stays as it was. A group whose positions are one sweep proposes what that sweep does, bands or not.
func TestRoomEQFromAGroupTakesTheDesignerSettings(t *testing.T) {
	h, _, _ := startGroups(t)
	h.do("PUT", "/api/measure-groups/seat", `{"left":["pos-L1","pos-L2","pos-L3"],"right":["pos-R1","pos-R2"]}`)
	h.do("PUT", "/api/measure-groups/one", `{"left":["pos-L1"]}`)
	side := func(out map[string]any, i int) map[string]any { return out["sides"].([]any)[i].(map[string]any) }
	total := func(sd map[string]any) (s float64) {
		for _, b := range sd["bands"].([]any) {
			s -= b.(map[string]any)["dB"].(float64)
		}
		return s
	}
	code, out := h.do("POST", "/api/roomeq/preview", `{"group":"seat","roomGainDb":3,"kneeHz":80,"tiltDbPerOct":-0.5}`)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, out)
	}
	p := roomeq.Defaults()
	p.RoomGainDB, p.KneeHz, p.TiltDBPerOct = 3, 80, -0.5
	for _, x := range side(out, 0)["before"].([]any) {
		pt := x.(map[string]any)
		if want := roomeq.Target(p, pt["hz"].(float64)); math.Abs(pt["target"].(float64)-want) > 1e-9 {
			t.Fatalf("group point %v: target %v, want %v", pt, pt["target"], want)
		}
	}

	code, first := h.do("POST", "/api/roomeq/preview", `{"group":"seat"}`)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, first)
	}
	existing, _ := json.Marshal(side(first, 0)["bands"]) // left-only bands
	code, second := h.do("POST", "/api/roomeq/preview", `{"group":"seat","bands":`+string(existing)+`}`)
	if code != 200 {
		t.Fatalf("preview on top: %d %v", code, second)
	}
	if !(total(side(second, 0)) < total(side(first, 0))/2) {
		t.Errorf("left on top of %s still cuts %.1f dB (alone %.1f)", existing, total(side(second, 0)), total(side(first, 0)))
	}
	if total(side(second, 1)) != total(side(first, 1)) {
		t.Errorf("left-only bands changed the right proposal: %.1f vs %.1f", total(side(second, 1)), total(side(first, 1)))
	}
	b1, b2 := side(first, 0)["before"].([]any), side(second, 0)["before"].([]any)
	for i := range b1 {
		s1, _ := b1[i].(map[string]any)["spreadDb"].(float64)
		s2, _ := b2[i].(map[string]any)["spreadDb"].(float64)
		if math.Abs(s1-s2) > 0.15 {
			t.Fatalf("at %v Hz the spread went from %v to %v: the same EQ on every position cannot change it", b1[i].(map[string]any)["hz"], s1, s2)
		}
	}

	// One position: the group and the sweep share one front end (average.Spectrum on roomeq.Grid), so with the
	// bands too they agree exactly.
	_, g1 := h.do("POST", "/api/roomeq/preview", `{"group":"one","bands":`+string(existing)+`}`)
	_, s1 := h.do("POST", "/api/roomeq/preview", `{"left":"pos-L1","bands":`+string(existing)+`}`)
	for _, key := range []string{"bands", "levelDb", "before", "after"} {
		if !reflect.DeepEqual(side(g1, 0)[key], side(s1, 0)[key]) {
			t.Errorf("%s: group of one %v\nsweep %v", key, side(g1, 0)[key], side(s1, 0)[key])
		}
	}

	if code, _ := h.do("POST", "/api/roomeq/preview", `{"group":"seat","bands":[{"Fc":5,"dB":-3,"Q":1}]}`); code != 400 {
		t.Errorf("a band outside the limits: %d, want 400", code)
	}
	if code, _ := h.do("POST", "/api/roomeq/apply", `{"group":"seat","bands":[]}`); code != 400 {
		t.Errorf("apply with bands: %d, want 400", code)
	}
}
