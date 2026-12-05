package streamer

import (
	"context"
	"encoding/binary"
	"math"
	"sync"
	"time"
)

// ReferenceSeconds is how much of what the hub played the reference ring keeps.
const ReferenceSeconds = 30

// RefChunk is a stretch of what was sent to the output: both channels as full-scale ±1 floats at Rate, and At, when
// its first frame is heard as best the output knows (the time it was written plus the output's delay).
type RefChunk struct {
	Seq  int64 // counts chunks from 1; Since and Wait take the last one seen
	At   time.Time
	Rate int
	L, R []float32
	// Gap is how many frames (at Rate) of silence the output sent just before this chunk because it had run dry: a
	// cutout, too short for the stamps to show.
	Gap int64
}

// Seconds is the chunk's length.
func (c RefChunk) Seconds() float64 { return float64(len(c.L)) / float64(c.Rate) }

// Reference is the ring of what the hub sent to its output, after any attenuation: what the speakers were asked to
// play, for the live measurement to compare a microphone against. Safe for concurrent use.
type Reference struct {
	keep time.Duration

	mu     sync.Mutex
	chunks []RefChunk
	held   time.Duration
	seq    int64
	notify chan struct{} // closed and replaced on every Add
}

// NewReference makes a ring holding the last keep of audio.
func NewReference(keep time.Duration) *Reference {
	return &Reference{keep: keep, notify: make(chan struct{})}
}

// Add appends s32le interleaved stereo frames at rate, first heard at at.
func (r *Reference) Add(rate int, pcm []byte, at time.Time) { r.AddAfter(rate, pcm, at, 0) }

// AddAfter is Add for a chunk heard after gap frames of silence the output sent because it had run dry.
func (r *Reference) AddAfter(rate int, pcm []byte, at time.Time, gap int64) {
	n := len(pcm) / 8
	if n == 0 || rate <= 0 {
		return
	}
	c := RefChunk{At: at, Rate: rate, L: make([]float32, n), R: make([]float32, n), Gap: max(gap, 0)}
	for i := 0; i < n; i++ {
		c.L[i] = float32(float64(int32(binary.LittleEndian.Uint32(pcm[8*i:]))) / (1 << 31))
		c.R[i] = float32(float64(int32(binary.LittleEndian.Uint32(pcm[8*i+4:]))) / (1 << 31))
	}
	d := time.Duration(n) * time.Second / time.Duration(rate)
	r.mu.Lock()
	r.seq++
	c.Seq = r.seq
	r.chunks = append(r.chunks, c)
	r.held += d
	for len(r.chunks) > 1 {
		first := time.Duration(len(r.chunks[0].L)) * time.Second / time.Duration(r.chunks[0].Rate)
		if r.held-first < r.keep {
			break
		}
		r.held -= first
		r.chunks[0] = RefChunk{}
		r.chunks = r.chunks[1:]
	}
	close(r.notify)
	r.notify = make(chan struct{})
	r.mu.Unlock()
}

// Seq is the last chunk's number: pass it to Since or Wait to get only what comes after now.
func (r *Reference) Seq() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seq
}

// Since returns the chunks after seq still held (0: everything held), oldest first, and the last one's number. The
// chunks are shared: read, do not write.
func (r *Reference) Since(seq int64) ([]RefChunk, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.since(seq), r.seq
}

func (r *Reference) since(seq int64) []RefChunk {
	for i, c := range r.chunks {
		if c.Seq > seq {
			return append([]RefChunk(nil), r.chunks[i:]...)
		}
	}
	return nil
}

// Wait is Since, blocking until there is something after seq or ctx ends.
func (r *Reference) Wait(ctx context.Context, seq int64) ([]RefChunk, int64, error) {
	for {
		r.mu.Lock()
		out, last, ch := r.since(seq), r.seq, r.notify
		r.mu.Unlock()
		if len(out) > 0 {
			return out, last, nil
		}
		select {
		case <-ctx.Done():
			return nil, last, ctx.Err()
		case <-ch:
		}
	}
}

// Timeline lays the reference's chunks on one continuous clock at a fixed rate, for an analysis that runs at that
// rate (the live measurement's 48 kHz): chunks at another rate are resampled, and where the hub played nothing (a
// pause, a stall, the gap between sessions) the timeline is silent for as long. Sample k of the timeline is what was
// heard at Start + k/Rate, within the output's knowledge of its own delay. Not safe for concurrent use.
type Timeline struct {
	rate  int
	start time.Time
	n     int64 // samples produced
	rs    *resampler
}

