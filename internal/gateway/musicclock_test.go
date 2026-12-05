package gateway_test

import (
	"sync"
	"testing"
	"time"
)

// musicClock is the fake world's time for the live tests: the fake streamer's position, the room microphone's
// samples, the page pushing the browser's microphone and the gateway's own music clock (Config.MusicClock) all
// read it. It runs at real time, but stands still while anything holding it is behind: the gateway's live engine
// more than musicLead behind its microphone, or a page not yet having pushed what the clock says has played.
//
// Against the wall clock, a loaded -race run (the whole suite at once) left the live engine at a fraction of real
// time while the fake track ran on and ended with the music the test needed still queued, so the tests failed under
// load and never alone. Paced so, how much music the engine has heard by any point of the track is a property of the
// test, not of the machine; a slow machine only makes the music slower.
type musicClock struct {
	mu    sync.Mutex
	now   time.Time
	holds map[int]func() bool
	next  int
}

const (
	// musicLead is how far behind the music the engine (or a page) may fall before the music waits for it.
	musicLead = 500 * time.Millisecond
	// musicStep is the most the clock moves at once: a clock whose goroutine was starved slows, it does not leap (a
	// leap jolts the fake speakers' and the hub's stamps against each other, and a stream measurement reads it).
	musicStep = 20 * time.Millisecond
)

func newMusicClock(t *testing.T) *musicClock {
	c := &musicClock{now: time.Now(), holds: map[int]func() bool{}}
	stop, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(stop); <-done })
	go func() {
		defer close(done)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		last := time.Now()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			// The time spent asking the holds (one waits on the engine's lock while it works) never counts: the clock
			// moves by what passed before the question, and only if nothing holds it.
			asked := time.Now()
			held := c.held()
			dt := min(asked.Sub(last), musicStep)
			last = time.Now()
			if held {
				continue
			}
			c.mu.Lock()
			c.now = c.now.Add(dt)
			c.mu.Unlock()
		}
	}()
	return c
}

// Now is the music's time. A nil clock is the wall clock.
func (c *musicClock) Now() time.Time {
	if c == nil {
		return time.Now()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// fn is Now as a function value, nil for a nil clock (the wall clock, to whoever takes it).
func (c *musicClock) fn() func() time.Time {
	if c == nil {
		return nil
	}
	return c.Now
}

// hold stops the clock whenever behind says so, until released.
func (c *musicClock) hold(behind func() bool) (release func()) {
	if c == nil {
		return func() {}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.next
	c.next++
	c.holds[id] = behind
	return func() {
		c.mu.Lock()
		delete(c.holds, id)
		c.mu.Unlock()
	}
}

func (c *musicClock) held() bool {
	c.mu.Lock()
	hs := make([]func() bool, 0, len(c.holds))
	for _, h := range c.holds {
		hs = append(hs, h)
	}
	c.mu.Unlock()
	for _, h := range hs {
		if h() {
			return true
		}
	}
	return false
}

// sleep waits until d of music has played. The wall-clock bound only catches a clock that never moves again.
func (c *musicClock) sleep(t *testing.T, d time.Duration) {
	t.Helper()
	until := c.Now().Add(d)
	for deadline := time.Now().Add(2 * time.Minute); c.Now().Before(until); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the music did not play %v in 2 minutes", d)
		}
	}
}
