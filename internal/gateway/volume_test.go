package gateway

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// burst starts one write, holds it in flight, queues the given targets behind it, then releases and collects results.
func burst(t *testing.T, c *volumeCoalescer, send func(context.Context, float64) (float64, error), release chan struct{}, targets ...float64) ([]float64, []error) {
	t.Helper()
	vals, errs := make([]float64, len(targets)+1), make([]error, len(targets)+1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		vals[0], errs[0] = c.set(context.Background(), absolute(-40), func() float64 { return -50 }, send)
	}()
	time.Sleep(20 * time.Millisecond)
	for i, tg := range targets {
		wg.Add(1)
		go func(i int, tg float64) {
			defer wg.Done()
			vals[i+1], errs[i+1] = c.set(context.Background(), absolute(tg), func() float64 { return -50 }, send)
		}(i, tg)
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	wg.Wait()
	return vals, errs
}

func TestCoalescerSendsOnlyTheLatestOfABurst(t *testing.T) {
	var c volumeCoalescer
	var mu sync.Mutex
	var sent []float64
	release := make(chan struct{})
	send := func(_ context.Context, db float64) (float64, error) {
		mu.Lock()
		sent = append(sent, db)
		first := len(sent) == 1
		mu.Unlock()
		if first {
			<-release
		}
		return db + 0.25, nil // pretend the unit quantised it
	}
	vals, errs := burst(t, &c, send, release, -39, -38, -37, -36)
	if len(sent) != 2 || sent[0] != -40 || sent[1] != -36 {
		t.Fatalf("sent = %v, want [-40 -36]", sent)
	}
	for i := 1; i < len(vals); i++ {
		if errs[i] != nil || vals[i] != -35.75 {
			t.Fatalf("request %d got %v, %v; want the applied value -35.75", i, vals[i], errs[i])
		}
	}
}

func TestCoalescerSupersededRequestsShareTheWinnersError(t *testing.T) {
	var c volumeCoalescer
	release := make(chan struct{})
	first := true
	boom := errors.New("refused")
	send := func(_ context.Context, db float64) (float64, error) {
		if first {
			first = false
			<-release
			return db, nil
		}
		return 0, boom
	}
	_, errs := burst(t, &c, send, release, -39, 5)
	if !errors.Is(errs[1], boom) || !errors.Is(errs[2], boom) {
		t.Fatalf("errs = %v; superseded requests must report the failed winner", errs)
	}
}

func TestCoalescerDeltaBuildsOnLastCommanded(t *testing.T) {
	var c volumeCoalescer
	var sent []float64
	send := func(_ context.Context, db float64) (float64, error) { sent = append(sent, db); return db, nil }
	cur := func() float64 { return -30 } // the push has not landed yet
	for i := 0; i < 3; i++ {
		if _, err := c.set(context.Background(), relative(1), cur, send); err != nil {
			t.Fatal(err)
		}
	}
	if len(sent) != 3 || sent[2] != -27 {
		t.Fatalf("sent = %v, want [-29 -28 -27]", sent)
	}
}

func TestAppliedWriteIsConfirmedEvenIfTheRequesterLeft(t *testing.T) {
	var mu sync.Mutex
	var confirmed []float64
	c := volumeCoalescer{onApplied: func(db float64) { mu.Lock(); confirmed = append(confirmed, db); mu.Unlock() }}
	got := func() []float64 { mu.Lock(); defer mu.Unlock(); return append([]float64(nil), confirmed...) }
	release := make(chan struct{})
	send := func(_ context.Context, db float64) (float64, error) { <-release; return db, nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _, _ = c.set(ctx, absolute(-30), func() float64 { return -40 }, send); close(done) }()
	time.Sleep(20 * time.Millisecond)
	cancel() // the browser gave up
	<-done
	close(release) // ...but the unit applies the write
	deadline := time.Now().Add(time.Second)
	for len(got()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if c := got(); len(c) != 1 || c[0] != -30 {
		t.Fatalf("confirmed = %v, want [-30]", c)
	}
}

// A hold (the wireless output keeping Master where it was while the DEQX's streamer starts) writes only while
// nobody else has: any ordinary write since the hold began, or one waiting to be sent, is the listener's (or a
// comparison's, or a playback's) and the hold steps aside rather than putting its own value over it.
func TestAHoldWriteStepsAsideForAnyoneElsesWrite(t *testing.T) {
	var c volumeCoalescer
	var mu sync.Mutex
	var sent []float64
	send := func(_ context.Context, db float64) (float64, error) {
		mu.Lock()
		sent = append(sent, db)
		mu.Unlock()
		return db, nil
	}
	cur := func() float64 { return -40 }
	gen := c.generation()
	if _, err := c.setHold(context.Background(), -40.5, gen, send); err != nil {
		t.Fatalf("an undisturbed hold write: %v", err)
	}
	if c.generation() != gen {
		t.Fatal("a hold's own write counted as someone else's")
	}
	// The listener turns it down.
	if _, err := c.set(context.Background(), absolute(-50), cur, send); err != nil {
		t.Fatal(err)
	}
	if _, err := c.setHold(context.Background(), -40, gen, send); !errors.Is(err, errHoldOverridden) {
		t.Fatalf("a hold write after the listener's: %v, want errHoldOverridden", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 || sent[1] != -50 {
		t.Fatalf("sent %v: the hold wrote over the listener's -50", sent)
	}
}

// A listener's write waiting behind one in flight is never replaced by a hold's.
func TestAHoldWriteNeverReplacesAWriteThatIsWaiting(t *testing.T) {
	var c volumeCoalescer
	release := make(chan struct{})
	var mu sync.Mutex
	var sent []float64
	send := func(_ context.Context, db float64) (float64, error) {
		mu.Lock()
		sent = append(sent, db)
		first := len(sent) == 1
		mu.Unlock()
		if first {
			<-release
		}
		return db, nil
	}
	gen := c.generation()
	done := make(chan error, 2)
	go func() { _, err := c.setHold(context.Background(), -40.5, gen, send); done <- err }() // in flight, held
	time.Sleep(20 * time.Millisecond)
	go func() {
		_, err := c.set(context.Background(), absolute(-55), func() float64 { return -40 }, send)
		done <- err
	}() // waiting behind it
	time.Sleep(20 * time.Millisecond)
	if _, err := c.setHold(context.Background(), -40, gen, send); !errors.Is(err, errHoldOverridden) {
		t.Fatalf("hold write with the listener's waiting: %v, want errHoldOverridden", err)
	}
	close(release)
	<-done
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 || sent[1] != -55 {
		t.Fatalf("sent %v, want the hold's first write then the listener's -55", sent)
	}
}
