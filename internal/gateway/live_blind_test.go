package gateway_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/media"
)

// During a blind comparison the live measurement keys its states by the contender's label and names nothing else;
// after the reveal the same states say what played.
func TestLiveDuringABlindComparisonHidesWhatPlaysUntilTheReveal(t *testing.T) {
	// The music is paced to the live engine (musicClock): against the wall clock a loaded -race run could end the
	// track before the engine had heard the second contender.
	clock := newMusicClock(t)
	st := newFakeStreamerOn(t, clock)
	music := t.TempDir()
	writeTrack(t, filepath.Join(music, "pink.wav"), 14)
	h := startCompareWith(t, gateway.Config{VolumioURL: st.srv.URL, Music: &media.Library{Root: music}, CalDir: t.TempDir(),
		Capture: room(st, 0.5, 0.25, 3*time.Millisecond), PlayPoll: 50 * time.Millisecond, PlayStartTimeout: 3 * time.Second,
		SetupResync: 100 * time.Millisecond, LiveMinStoreSeconds: 1, MusicClock: clock.Now})
	paceLive(clock, h.gw)
	id := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"bass"}]}`)
	sel(t, h, id, "1")
	if code, out := h.do("POST", "/api/live", `{"path":"pink.wav","side":"L"}`); code != 409 {
		t.Fatalf("live without the comparison's say: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/live", fmt.Sprintf(`{"path":"pink.wav","side":"L","compare":%q,"volumeDb":-30}`, id)); code != 400 {
		t.Fatalf("a volume during the comparison: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/live", fmt.Sprintf(`{"path":"pink.wav","side":"L","compare":%q}`, id)); code != 200 {
		t.Fatalf("live: %d %v", code, out)
	}
	clock.sleep(t, 6*time.Second) // of the 14 s track: the rest is the second contender's
	sel(t, h, id, "2")
	h.waitForLong(func(s gateway.Snapshot) bool { return s.Activity == nil }, 2*time.Minute)
	_, _, body := h.raw("GET", "/api/live/snapshots")
	text := string(body)
	for _, leak := range []string{"flat", "loud", "bass"} {
		if strings.Contains(text, leak) {
			t.Fatalf("the live view names %q during the blind test: %s", leak, text[:min(len(text), 600)])
		}
	}
	for _, want := range []string{"Contender 1", "Contender 2"} {
		if !strings.Contains(text, want) {
			t.Fatalf("no %q in %s", want, text[:min(len(text), 600)])
		}
	}
	if code, _ := h.do("POST", "/api/compare/"+id+"/end", `{}`); code != 200 {
		t.Fatal("end")
	}
	_, _, body = h.raw("GET", "/api/live")
	if text := string(body); !strings.Contains(text, "flat") || !strings.Contains(text, "loud") {
		t.Fatalf("not revealed after the end: %s", text[:min(len(text), 600)])
	}
}
