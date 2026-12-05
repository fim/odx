package measure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fim/odx/internal/jrpc"
)

// Chirper drives the unit's measurement server (wss :9000, open only in setup mode): it plays a sweep on one output or
// a whole side, records the microphone and returns the impulse response, in the order the stock setup app uses
// (docs/API-MAP.md §12.2).
//
// Two rules hold regardless of the request. The tweeter outputs (6, 7) are never swept and never listed for the
// measurement filter: DEQX's own "tweeter protection" writes an empty file, so nothing else protects them. And a
// whole-side sweep (-1 left, -2 right) must name the outputs the measurement filter goes on, so what plays is explicit.
type Chirper struct {
	conn *jrpc.Conn
	fs   int
	poll time.Duration

	mu   sync.Mutex
	busy bool
}

// Options adjusts Open.
type Options struct {
	InsecureTLS  bool          // accept the unit's self-signed certificate
	PollInterval time.Duration // threadRunning polling; the stock app uses 1 s
}

// Request is one sweep.
type Request struct {
	// Channel is the output to play, 0–5, or -1 (every left output) / -2 (every right output).
	Channel int
	// Filter, when set, is written to the unit's measurement filter (fir-measure) on FilterChannels before the
	// sweep: a speaker's correction for an in-room measurement, or a unit impulse for a plain one. Nil wipes the
	// measurement filter, which is what the stock app does before a single-driver sweep.
	Filter         []float32
	FilterChannels []int
}

// Stage is where a sweep is.
type Stage string

const (
	StagePrepare Stage = "prepare" // clearing old data, writing the measurement filter
	StagePlay    Stage = "play"    // the sweep is sounding
	StageCompute Stage = "compute" // the unit is extracting the impulse response
)

var (
	// ErrRefused marks a request the rules above reject before anything reaches the unit.
	ErrRefused = errors.New("measure: refused")
	// ErrBusy marks a sweep requested while another is running.
	ErrBusy = errors.New("measure: a sweep is already running")
)

const (
	maxTaps      = 4096
	sweepTimeout = 40 * time.Second // threadRunning stayed true 11.5–12.5 s live
	computeWait  = 60 * time.Second // computeAndGetImpulsemodel took 10.6–11.1 s live
	resultTaps   = 16000
	maxPlayCh    = 8
)

// Open connects to the measurement server and reads its sample rate.
func Open(ctx context.Context, url string, opts Options) (*Chirper, error) {
	conn, err := jrpc.DialWith(ctx, url, nil, jrpc.DialOptions{InsecureTLS: opts.InsecureTLS})
	if err != nil {
		return nil, err
	}
	c := &Chirper{conn: conn, poll: opts.PollInterval}
	if c.poll <= 0 {
		c.poll = time.Second
	}
	var maxCh int
	var delay float64
	for _, q := range []struct {
		method string
		into   any
	}{{"ChirpRecorder.getFS", &c.fs}, {"ChirpRecorder.getMaxPlayCh", &maxCh}, {"PlayRecordProcessEmbedded.getDefaultDelay", &delay}} {
		raw, err := conn.Call(ctx, q.method)
		if err != nil {
			conn.Close()
			return nil, err
		}
		if err := json.Unmarshal(raw, q.into); err != nil {
			conn.Close()
			return nil, fmt.Errorf("measure: %s: %w", q.method, err)
		}
	}
	if c.fs <= 0 || maxCh != maxPlayCh {
		conn.Close()
		return nil, fmt.Errorf("measure: unexpected server: fs %d, %d play channels", c.fs, maxCh)
	}
	return c, nil
}

// FS is the measurement sample rate.
func (c *Chirper) FS() int { return c.fs }

// Done is closed when the connection ends.
func (c *Chirper) Done() <-chan struct{} { return c.conn.Done() }

// Close ends the connection.
func (c *Chirper) Close() { c.conn.Close() }

