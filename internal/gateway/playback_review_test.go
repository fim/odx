package gateway_test

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
)

// fakeDecoder is an ffmpeg stand-in that writes a mark file when run and emits two seconds of quiet stereo f32le.
func fakeDecoder(t *testing.T) (bin, ran string) {
	t.Helper()
	dir := t.TempDir()
	raw := filepath.Join(dir, "raw")
	if err := os.WriteFile(raw, make([]byte, 8*96000), 0o644); err != nil {
		t.Fatal(err)
	}
	ran = filepath.Join(dir, "ran")
	bin = filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\necho run >> '" + ran + "'\ncat '" + raw + "'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, ran
}

// A music request refused because the streamer is busy runs no ffmpeg and leaves the cached track alone.
func TestARefusedMusicRequestDecodesNothing(t *testing.T) {
	bin, ran := fakeDecoder(t)
	r := startPlayback(t, func(c *gateway.Config, _ *fakeStreamer) { c.Music.FFmpeg = bin })
	writeTrack(t, filepath.Join(r.music, "a.wav"), 2)
	if err := os.WriteFile(filepath.Join(r.music, "b.flac"), []byte("fLaC"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := r.do("POST", "/api/play", `{"kind":"music","path":"a.wav"}`); code != 200 {
		t.Fatalf("play a: %d %v", code, out)
	}
	if code, out := r.do("POST", "/api/play", `{"kind":"music","path":"b.flac"}`); code != 409 {
		t.Fatalf("play b while a plays: %d %v", code, out)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("ffmpeg ran for a request the busy streamer refused")
	}
	if _, st := r.do("GET", "/api/play", ""); st["cachedTrack"] != "a.wav" {
		t.Fatalf("cached track %v", st["cachedTrack"])
	}
	r.do("POST", "/api/play/stop", `{}`)
	// The session that decoded it is over: the track is dropped.
	if _, st := r.do("GET", "/api/play", ""); st["cachedTrack"] != nil {
		t.Fatalf("cached track %v after the end", st["cachedTrack"])
	}
}

// A live start that fails after decoding drops the track it decoded.
func TestAFailedLiveStartDropsItsTrack(t *testing.T) {
	r := startPlayback(t, func(_ *gateway.Config, st *fakeStreamer) { st.refuse = true })
	writeTrack(t, filepath.Join(r.music, "a.wav"), 4)
	if code, out := r.do("POST", "/api/live", `{"path":"a.wav","side":"L"}`); code < 400 {
		t.Fatalf("live: %d %v", code, out)
	}
	if _, st := r.do("GET", "/api/play", ""); st["cachedTrack"] != nil {
		t.Fatalf("cached track %v after a failed start", st["cachedTrack"])
	}
}

// During a comparison a test signal's level is the listener's base: Master is that plus the option's offset, so
// the level match holds; afterwards Master is what the comparison had.
func TestDuringAComparisonATestSignalKeepsTheLevelMatch(t *testing.T) {
	st := newFakeStreamer(t)
	h := startCompareWith(t, gateway.Config{VolumioURL: st.srv.URL, PlayPoll: 50 * time.Millisecond, PlayStartTimeout: 3 * time.Second, SetupResync: 100 * time.Millisecond})
	id := create(t, h, flatLoud) // B ("loud") plays 3 dB down
	played := sel(t, h, id, "B")
	before := h.gw.Snapshot()
	offset := played["masterDb"].(float64) - played["baseDb"].(float64)
	if math.Abs(offset+3) > 0.6 {
		t.Fatalf("offset %v", offset)
	}
	body := fmt.Sprintf(`{"kind":"noise","levelDb":-40,"compare":%q,"noise":{"fs":48000,"seconds":30,"levelDb":-20,"from":20,"to":20000}}`, id)
	if code, out := h.do("POST", "/api/play", body); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	if got := h.gw.Snapshot().VolumeDB; math.Abs(got-(-40+offset)) > 0.26 {
		t.Fatalf("Master %v during the noise, want base -40 plus the offset %v", got, offset)
	}
	h.do("POST", "/api/play/stop", `{}`)
	h.waitForLong(func(s gateway.Snapshot) bool { return s.VolumeDB == before.VolumeDB }, 3*time.Second)
	// Above the cap once the offset is added: refused, naming the Master it would need.
	code, out := h.do("POST", "/api/play", fmt.Sprintf(`{"kind":"noise","levelDb":-20,"compare":%q}`, id))
	if code != 422 || !strings.Contains(fmt.Sprint(out["error"]), "cap") {
		t.Fatalf("over the cap: %d %v", code, out)
	}
}
