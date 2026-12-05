package gateway

import (
	"time"

	"github.com/fim/odx/internal/media"
	"github.com/fim/odx/internal/writes"
)

// WriteRoutes is the class table, each route's classes as a Set, for the external tests.
var WriteRoutes = func() map[string]writes.Set {
	out := make(map[string]writes.Set, len(writeRoutes))
	for r, cs := range writeRoutes {
		out[r] = writes.Only(cs...)
	}
	return out
}()

// LiveBacklog is how far the running live session's engine is behind its microphone: the blocks its reader holds
// and, with the browser's microphone, what that pipe has queued. 0 when none runs. Tests pace their fake music by it.
func (g *Gateway) LiveBacklog() time.Duration {
	g.live.mu.Lock()
	ls := g.live.cur // not the last one: it dropped what it held when it ended
	g.live.mu.Unlock()
	if ls == nil {
		return 0
	}
	read := ls.read.Load()
	ls.mu.Lock()
	written := ls.captured
	ls.mu.Unlock()
	behind := float64(read)/media.Rate - written
	if ls.mic != nil {
		behind += float64(ls.mic.pipe.Queued()) / media.Rate
	}
	return time.Duration(max(behind, 0) * float64(time.Second))
}

// WaitStreamerHold blocks until the wireless output's hold on Master has ended (at once when none has begun): the
// hold's goroutine is gone then and writes nothing more. While it runs, the unit reads half a dB below the held
// value between a nudge's two writes, so a test compares Master with what was held only after this.
func (g *Gateway) WaitStreamerHold() { g.str.hold.wait() }

// VolumeRequests is how many ordinary volume requests (the listener's, a comparison's, a playback's; never a
// hold's own writes) the gateway has taken so far.
func (g *Gateway) VolumeRequests() uint64 { return g.vol.generation() }

// ControlHeld reports whether the stale-Control hold of an acknowledged Control write is in force.
func ControlHeld(g *Gateway) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.controlHold.stale >= 0
}
