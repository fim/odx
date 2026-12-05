package live

import (
	"math"
	"math/cmplx"
	"reflect"
	"testing"
)

// A browser's microphone that goes away (the page left, the phone locked) leaves the gateway feeding the recording
// digital silence, so its sample clock keeps pace with what plays. The track is loud all the while: the engine must
// neither learn from the zeros (they would drag the averages down) nor take them for an alignment, and must find the
// music again when a microphone returns, at whatever new latency it has.
func TestDigitalSilenceInTheRecordingIsNotAnalysed(t *testing.T) {
	ref := pink(70*fs, 5, 0, 0)
	eq := peakEQ(1000, 6, 1.4)
	const n = 66 * fs
	before := room(ref, eq.run, 0.5, 1.7*fs, 0, -70, n)
	// The microphone that comes back hears the room 0.2 s later on the recording's clock (a new AudioContext, a new
	// buffer): the old alignment no longer holds.
	after := room(ref, eq.run, 0.5, 1.9*fs, 0, -70, n)
	capt := make([]float64, n)
	copy(capt[:20*fs], before[:20*fs])
	// 20–30 s: the filler's exact zeros.
	copy(capt[30*fs:], after[30*fs:])

	e, err := New(Config{FS: fs, Inputs: 1, RealignEvery: 1}, [][]float32{ref})
	if err != nil {
		t.Fatal(err)
	}
	e.SetState("a")
	feed(e, capt[:20*fs], 960)
	if !e.Status().Locked {
		t.Fatalf("not locked before the gap: %+v", e.Status())
	}
	g := DefaultGrid()
	snapA, secsA, _ := e.Snapshot("a", g)
	liveA := e.Live(g)
	blocksA := e.Status().Blocks
	if secsA < 10 {
		t.Fatalf("only %.1f s averaged before the gap", secsA)
	}

	feed(e, capt[20*fs:30*fs], 960)
	snapB, secsB, _ := e.Snapshot("a", g)
	if secsB != secsA || e.Status().Blocks != blocksA {
		t.Fatalf("the zeros were analysed: %.2f s → %.2f s, %d → %d blocks", secsA, secsB, blocksA, e.Status().Blocks)
	}
	if !reflect.DeepEqual(snapA, snapB) || !reflect.DeepEqual(liveA, e.Live(g)) {
		t.Fatal("the zeros changed the averages")
	}
	if e.Status().Locked {
		t.Fatalf("still locked after 10 s of a silent recording: %+v", e.Status())
	}

	feed(e, capt[30*fs:], 960)
	st := e.Status()
	if !st.Locked || math.Abs(st.OffsetSeconds-1.9) > 0.001 {
		t.Fatalf("not locked on the returned microphone at 1.9 s: %+v", st)
	}
	snapC, secsC, _ := e.Snapshot("a", g)
	if secsC < secsA+15 {
		t.Fatalf("%.1f s averaged after the microphone returned, want at least 15 more than %.1f", secsC, secsA)
	}
	for _, c := range []Curves{snapC, e.Live(g)} {
		for i, f := range c.Hz {
			if f < 60 || f > 12000 {
				continue
			}
			want := 20*math.Log10(cmplx.Abs(eq.at(f))) - 6.02
			if d := c.Sides[0].DB[i] - want; math.Abs(d) > 0.5 {
				t.Errorf("%.0f Hz: %.2f dB, want %.2f", f, c.Sides[0].DB[i], want)
			}
		}
	}
}