// Sweep runs one measurement. progress, if non-nil, is told each stage as it starts. Cancelling ctx stops the sweep
// on the unit.
func (c *Chirper) Sweep(ctx context.Context, r Request, progress func(Stage)) (*Impulse, error) {
	if err := Check(r); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.busy {
		c.mu.Unlock()
		return nil, ErrBusy
	}
	c.busy = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.busy = false
		c.mu.Unlock()
	}()
	report := func(s Stage) {
		if progress != nil {
			progress(s)
		}
	}

	report(StagePrepare)
	var running bool
	if err := c.call(ctx, &running, "ChirpRecorder.running"); err != nil {
		return nil, err
	}
	if running {
		return nil, ErrBusy // someone else's sweep; it is not ours to stop
	}
	if err := c.play(ctx, r, report); err != nil {
		// Whatever the unit had started, or was about to, must not keep sounding with nobody watching: a cancel
		// that lands between run and the first poll would otherwise leave a 12 s sweep playing.
		c.stop()
		return nil, err
	}

	report(StageCompute)
	cctx, cancel := context.WithTimeout(ctx, computeWait)
	defer cancel()
	raw, err := c.conn.Call(cctx, "PlayRecordProcessEmbedded.computeAndGetImpulsemodel", maxPlayCh, resultTaps)
	if err != nil {
		return nil, err
	}
	return ParseResult(raw, r.Channel, c.fs)
}

// play prepares the unit for r, starts the sweep and returns when it has finished sounding.
func (c *Chirper) play(ctx context.Context, r Request, report func(Stage)) error {
	if err := c.call(ctx, nil, "PlayRecordProcessEmbedded.zeroH", Row(r.Channel)); err != nil {
		return err
	}
	if r.Filter == nil {
		if err := c.call(ctx, nil, "FilterManager.wipeFIRMeasure"); err != nil {
			return err
		}
	} else {
		doc, _ := json.Marshal(map[string]json.RawMessage{
			"hSm":  BlobJSON(EncodeBlob(make([]float32, len(r.Filter)), c.fs)),
			"hInv": BlobJSON(EncodeBlob(r.Filter, c.fs)),
		})
		if err := c.call(ctx, nil, "FilterManager.saveFile2", "fir-measure", string(doc), csv(r.FilterChannels)); err != nil {
			return err
		}
	}
	var rc int
	if err := c.call(ctx, &rc, "ChirpRecorderBase.setPlayCh", r.Channel); err != nil {
		return err
	}
	if rc < 0 {
		return fmt.Errorf("measure: setPlayCh(%d) returned %d", r.Channel, rc)
	}

	report(StagePlay)
	if err := c.call(ctx, &rc, "ChirpRecorder.run"); err != nil {
		return err
	}
	if rc < 0 {
		return fmt.Errorf("measure: run returned %d", rc)
	}
	deadline := time.Now().Add(sweepTimeout)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.poll):
		}
		var running bool
		if err := c.call(ctx, &running, "ChirpRecorder.threadRunning"); err != nil {
			return err
		}
		if !running {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("measure: the sweep did not finish in time")
		}
	}
}

// stop asks the unit to end a running sweep; best effort, on a fresh context because the caller's may be done.
func (c *Chirper) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = c.conn.Call(ctx, "ChirpRecorder.stop")
}

func (c *Chirper) call(ctx context.Context, into any, method string, args ...any) error {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err := c.conn.Call(cctx, method, args...)
	if err != nil {
		return err
	}
	if into == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("measure: %s: %w", method, err)
	}
	return nil
}

// Check applies the rules above to r without touching the unit, so a caller can refuse a request before it even
// connects. Sweep calls it too.
func Check(r Request) error {
	switch {
	case r.Channel == 6 || r.Channel == 7:
		return fmt.Errorf("%w: output %d is a tweeter output and is never swept", ErrRefused, r.Channel)
	case r.Channel < -2 || r.Channel > 7:
		return fmt.Errorf("%w: output %d is not 0–5, -1 (left) or -2 (right)", ErrRefused, r.Channel)
	case r.Channel < 0 && r.Filter == nil:
		return fmt.Errorf("%w: a whole-side sweep needs a measurement filter and the outputs it goes on", ErrRefused)
	case r.Filter != nil && len(r.FilterChannels) == 0:
		return fmt.Errorf("%w: a measurement filter needs the outputs it goes on", ErrRefused)
	case r.Filter != nil && len(r.Filter) > maxTaps:
		return fmt.Errorf("%w: measurement filter has %d taps, at most %d", ErrRefused, len(r.Filter), maxTaps)
	}
	for _, ch := range r.FilterChannels {
		if ch == 6 || ch == 7 {
			return fmt.Errorf("%w: output %d is a tweeter output and never carries the measurement filter", ErrRefused, ch)
		}
		if ch < 0 || ch > 7 {
			return fmt.Errorf("%w: output %d outside 0–5", ErrRefused, ch)
		}
	}
	return nil
}

func csv(chs []int) string {
	s := make([]string, len(chs))
	for i, ch := range chs {
		s[i] = strconv.Itoa(ch)
	}
	return strings.Join(s, ",")
}
