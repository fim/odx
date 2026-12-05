package gateway_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/measure/measuretest"
)

func startMeasuring(t *testing.T, dir string) (*harness, *measuretest.Fake) {
	t.Helper()
	fm := measuretest.New(t)
	h := startWith(t, newFakeUnit(t), gateway.Config{MeasureURL: fm.URL(), DataDir: dir, SetupResync: 50 * time.Millisecond, MeasurePoll: 10 * time.Millisecond})
	return h, fm
}

func (h *harness) raw(method, path string) (int, http.Header, []byte) {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.http.URL+path, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

func TestSweepNeedsSetupModeAndAQuietLevel(t *testing.T) {
	h, fm := startMeasuring(t, "")
	if code, body := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"left"}`); code != 409 {
		t.Fatalf("sweep outside setup mode: %d %v", code, body)
	}
	h.do("POST", "/api/setup", `{"on":true}`)
	// Setup mode drops Master to -98 without a push; the gateway learns it at the SetupResync re-read.
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == "setup" && s.VolumeDB == -98 })
	// -20 dB is the ceiling for a sweep; -10 must be refused before anything reaches the unit.
	if code, body := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-10,"name":"loud"}`); code != 400 {
		t.Fatalf("loud sweep: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/api/measure/sweep", `{"channel":7,"levelDb":-32,"name":"tweeter"}`); code != 400 {
		t.Fatalf("tweeter sweep: %d", code)
	}
	if n := len(fm.Methods()); n != 0 {
		t.Fatalf("refused sweeps reached the measurement server: %v", fm.Methods())
	}
	if v := h.gw.Snapshot().VolumeDB; v != -98 {
		t.Fatalf("Master changed to %v by a refused sweep", v)
	}
}

func TestSweepRunsStoresAndExports(t *testing.T) {
	dir := t.TempDir()
	h, fm := startMeasuring(t, dir)
	h.do("POST", "/api/setup", `{"on":true}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == "setup" })

	code, m := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"left"}`)
	if code != 200 {
		t.Fatalf("sweep: %d %v", code, m)
	}
	id, _ := m["id"].(string)
	if id == "" || m["name"] != "left" || m["channel"] != 2.0 || m["levelDb"] != -32.0 {
		t.Fatalf("measurement view %v", m)
	}
	an, _ := m["analysis"].(map[string]any)
	if an["peakIndex"] != 2.0 || an["polarity"] != -1.0 {
		t.Fatalf("analysis %v", an)
	}
	if _, has := m["h"]; has {
		t.Fatal("the sweep reply must not carry the raw impulse")
	}
	if resp, _ := m["response"].([]any); len(resp) == 0 {
		t.Fatal("no gated response in the sweep reply")
	}
	if v := h.gw.Snapshot().VolumeDB; v != -32 {
		t.Fatalf("Master is %v, the sweep should have set -32", v)
	}
	if fm.Runs() != 1 {
		t.Fatalf("%d runs on the unit", fm.Runs())
	}

	code, st := h.do("GET", "/api/measure", "")
	list, _ := st["measurements"].([]any)
	if code != 200 || st["setup"] != true || st["connected"] != true || st["running"] != false || len(list) != 1 || st["maxSweepDb"] != -20.0 {
		t.Fatalf("status %v", st)
	}
	code, one := h.do("GET", "/api/measure/"+id+"?gate=4", "")
	if hh, _ := one["h"].([]any); code != 200 || len(hh) != 8 {
		t.Fatalf("get: %d %v", code, one)
	}
	code, hdr, wav := h.raw("GET", "/api/measure/"+id+"/wav")
	if code != 200 || hdr.Get("Content-Type") != "audio/wav" || !bytes.HasPrefix(wav, []byte("RIFF")) {
		t.Fatalf("wav: %d %s %q", code, hdr.Get("Content-Type"), wav[:min(4, len(wav))])
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*.json")); len(files) != 1 {
		t.Fatalf("stored files %v", files)
	}
	// The raw mic period and chirp are kept beside it, for re-deriving the impulse later.
	var raw struct{ Mic, Chirp []float64 }
	if b, err := os.ReadFile(filepath.Join(dir, id+".raw")); err != nil || json.Unmarshal(b, &raw) != nil || len(raw.Mic) != 8 || len(raw.Chirp) != 8 {
		t.Fatalf("raw companion: %v %+v", err, raw)
	}

	if code, _ := h.do("DELETE", "/api/measure/"+id, ""); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*")); len(files) != 0 {
		t.Fatalf("files not removed: %v", files)
	}
	if code, _ := h.do("GET", "/api/measure/"+id, ""); code != 404 {
		t.Fatalf("deleted measurement still served: %d", code)
	}

	h.do("POST", "/api/setup", `{"on":false}`)
	for i := 0; i < 100 && fm.Srv.Clients() != 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if fm.Srv.Clients() != 0 {
		t.Fatal("leaving setup mode did not close the measurement connection")
	}
}

