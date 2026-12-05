package slimproto

import (
	"context"
	"io"
	"sync"
)

// streamBuf is the player's stream buffer: the undecoded bytes between the server's HTTP stream and the decoder.
// A full buffer holds the fetch back (so the server is paced by playback, as with any Squeezebox); its fullness is
// what STAT reports.
type streamBuf struct {
	mu      sync.Mutex
	cond    *sync.Cond
	ring    []byte
	r, n    int
	eof     bool
	err     error
	aborted bool
}

func newStreamBuf(size int) *streamBuf {
	b := &streamBuf{ring: make([]byte, size)}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *streamBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	done := 0
	for len(p) > 0 {
		for b.n == len(b.ring) && !b.aborted {
			b.cond.Wait()
		}
		if b.aborted {
			return done, io.ErrClosedPipe
		}
		w := (b.r + b.n) % len(b.ring)
		k := copy(b.ring[w:min(len(b.ring), w+len(b.ring)-b.n)], p)
		b.n += k
		done += k
		p = p[k:]
		b.cond.Broadcast()
	}
	return done, nil
}

func (b *streamBuf) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.n == 0 && !b.eof && !b.aborted {
		b.cond.Wait()
	}
	if b.aborted {
		return 0, io.ErrClosedPipe
	}
	if b.n == 0 {
		if b.err != nil {
			return 0, b.err
		}
		return 0, io.EOF
	}
	k := copy(p, b.ring[b.r:min(len(b.ring), b.r+b.n)])
	b.r = (b.r + k) % len(b.ring)
	b.n -= k
	b.cond.Broadcast()
	return k, nil
}

// CloseWrite ends the stream: readers get what is buffered, then err (io.EOF when nil).
func (b *streamBuf) CloseWrite(err error) {
	b.mu.Lock()
	if !b.eof {
		b.eof, b.err = true, err
	}
	b.mu.Unlock()
	b.cond.Broadcast()
}

// Abort drops everything and fails blocked and later calls: the track was stopped.
func (b *streamBuf) Abort() {
	b.mu.Lock()
	b.aborted = true
	b.mu.Unlock()
	b.cond.Broadcast()
}

func (b *streamBuf) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.n
}

// failed is the error of a stream that ended without delivering anything still unread.
func (b *streamBuf) failed() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.eof && b.n == 0 {
		return b.err
	}
	return nil
}

// waitFill blocks until the buffer holds n bytes (or is full), or the stream has ended.
func (b *streamBuf) waitFill(ctx context.Context, n int) error {
	n = max(1, min(n, len(b.ring)))
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.n < n && !b.eof && !b.aborted {
		b.cond.Wait()
	}
	if b.aborted {
		if err := ctx.Err(); err != nil {
			return err
		}
		return io.ErrClosedPipe
	}
	return nil
}

// icyReader takes the Shoutcast metadata blocks out of a stream that carries one every interval bytes.
type icyReader struct {
	r        io.Reader
	interval int
	left     int // audio bytes before the next block
	onMeta   func([]byte)
}

func (i *icyReader) Read(p []byte) (int, error) {
	if i.left == 0 {
		var l [1]byte
		if _, err := io.ReadFull(i.r, l[:]); err != nil {
			return 0, err
		}
		if n := int(l[0]) * 16; n > 0 {
			meta := make([]byte, n)
			if _, err := io.ReadFull(i.r, meta); err != nil {
				return 0, err
			}
			i.onMeta(meta)
		}
		i.left = i.interval
	}
	n, err := i.r.Read(p[:min(len(p), i.left)])
	i.left -= n
	return n, err
}

// reframer turns a stream of fixed-size input frames into s32le stereo, whatever the read boundaries.
type reframer struct {
	r       io.Reader
	in      int // bytes per input frame
	convert func(dst, src []byte)
	buf     []byte // input read so far; buf[:have]
	have    int
	out     []byte // converted and not yet returned
	err     error
}

func (c *reframer) Read(p []byte) (int, error) {
	for len(c.out) == 0 {
		if c.err != nil {
			return 0, c.err
		}
		n, err := c.r.Read(c.buf[c.have:])
		c.have += n
		if err != nil {
			c.err = err // a trailing partial frame is dropped
		}
		frames := c.have / c.in
		if frames == 0 {
			continue
		}
		c.out = make([]byte, frames*8)
		for f := 0; f < frames; f++ {
			c.convert(c.out[f*8:f*8+8], c.buf[f*c.in:(f+1)*c.in])
		}
		c.have = copy(c.buf, c.buf[frames*c.in:c.have])
	}
	n := copy(p, c.out)
	c.out = c.out[n:]
	return n, nil
}

// newRawPCM converts headerless PCM (size bytes a sample, 1 or 2 channels, either byte order) to the hub's s32le
// stereo: samples are left-justified, so nothing is rounded, and a mono source plays on both channels.
func newRawPCM(r io.Reader, size, channels int, bigEndian bool) io.Reader {
	sample := func(dst, src []byte) { // dst: 4 bytes, zeroed; src: size bytes
		for i := 0; i < size; i++ {
			if bigEndian {
				dst[3-i] = src[i]
			} else {
				dst[4-size+i] = src[i]
			}
		}
	}
	in := size * channels
	return &reframer{r: r, in: in, buf: make([]byte, in*4096), convert: func(dst, src []byte) {
		clear(dst)
		sample(dst[:4], src[:size])
		if channels == 1 {
			copy(dst[4:], dst[:4])
		} else {
			sample(dst[4:], src[size:])
		}
	}}
}

// newMonoDup turns s32le mono into s32le stereo.
func newMonoDup(r io.Reader) io.Reader {
	return &reframer{r: r, in: 4, buf: make([]byte, 4*4096), convert: func(dst, src []byte) {
		copy(dst, src)
		copy(dst[4:], src)
	}}
}
