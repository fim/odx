// Package measuretest is an in-process fake of the unit's measurement server (wss :9000), as recorded on
// 2026-11-08 (docs/API-MAP.md §12.2), for tests.
package measuretest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/fim/odx/internal/jrpc/jrpctest"
)

// Fake serves over TLS with a self-signed certificate, like the unit.
type Fake struct {
	Srv *jrpctest.Server

	mu      sync.Mutex
	playCh  int
	running bool
	polls   int
	// PollsPerRun is how many threadRunning calls answer true after each run. Default 2.
	PollsPerRun int
	stopped     bool
	runs        int
}

// New starts the fake. Channel 2's sweep returns fixtures/measure-result-small.json; every other channel comes back
// silent.
func New(t testing.TB) *Fake {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(here), "..", "..", "..", "fixtures", "measure-result-small.json"))
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ Result json.RawMessage }
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatal(err)
	}
	f := &Fake{PollsPerRun: 2}
	f.Srv = jrpctest.NewTLS(t, map[string]jrpctest.Method{
		"ChirpRecorder.getFS":                       func([]json.RawMessage) (any, error) { return 48000, nil },
		"ChirpRecorder.getMaxPlayCh":                func([]json.RawMessage) (any, error) { return 8, nil },
		"PlayRecordProcessEmbedded.getDefaultDelay": func([]json.RawMessage) (any, error) { return 0.003, nil },
		"ChirpRecorder.running": func([]json.RawMessage) (any, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.running, nil
		},
		"PlayRecordProcessEmbedded.zeroH": func([]json.RawMessage) (any, error) { return nil, nil },
		"FilterManager.wipeFIRMeasure":    func([]json.RawMessage) (any, error) { return nil, nil },
		"FilterManager.saveFile2":         func([]json.RawMessage) (any, error) { return nil, nil },
		"ChirpRecorderBase.setPlayCh": func(args []json.RawMessage) (any, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			_ = json.Unmarshal(args[0], &f.playCh)
			return 0, nil
		},
		"ChirpRecorder.run": func([]json.RawMessage) (any, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.running, f.runs, f.polls = true, f.runs+1, 0
			return 0, nil
		},
		"ChirpRecorder.threadRunning": func([]json.RawMessage) (any, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.polls++
			if f.polls > f.PollsPerRun {
				f.running = false
			}
			return f.running, nil
		},
		"ChirpRecorder.stop": func([]json.RawMessage) (any, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.stopped, f.running = true, false
			return 0, nil
		},
		"PlayRecordProcessEmbedded.computeAndGetImpulsemodel": func([]json.RawMessage) (any, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.playCh != 2 {
				return map[string]any{"error": 0, "mics": make([][]float64, 8), "h": make([][]float64, 8)}, nil
			}
			return env.Result, nil
		},
	})
	return f
}

// URL is the wss:// address.
func (f *Fake) URL() string { return f.Srv.URL }

// Methods lists the methods called so far, without the logging ones.
func (f *Fake) Methods() []string {
	var out []string
	for _, c := range f.Srv.Calls() {
		if !strings.HasPrefix(c.Method, "StatusReport.") {
			out = append(out, c.Method)
		}
	}
	return out
}

// Stopped reports whether ChirpRecorder.stop was called.
func (f *Fake) Stopped() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopped
}

// Runs counts ChirpRecorder.run calls.
func (f *Fake) Runs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs
}
