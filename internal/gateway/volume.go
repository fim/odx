package gateway

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// volumeReq is an absolute target or a relative step.
type volumeReq struct {
	abs   *float64
	delta float64
}

func absolute(db float64) volumeReq    { return volumeReq{abs: &db} }
func relative(delta float64) volumeReq { return volumeReq{delta: delta} }

// commandedWindow is how long our own last command, rather than the pushed state, is the base for relative steps.
// Pushes lag writes by up to ~1 s on the real unit.
const commandedWindow = 2 * time.Second

// volumeCoalescer serialises Master volume writes. Requests that queue up behind an in-flight write are merged into
// one batch: only the latest target is sent, and every request in the batch gets that write's outcome (the applied
// value or its error). The stock UI floods the unit here; we never do.
type volumeCoalescer struct {
	timeout time.Duration
	// onApplied records each value the unit acknowledged, in send order and whether or not its requester is still
	// waiting (the unit's own push for it does not always come).
	onApplied func(db float64)

	mu        sync.Mutex
	pending   *volumeBatch // next write, still accepting requests
	inflight  *volumeBatch
	running   bool
	last      float64 // last applied value
	lastAt    time.Time
	lastValid bool
	// gen counts the ordinary requests (set): a hold reads it when it begins and writes only while it has not moved.
	gen uint64
	// cmd is what ordinary requests last asked for (waiting, in flight or applied); cmdKnown is false before the
	// first and after one that failed (nobody's intent was applied). A hold's own writes never touch it.
	cmd      float64
	cmdKnown bool
	// The same, readable without mu: the snapshot's mask reads them under the gateway's lock, which set's callers
	// take in the other order.
	agen   atomic.Uint64
	acmd   atomic.Uint64 // math.Float64bits
	aknown atomic.Bool
}

// publish mirrors gen/cmd/cmdKnown into the lock-free copies; v.mu held.
func (v *volumeCoalescer) publish() {
	v.acmd.Store(math.Float64bits(v.cmd))
	v.aknown.Store(v.cmdKnown)
	v.agen.Store(v.gen)
}

// asked is state without the lock: for the snapshot's mask.
func (v *volumeCoalescer) asked() (gen uint64, commanded float64, known bool) {
	return v.agen.Load(), math.Float64frombits(v.acmd.Load()), v.aknown.Load()
}

type volumeBatch struct {
	hold   bool // a hold's write and nobody else's (an ordinary request that joins the batch makes it theirs)
	target float64
	done   chan struct{}
	val    float64
	err    error
}

// set resolves req against the best-known current volume, queues it and waits for the write that carries it.
func (v *volumeCoalescer) set(ctx context.Context, req volumeReq, current func() float64, send func(context.Context, float64) (float64, error)) (float64, error) {
	v.mu.Lock()
	v.gen++
	target := v.base(current)
	if req.abs != nil {
		target = *req.abs
	} else {
		target += req.delta
	}
	if v.pending == nil {
		v.pending = &volumeBatch{done: make(chan struct{})}
	}
	b := v.pending
	b.target, b.hold = target, false
	v.cmd, v.cmdKnown = target, true
	v.publish()
	if !v.running {
		v.running = true
		go v.loop(send)
	}
	v.mu.Unlock()

	select {
	case <-b.done:
		return b.val, b.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// errHoldOverridden is setHold's answer once someone else has written the volume, or is about to.
var errHoldOverridden = errors.New("the volume was changed by someone else")

// generation is the count of ordinary requests so far: what a hold remembers when it begins.
func (v *volumeCoalescer) generation() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.gen
}

// state is the generation and the value ordinary requests last asked for, if one stands (none yet, or the last one
// failed: then nobody's intent is known and a hold keeps its own target): what a hold takes over when someone else
// sets the volume.
func (v *volumeCoalescer) state() (gen uint64, commanded float64, known bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.gen, v.cmd, v.cmdKnown
}

// setHold writes db for a hold that began at generation gen: the wireless output keeping Master where it was while
// the DEQX's streamer starts. It is refused, with nothing sent, once any ordinary request has been made since (the
// listener, a comparison or a playback owns the volume then), and it never replaces a request that is waiting: a
// hold only ever writes into silence.
func (v *volumeCoalescer) setHold(ctx context.Context, db float64, gen uint64, send func(context.Context, float64) (float64, error)) (float64, error) {
	v.mu.Lock()
	if v.gen != gen || v.pending != nil {
		v.mu.Unlock()
		return 0, errHoldOverridden
	}
	b := &volumeBatch{hold: true, target: db, done: make(chan struct{})}
	v.pending = b
	if !v.running {
		v.running = true
		go v.loop(send)
	}
	v.mu.Unlock()
	select {
	case <-b.done:
		return b.val, b.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// base is the volume a relative step starts from; v.mu must be held.
func (v *volumeCoalescer) base(current func() float64) float64 {
	switch {
	case v.pending != nil:
		return v.pending.target
	case v.inflight != nil:
		return v.inflight.target
	case v.lastValid && time.Since(v.lastAt) < commandedWindow:
		return v.last
	default:
		return current()
	}
}

func (v *volumeCoalescer) loop(send func(context.Context, float64) (float64, error)) {
	timeout := v.timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	for {
		v.mu.Lock()
		b := v.pending
		if b == nil {
			v.running = false
			v.mu.Unlock()
			return
		}
		v.pending, v.inflight = nil, b
		v.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		b.val, b.err = send(ctx, b.target)
		cancel()

		v.mu.Lock()
		v.inflight = nil
		if b.err == nil {
			v.last, v.lastAt, v.lastValid = b.val, time.Now(), true
		}
		if !b.hold && v.pending == nil { // the last word of the ordinary requests: what was applied, or nothing
			if v.cmdKnown = b.err == nil; v.cmdKnown {
				v.cmd = b.val
			}
			v.publish()
		}
		v.mu.Unlock()
		if b.err == nil && v.onApplied != nil {
			v.onApplied(b.val)
		}
		close(b.done)
	}
}
