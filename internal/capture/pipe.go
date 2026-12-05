package capture

import (
	"errors"
	"io"
	"sync"
)

var (
	// ErrPipeClosed: a push to a pipe that has ended; the samples are dropped.
	ErrPipeClosed = errors.New("capture: the stream has ended")
	// ErrOverrun: the reader fell the whole buffer behind the pushes. The stream ends rather than dropping samples:
	// a gap would shift the recording against what played, and a measurement must not hide that.
	ErrOverrun = errors.New("capture: the recording fell too far behind the microphone's samples")
)

// Pipe is a Stream fed by pushes: a microphone elsewhere (the browser viewing the page) whose samples arrive over
// the network. Mono, full scale ±1, at the rate it was made with.
type Pipe struct {
	rate int
	dev  Device
	max  int

	mu    sync.Mutex
	buf   []float64
	ended bool
	err   error // what Read returns once buf is drained
	wake  chan struct{}
	done  chan struct{}
}

// NewPipe returns an empty pipe holding at most max samples the reader has not taken.
func NewPipe(dev Device, rate, max int) *Pipe {
	return &Pipe{rate: rate, dev: dev, max: max, wake: make(chan struct{}, 1), done: make(chan struct{})}
}

func (p *Pipe) Rate() int      { return p.rate }
func (p *Pipe) Device() Device { return p.dev }

// Done is closed once the stream has ended: by the reader (Close), the sender (End) or an overrun.
func (p *Pipe) Done() <-chan struct{} { return p.done }

// Push queues samples for the reader (copied). After the end it drops them and returns ErrPipeClosed; a push that
// does not fit ends the stream with ErrOverrun (what was queued before it is still read).
func (p *Pipe) Push(x []float64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return ErrPipeClosed
	}
	if len(p.buf)+len(x) > p.max {
		p.endLocked(ErrOverrun)
		return ErrOverrun
	}
	p.buf = append(p.buf, x...)
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return nil
}

// End is the sender finishing: Read returns what is queued, then err (io.EOF when nil). Only the first end counts.
func (p *Pipe) End(err error) {
	if err == nil {
		err = io.EOF
	}
	p.mu.Lock()
	p.endLocked(err)
	p.mu.Unlock()
}

func (p *Pipe) endLocked(err error) {
	if p.ended {
		return
	}
	p.ended, p.err = true, err
	close(p.done)
}

// Queued is how many samples were pushed and not yet read: how far the reader is behind the sender.
func (p *Pipe) Queued() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.buf)
}

// Read takes the next samples, blocking until some arrive or the stream ends.
func (p *Pipe) Read(x []float64) (int, error) {
	if len(x) == 0 {
		return 0, nil
	}
	for {
		p.mu.Lock()
		if len(p.buf) > 0 {
			n := copy(x, p.buf)
			if n == len(p.buf) {
				p.buf = p.buf[:0]
			} else {
				p.buf = p.buf[n:]
			}
			p.mu.Unlock()
			return n, nil
		}
		if p.ended {
			err := p.err
			p.mu.Unlock()
			return 0, err
		}
		p.mu.Unlock()
		select {
		case <-p.wake:
		case <-p.done:
		}
	}
}

// Close is the reader finishing: what is queued is dropped, Read returns io.EOF and later pushes are dropped.
func (p *Pipe) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf = nil
	if !p.ended {
		p.endLocked(io.EOF)
	} else {
		p.err = io.EOF
	}
	return nil
}