func TestOnlyOneSweepAtATimeAndStop(t *testing.T) {
	h, fm := startMeasuring(t, "")
	fm.PollsPerRun = 1000
	h.do("POST", "/api/setup", `{"on":true}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == "setup" })
	done := make(chan int, 1)
	go func() {
		code, _ := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"a"}`)
		done <- code
	}()
	// Wait until the unit is actually playing: a stop before that cancels the claim without anything to stop.
	for i := 0; i < 200; i++ {
		_, st := h.do("GET", "/api/measure", "")
		if st["stage"] == "play" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code, _ := h.do("POST", "/api/measure/sweep", `{"channel":3,"levelDb":-32,"name":"b"}`); code != 409 {
		t.Fatalf("second sweep: %d", code)
	}
	if code, _ := h.do("POST", "/api/measure/stop", ""); code != 200 {
		t.Fatalf("stop: %d", code)
	}
	if code := <-done; code == 200 {
		t.Fatal("a stopped sweep reported success")
	}
	if !fm.Stopped() {
		t.Fatal("stop did not reach the unit")
	}
	_, st := h.do("GET", "/api/measure", "")
	if st["running"] != false {
		t.Fatalf("still running after stop: %v", st)
	}
}

func TestMeasurementsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	h, _ := startMeasuring(t, dir)
	h.do("POST", "/api/setup", `{"on":true}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == "setup" })
	if code, _ := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"kept"}`); code != 200 {
		t.Fatalf("sweep: %d", code)
	}
	h2, _ := startMeasuring(t, dir)
	_, st := h2.do("GET", "/api/measure", "")
	list, _ := st["measurements"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "kept" {
		t.Fatalf("after restart: %v", st)
	}
}

func TestADataDirThatCannotBeWrittenIsReported(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(bad, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h, _ := startMeasuring(t, filepath.Join(bad, "sub")) // a file where a directory must be
	h.do("POST", "/api/setup", `{"on":true}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == "setup" })
	code, body := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"x"}`)
	if code == 200 {
		t.Fatalf("a measurement that could not be saved was reported as success: %v", body)
	}
	if msg := fmt.Sprint(body["error"]); msg == "" {
		t.Fatal("no error message")
	}
}

// Between claiming the hub and engaging the unit, the API must already say a sweep is running: a second sweep is
// refused and a stop reaches it, so a client driving its state from `running` would otherwise be lied to.
func TestASweepCountsAsRunningFromTheMomentItIsClaimed(t *testing.T) {
	h, fm := startMeasuring(t, "")
	fm.PollsPerRun = 1000
	h.do("POST", "/api/setup", `{"on":true}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == "setup" && s.VolumeDB == -98 })
	go h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"a"}`)
	var st map[string]any
	for i := 0; i < 200; i++ {
		_, st = h.do("GET", "/api/measure", "")
		if st["running"] == true {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st["running"] != true || st["stage"] == "" {
		t.Fatalf("claimed sweep not reported: %v", st)
	}
	h.do("POST", "/api/measure/stop", "")
}

// A corrupt file keeps its name: a later sweep landing on the same ID must not overwrite it.
func TestAFileThatFailedToLoadIsNeverOverwritten(t *testing.T) {
	dir := t.TempDir()
	h, _ := startMeasuring(t, dir)
	h.do("POST", "/api/setup", `{"on":true}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == "setup" })
	code, m := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"first"}`)
	if code != 200 {
		t.Fatalf("sweep: %d %v", code, m)
	}
	id := m["id"].(string)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	h2, _ := startMeasuring(t, dir)
	h2.do("POST", "/api/setup", `{"on":true}`)
	h2.waitFor(func(s gateway.Snapshot) bool { return s.Source == "setup" })
	// The new gateway loaded nothing from the broken file; a sweep in the same second would reuse its ID.
	code, m2 := h2.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"second"}`)
	if code != 200 {
		t.Fatalf("second sweep: %d %v", code, m2)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, id+".json")); string(b) != "{broken" {
		t.Fatalf("the unreadable file was overwritten: %q", b)
	}
}
