package capture_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fim/odx/internal/capture"
)

// Close while a reader is blocked on ffmpeg's output: the reader keeps every sample it got, then sees a clean EOF
// (no spurious error), and Close returns promptly.
func TestCloseDuringAReadIsACleanEOF(t *testing.T) {
	dir := t.TempDir()
	raw := make([]byte, 3*48000)
	for i := 0; i < len(raw); i += 3 {
		raw[i] = 1 // a quiet but non-zero sample
	}
	if err := os.WriteFile(filepath.Join(dir, "raw"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "ffmpeg")
	// The listing for Devices; a capture streams one second, then goes quiet (a microphone in a silent room still
	// delivers, but here nothing more arrives, so the reader blocks).
	script := "#!/bin/sh\ncase \"$*\" in *list_devices*) printf '[x] AVFoundation audio devices:\\n[x] [0] Umik-1\\n' >&2; exit 1;; esac\ncat '" +
		filepath.Join(dir, "raw") + "'\nsleep 10\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := (&capture.FFmpeg{Bin: bin, OS: "darwin"}).Open(context.Background(), capture.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	done := make(chan error, 1)
	go func() {
		p := make([]float64, 4096)
		for {
			n, err := s.Read(p)
			got += n
			if err != nil {
				done <- err
				return
			}
		}
	}()
	time.Sleep(500 * time.Millisecond) // the second has been read; the reader now waits on the pipe
	start := time.Now()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("Close took %v", el)
	}
	select {
	case err := <-done:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("the reader ended with %v, want a clean EOF", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reader never ended")
	}
	if got != 48000 {
		t.Fatalf("the reader kept %d of 48000 samples", got)
	}
	if n, err := s.Read(make([]float64, 10)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("a read after Close: %d %v", n, err)
	}
}