// timelineSlack is how far a chunk's stamp may run ahead of the timeline before the gap is filled with silence:
// stamps jitter by the output's buffering, and a join that is in fact continuous must stay sample-exact.
const timelineSlack = 150 * time.Millisecond

// NewTimeline starts a timeline at start.
func NewTimeline(rate int, start time.Time) *Timeline {
	return &Timeline{rate: rate, start: start}
}

// Feed adds a chunk and returns the timeline's next samples: silence up to the chunk if it starts later than the
// timeline has reached, then the chunk at the timeline's rate. Audio stamped before the timeline's start is dropped.
func (t *Timeline) Feed(c RefChunk) (l, r []float32) {
	if len(c.L) == 0 || c.Rate <= 0 {
		return nil, nil
	}
	end := c.At.Add(time.Duration(float64(len(c.L)) / float64(c.Rate) * float64(time.Second)))
	if !end.After(t.start) {
		return nil, nil
	}
	if t.rs != nil && t.rs.from != c.Rate {
		t.rs = nil
	}
	want := int64(math.Round(c.At.Sub(t.start).Seconds() * float64(t.rate)))
	slack := int64(timelineSlack.Seconds() * float64(t.rate))
	if c.Gap > 0 {
		// A cutout the output counted: silent for exactly as long, whatever the stamps say.
		gap := int64(math.Round(float64(c.Gap) * float64(t.rate) / float64(c.Rate)))
		l, r = make([]float32, gap), make([]float32, gap)
		t.n += gap
		t.rs = nil
	} else if gap := want - t.n; gap > slack {
		l, r = make([]float32, gap), make([]float32, gap)
		t.n += gap
		t.rs = nil // not continuous with what came before
	}
	cl, cr := c.L, c.R
	if c.Rate != t.rate {
		if t.rs == nil {
			t.rs = newResampler(c.Rate, t.rate)
		}
		cl, cr = t.rs.write(c.L, c.R)
	}
	t.n += int64(len(cl))
	return append(l, cl...), append(r, cr...)
}

// resampler converts a stereo stream between rates with a windowed-sinc interpolator, band-limited to the lower
// rate's Nyquist frequency: a streaming one, keeping its position and history across writes, with no added delay
// beyond the samples it must wait for (half the kernel).
type resampler struct {
	from, to int
	step     float64 // input samples per output sample
	fc       float64 // cutoff relative to the input's Nyquist
	half     int     // kernel half-width in input samples
	l, r     []float32
	base     int64   // input index of l[0]
	pos      float64 // input position of the next output sample
}

const resampleZeros = 16 // zero crossings each side

func newResampler(from, to int) *resampler {
	rs := &resampler{from: from, to: to, step: float64(from) / float64(to), fc: math.Min(1, float64(to)/float64(from))}
	rs.half = int(math.Ceil(resampleZeros / rs.fc))
	return rs
}

func (rs *resampler) write(l, r []float32) (ol, or []float32) {
	rs.l, rs.r = append(rs.l, l...), append(rs.r, r...)
	end := rs.base + int64(len(rs.l))
	for {
		c := int64(math.Floor(rs.pos))
		if c+int64(rs.half)+1 >= end {
			break
		}
		var sl, sr float64
		for k := c - int64(rs.half) + 1; k <= c+int64(rs.half); k++ {
			if k < rs.base {
				continue // before the stream: silence
			}
			x := (float64(k) - rs.pos) * rs.fc
			w := 0.5 + 0.5*math.Cos(math.Pi*x/resampleZeros) // Hann over the kernel
			if x < -resampleZeros || x > resampleZeros {
				continue
			}
			g := rs.fc * sinc(x) * w
			sl += g * float64(rs.l[k-rs.base])
			sr += g * float64(rs.r[k-rs.base])
		}
		ol, or = append(ol, float32(sl)), append(or, float32(sr))
		rs.pos += rs.step
	}
	if drop := int64(math.Floor(rs.pos)) - int64(rs.half) - rs.base; drop > 0 {
		rs.l = append([]float32(nil), rs.l[drop:]...)
		rs.r = append([]float32(nil), rs.r[drop:]...)
		rs.base += drop
	}
	return ol, or
}

func sinc(x float64) float64 {
	if math.Abs(x) < 1e-9 {
		return 1
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}
