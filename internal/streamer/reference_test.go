package streamer

import (
	"context"
	"encoding/binary"
	"math"
	"testing"
	"time"
)

func silence(frames int) []byte { return make([]byte, 8*frames) }

func TestTheReferenceKeepsOnlyTheLastStretch(t *testing.T) {
	r := NewReference(time.Second)
	t0 := time.Now()
	for i := 0; i < 30; i++ { // 3 s in 100 ms chunks
		r.Add(48000, silence(4800), t0.Add(time.Duration(i)*100*time.Millisecond))
	}
	chunks, last := r.Since(0)
	if last != 30 {
		t.Fatalf("last %d", last)
	}
	var held float64
	for _, c := range chunks {
		held += c.Seconds()
	}
	if held < 0.999 || held > 1.11 {
		t.Fatalf("%.2f s held of a 1 s ring", held)
	}
	if chunks[len(chunks)-1].Seq != 30 {
		t.Fatal("the newest chunk is not the last")
	}
	if got, _ := r.Since(28); len(got) != 2 || got[0].Seq != 29 {
		t.Fatalf("since 28: %d chunks", len(got))
	}
	if got, _ := r.Since(30); len(got) != 0 {
		t.Fatalf("since the last: %d chunks", len(got))
	}
}

func TestWaitReturnsWhatArrives(t *testing.T) {
	r := NewReference(time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	if _, _, err := r.Wait(ctx, r.Seq()); err == nil {
		t.Fatal("Wait returned with nothing added")
	}
	cancel()
	go func() {
		time.Sleep(20 * time.Millisecond)
		r.Add(44100, silence(441), time.Now())
	}()
	chunks, last, err := r.Wait(context.Background(), 0)
	if err != nil || len(chunks) != 1 || last != 1 {
		t.Fatalf("wait: %d chunks, last %d, %v", len(chunks), last, err)
	}
}

func chunkOf(rate int, at time.Time, n int, f func(i int) float64) RefChunk {
	c := RefChunk{At: at, Rate: rate, L: make([]float32, n), R: make([]float32, n)}
	for i := range c.L {
		c.L[i] = float32(f(i))
		c.R[i] = -c.L[i]
	}
	return c
}

func TestTheTimelineIsContinuousAndSilentAcrossGaps(t *testing.T) {
	t0 := time.Now()
	tl := NewTimeline(48000, t0)
	ramp := func(first int) func(int) float64 { return func(i int) float64 { return float64(first+i) / 1e6 } }
	// Heard 250 ms after the timeline starts: silence first.
	l, r := tl.Feed(chunkOf(48000, t0.Add(250*time.Millisecond), 4800, ramp(0)))
	if len(l) != 12000+4800 || l[11999] != 0 || l[12000] != 0 || l[12001] != float32(1/1e6) || r[12001] != -l[12001] {
		t.Fatalf("first chunk: %d samples", len(l))
	}
	// The next chunk's stamp jitters by 40 ms: it still joins sample-exactly.
	l, _ = tl.Feed(chunkOf(48000, t0.Add(390*time.Millisecond), 4800, ramp(4800)))
	if len(l) != 4800 || l[0] != float32(4800/1e6) {
		t.Fatalf("a jittered join added %d samples", len(l)-4800)
	}
	// A pause: the next chunk is heard a second after the last one ended.
	l, _ = tl.Feed(chunkOf(48000, t0.Add(1450*time.Millisecond), 480, ramp(0)))
	if want := 1450*48 - (12000 + 9600); len(l) != want+480 || l[want-1] != 0 || l[want+1] != float32(1/1e6) {
		t.Fatalf("after a pause: %d samples, want %d of silence first", len(l), want)
	}
	// Audio heard before the timeline began is not part of it.
	tl2 := NewTimeline(48000, t0)
	if l, _ := tl2.Feed(chunkOf(48000, t0.Add(-time.Second), 4800, ramp(0))); len(l) != 0 {
		t.Fatalf("%d samples from before the start", len(l))
	}
}

// tone feeds seconds of a sine at hz and rate through a timeline at 48 kHz in uneven chunks.
func tone(t *testing.T, rate int, hz, seconds float64) []float32 {
	t.Helper()
	t0 := time.Now()
	tl := NewTimeline(48000, t0)
	var out []float32
	total := int(seconds * float64(rate))
	for i, n := 0, 0; i < total; i += n {
		n = min(1000+i%777, total-i)
		first := i
		c := chunkOf(rate, t0.Add(time.Duration(float64(i)/float64(rate)*float64(time.Second))), n, func(k int) float64 {
			return 0.5 * math.Sin(2*math.Pi*hz*float64(first+k)/float64(rate))
		})
		l, _ := tl.Feed(c)
		out = append(out, l...)
	}
	return out
}

func TestTheTimelineResamplesWithoutMovingOrColouringTheSignal(t *testing.T) {
	for _, rate := range []int{44100, 88200, 96000, 192000} {
		got := tone(t, rate, 1000, 0.5)
		if n := len(got); n < 23000 || n > 24000 {
			t.Fatalf("%d Hz: %d samples for 0.5 s", rate, n)
		}
		var worst float64
		for i := 2000; i < len(got)-100; i++ { // past the start-up transient
			want := 0.5 * math.Sin(2*math.Pi*1000*float64(i)/48000)
			worst = math.Max(worst, math.Abs(float64(got[i])-want))
		}
		if worst > 1e-3 { // −54 dB re the tone: the timing and the level both hold
			t.Errorf("%d Hz → 48 kHz: a 1 kHz tone is off by %.2g", rate, worst)
		}
	}
}

func TestDownsamplingRemovesWhatWouldAlias(t *testing.T) {
	got := tone(t, 96000, 30000, 0.3) // above the 48 kHz timeline's Nyquist: it would fold to 18 kHz
	var peak float64
	for _, v := range got[2000:] {
		peak = math.Max(peak, math.Abs(float64(v)))
	}
	if peak > 0.005 { // −40 dB re the tone
		t.Fatalf("a 30 kHz tone leaks through at %.3g", peak)
	}
}

func TestReferenceSamplesAreFullScaleFloats(t *testing.T) {
	r := NewReference(time.Second)
	b := make([]byte, 8)
	binary.LittleEndian.PutUint32(b, 0x80000000)
	binary.LittleEndian.PutUint32(b[4:], 0x40000000)
	r.Add(48000, b, time.Now())
	c, _ := r.Since(0)
	if c[0].L[0] != -1 || c[0].R[0] != 0.5 {
		t.Fatalf("samples %v %v", c[0].L[0], c[0].R[0])
	}
}

// A cutout (the output ran dry and sent silence) is shorter than the jitter of the stamps, so the stamps cannot show
// it. The chunk that follows says how much silence was heard before it, and the timeline is silent for exactly that
// long: without it the reference ran ahead of what the speakers played by the cutout, and the live measurement lost
// its alignment (seen 2026-11-14 on a 20 ms cutout).
func TestTheTimelineIsSilentForExactlyACutout(t *testing.T) {
	t0 := time.Now()
	tl := NewTimeline(48000, t0)
	ramp := func(first int) func(int) float64 { return func(i int) float64 { return float64(first+i+1) / 1e6 } }
	l, _ := tl.Feed(chunkOf(48000, t0, 4800, ramp(0)))
	if len(l) != 4800 {
		t.Fatalf("first chunk: %d samples", len(l))
	}
	c := chunkOf(48000, t0.Add(120*time.Millisecond), 4800, ramp(4800)) // 20 ms late: within the stamps' jitter
	c.Gap = 960
	l, _ = tl.Feed(c)
	if len(l) != 960+4800 || l[959] != 0 || l[960] != float32(4801/1e6) {
		t.Fatalf("after a 20 ms cutout: %d samples, want 960 of silence first", len(l))
	}
	// At another rate the cutout is as long in time: 20 ms of a 96 kHz stream is 960 samples of the timeline too.
	tl2 := NewTimeline(48000, t0)
	tl2.Feed(chunkOf(96000, t0, 9600, ramp(0)))
	c = chunkOf(96000, t0.Add(120*time.Millisecond), 9600, ramp(0))
	c.Gap = 1920
	before := tl2.n
	tl2.Feed(c)
	if got := tl2.n - before; got < 960+4800-64 || got > 960+4800+64 {
		t.Fatalf("a 96 kHz chunk after a 20 ms cutout added %d samples, want about %d", got, 960+4800)
	}
}
