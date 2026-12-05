package capture_test

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/fim/odx/internal/capture"
)

func TestPipeReadsWhatWasPushedInOrder(t *testing.T) {
	p := capture.NewPipe(capture.Device{Name: "browser: Umik-1"}, 48000, 100)
	var _ capture.Stream = p
	if p.Rate() != 48000 || p.Device().Name != "browser: Umik-1" {
		t.Fatalf("rate %d device %+v", p.Rate(), p.Device())
	}
	if err := p.Push([]float64{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if err := p.Push([]float64{4, 5}); err != nil {
		t.Fatal(err)
	}
	if q := p.Queued(); q != 5 {
		t.Fatalf("%d queued, want 5", q)
	}
	buf := make([]float64, 4)
	n, err := p.Read(buf)
	if err != nil || n != 4 || buf[0] != 1 || buf[3] != 4 {
		t.Fatalf("read %d %v %v", n, buf[:n], err)
	}
	if q := p.Queued(); q != 1 {
		t.Fatalf("%d queued after reading 4, want 1", q)
	}
	n, err = p.Read(buf)
	if err != nil || n != 1 || buf[0] != 5 {
		t.Fatalf("read %d %v %v", n, buf[:n], err)
	}
}

func TestPipeReadBlocksUntilSamplesArrive(t *testing.T) {
	p := capture.NewPipe(capture.Device{}, 48000, 100)
	got := make(chan int, 1)
	go func() {
		n, _ := p.Read(make([]float64, 10))
		got <- n
	}()
	select {
	case n := <-got:
		t.Fatalf("read returned %d before anything was pushed", n)
	case <-time.After(50 * time.Millisecond):
	}
	if err := p.Push([]float64{0.5, 0.25}); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-got:
		if n != 2 {
			t.Fatalf("read %d", n)
		}
	case <-time.After(time.Second):
		t.Fatal("read did not wake on a push")
	}
}

func TestPipeCloseIsEOFAndDropsLaterPushes(t *testing.T) {
	p := capture.NewPipe(capture.Device{}, 48000, 100)
	got := make(chan error, 1)
	go func() {
		_, err := p.Read(make([]float64, 10))
		got <- err
	}()
	time.Sleep(20 * time.Millisecond)
	p.Close()
	select {
	case err := <-got:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("blocked read after Close: %v, want EOF", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not wake the reader")
	}
	if err := p.Push([]float64{1}); !errors.Is(err, capture.ErrPipeClosed) {
		t.Fatalf("push after Close: %v", err)
	}
	if n, err := p.Read(make([]float64, 10)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("read after Close: %d %v", n, err)
	}
	select {
	case <-p.Done():
	default:
		t.Fatal("Done not closed")
	}
	p.Close() // idempotent
}

// The sender ending (End) is not the reader's Close: what was pushed is still read, then the sender's reason.
func TestPipeEndDrainsThenGivesTheReason(t *testing.T) {
	p := capture.NewPipe(capture.Device{}, 48000, 100)
	_ = p.Push([]float64{1, 2})
	gone := errors.New("the browser went away")
	p.End(gone)
	buf := make([]float64, 10)
	if n, err := p.Read(buf); n != 2 || err != nil {
		t.Fatalf("read %d %v, want the 2 samples pushed before the end", n, err)
	}
	if _, err := p.Read(buf); !errors.Is(err, gone) {
		t.Fatalf("after draining: %v, want the end's reason", err)
	}
	q := capture.NewPipe(capture.Device{}, 48000, 100)
	q.End(nil)
	if _, err := q.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("End(nil): %v, want EOF", err)
	}
}

// A reader that falls the whole buffer behind ends the stream with ErrOverrun: dropping samples would shift the
// recording against what played, which a measurement must not hide.
func TestPipeOverrunEndsTheStream(t *testing.T) {
	p := capture.NewPipe(capture.Device{}, 48000, 4)
	if err := p.Push([]float64{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if err := p.Push([]float64{4, 5}); !errors.Is(err, capture.ErrOverrun) {
		t.Fatalf("push past the buffer: %v, want ErrOverrun", err)
	}
	buf := make([]float64, 10)
	if n, err := p.Read(buf); n != 3 || err != nil {
		t.Fatalf("read %d %v: what fitted is still read", n, err)
	}
	if _, err := p.Read(buf); !errors.Is(err, capture.ErrOverrun) {
		t.Fatalf("then %v, want ErrOverrun", err)
	}
	if err := p.Push([]float64{1}); !errors.Is(err, capture.ErrPipeClosed) {
		t.Fatalf("push after the overrun: %v", err)
	}
}
