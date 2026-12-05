package measure_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/jrpc/jrpctest"
	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/measure/measuretest"
)

func open(t *testing.T, f *measuretest.Fake) *measure.Chirper {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := measure.Open(ctx, f.URL(), measure.Options{PollInterval: 10 * time.Millisecond, InsecureTLS: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestSweepFollowsTheRecordedSequence(t *testing.T) {
	f := measuretest.New(t)
	c := open(t, f)
	if c.FS() != 48000 {
		t.Fatalf("fs %d", c.FS())
	}
	var stages []measure.Stage
	im, err := c.Sweep(context.Background(), measure.Request{Channel: 2}, func(s measure.Stage) { stages = append(stages, s) })
	if err != nil {
		t.Fatal(err)
	}
	if im.Channel != 2 || im.H[2] != -0.5 {
		t.Fatalf("wrong impulse %+v", im)
	}
	want := []string{
		"ChirpRecorder.running", "PlayRecordProcessEmbedded.zeroH", "FilterManager.wipeFIRMeasure",
		"ChirpRecorderBase.setPlayCh", "ChirpRecorder.run",
		"ChirpRecorder.threadRunning", "ChirpRecorder.threadRunning", "ChirpRecorder.threadRunning",
		"PlayRecordProcessEmbedded.computeAndGetImpulsemodel",
	}
	got := f.Methods()[3:] // after getFS, getMaxPlayCh, getDefaultDelay at open
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("sequence\n got %v\nwant %v", got, want)
	}
	if len(stages) < 3 || stages[0] != measure.StagePrepare || stages[len(stages)-1] != measure.StageCompute {
		t.Fatalf("stages %v", stages)
	}
}

func TestSweepWithAFilterWritesFirMeasureForTheListedOutputs(t *testing.T) {
	f := measuretest.New(t)
	c := open(t, f)
	_, err := c.Sweep(context.Background(), measure.Request{Channel: -1, Filter: measure.UnitImpulse(4096), FilterChannels: []int{2}}, nil)
	if err == nil {
		t.Fatal("the fixture has no row 0; a silent result must be an error")
	}
	var save *jrpctest.Call
	for _, call := range f.Srv.Calls() {
		if call.Method == "FilterManager.saveFile2" {
			call := call
			save = &call
		}
	}
	if save == nil {
		t.Fatal("saveFile2 not called")
	}
	var name, body, chs string
	_ = json.Unmarshal(save.Args[0], &name)
	_ = json.Unmarshal(save.Args[1], &body)
	_ = json.Unmarshal(save.Args[2], &chs)
	if name != "fir-measure" || chs != "2" {
		t.Fatalf("saveFile2(%q, …, %q)", name, chs)
	}
	var doc struct{ HSm, HInv []uint8 }
	if err := json.Unmarshal([]byte(body), &doc); err != nil || len(doc.HInv) != 12+4*4096 || len(doc.HSm) != 12+4*4096 {
		t.Fatalf("fir-measure document: %v hInv %d hSm %d", err, len(doc.HInv), len(doc.HSm))
	}
	for _, m := range f.Methods() {
		if m == "FilterManager.wipeFIRMeasure" {
			t.Fatal("a filtered sweep must not also wipe fir-measure")
		}
	}
}

func TestSweepRefusesTweeterOutputsAndWholeSideWithoutAFilter(t *testing.T) {
	f := measuretest.New(t)
	c := open(t, f)
	for _, r := range []measure.Request{
		{Channel: 6}, {Channel: 7},
		{Channel: 2, Filter: measure.UnitImpulse(4096), FilterChannels: []int{2, 7}},
		{Channel: -1}, {Channel: -2},
		{Channel: 8}, {Channel: -3},
		{Channel: 2, Filter: make([]float32, 5000), FilterChannels: []int{2}},
	} {
		if _, err := c.Sweep(context.Background(), r, nil); !errors.Is(err, measure.ErrRefused) {
			t.Errorf("%+v: got %v, want ErrRefused", r, err)
		}
	}
	if n := len(f.Methods()); n != 3 {
		t.Fatalf("refused requests reached the unit: %v", f.Methods()[3:])
	}
}

func TestSweepRefusesWhileOneIsRunningAndStopsOnCancel(t *testing.T) {
	f := measuretest.New(t)
	f.PollsPerRun = 1000
	c := open(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.Sweep(ctx, measure.Request{Channel: 2}, nil)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	if _, err := c.Sweep(context.Background(), measure.Request{Channel: 3}, nil); !errors.Is(err, measure.ErrBusy) {
		t.Fatalf("second sweep: %v, want ErrBusy", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled sweep returned %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if !f.Stopped() {
		t.Fatal("cancel did not stop the chirp on the unit")
	}
}
