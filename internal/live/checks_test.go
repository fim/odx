package live

import (
	"testing"
)

// Status counts the alignment checks made against music (Checks, refused ones included) and the times a held lock
// was lost to checks that kept failing (Losses): what a verdict on the lock's steadiness needs. A quiet passage that
// drops the lock is not a loss.
func TestStatusCountsChecksAndLosses(t *testing.T) {
	ref := pink(40*fs, 3, 7, 0.4)
	capt := room(ref, func(x []float64) []float64 { return x }, 0.5, 0.4*fs, 20, -70, 30*fs)
	e, _ := New(Config{FS: fs, Inputs: 1}, [][]float32{ref})
	feed(e, capt, 960)
	st := e.Status()
	if !st.Locked || st.Checks < 10 || st.Checks < st.Points || st.Rejected > st.Checks || st.Losses != 0 {
		t.Fatalf("a steady lock: %+v", st)
	}

	// The recording jumps to music the track does not hold where the lock predicts it (a skip): the checks fail
	// until the lock is lost.
	other := pink(40*fs, 77, 0, 0)
	jump := room(other, func(x []float64) []float64 { return x }, 0.5, 0, 0, -70, 12*fs)
	feed(e, jump, 960)
	if st := e.Status(); st.Losses < 1 || st.Rejected < maxBadRealigns {
		t.Fatalf("after a skip: %+v", st)
	}

	// Quiet: the lock is dropped, but that is not a loss.
	q := pink(120*fs, 51, 0, 0)
	for i := 6 * fs; i < 100*fs; i++ {
		q[i] = 0
	}
	e2, _ := New(Config{FS: fs, Inputs: 1}, [][]float32{q})
	feed(e2, room(q, func(x []float64) []float64 { return x }, 0.5, 0.3*fs, 0, -70, 98*fs), 960)
	if st := e2.Status(); st.Losses != 0 {
		t.Fatalf("a quiet passage counted as a loss: %+v", st)
	}
}
