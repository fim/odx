package gateway

import "time"

// HoldSweepForTest claims the measurement hub as a running sweep does, and returns how to release it.
func (g *Gateway) HoldSweepForTest() (release func()) {
	if _, ok := g.measure.begin(); !ok {
		panic("a sweep is already running")
	}
	return g.measure.end
}

// SetRestoreClockForTest replaces the wall clock the restore point's watchdog reads (its age, a sleep of the machine).
func (g *Gateway) SetRestoreClockForTest(now func() time.Time) {
	g.rp.mu.Lock()
	defer g.rp.mu.Unlock()
	g.rp.now = now
}

// SetRestoreMaxAgeForTest sets how old a restore point may be for the watchdog to put it back by itself.
func (g *Gateway) SetRestoreMaxAgeForTest(d time.Duration) {
	g.rp.mu.Lock()
	defer g.rp.mu.Unlock()
	g.rp.maxAge = d
}
