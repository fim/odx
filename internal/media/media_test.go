package media_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fim/odx/internal/media"
	"github.com/fim/odx/internal/wavio"
)

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func ramp(n int, scale float64) []float64 {
	x := make([]float64, n)
	for i := range x {
		x[i] = scale * math.Sin(float64(i)/7)
	}
	return x
}

func library(t *testing.T) (*media.Library, string) {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Album", "01 track.wav"), wavio.EncodePCM24(48000, ramp(4800, 0.5), ramp(4800, -0.25)))
	writeFile(t, filepath.Join(root, "Album", "cover.jpg"), []byte("jpg"))
	writeFile(t, filepath.Join(root, "Album", "02 song.flac"), []byte("fLaC"))
	writeFile(t, filepath.Join(root, ".hidden.wav"), []byte("x"))
	writeFile(t, filepath.Join(root, "top.mp3"), []byte("ID3"))
	outside := filepath.Join(t.TempDir(), "secret.wav")
	writeFile(t, outside, wavio.EncodePCM24(48000, ramp(10, 0.1)))
	if err := os.Symlink(outside, filepath.Join(root, "escape.wav")); err != nil {
		t.Fatal(err)
	}
	return &media.Library{Root: root}, root
}

func TestListShowsFoldersAndAudioOnly(t *testing.T) {
	lib, _ := library(t)
	l, err := lib.List("")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range l.Entries {
		names = append(names, e.Name)
	}
	// Folders first, then files, by name; the symlink out of the folder is listed (it looks like audio) but cannot
	// be opened.
	if got := strings.Join(names, "|"); got != "Album|escape.wav|top.mp3" {
		t.Fatalf("entries %s", got)
	}
	a, err := lib.List("Album")
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Entries) != 2 || a.Entries[0].Path != "Album/01 track.wav" || a.Entries[0].Dir || a.Entries[1].Name != "02 song.flac" {
		t.Fatalf("album %+v", a.Entries)
	}
	if a.Parent != "" || a.Dir != "Album" {
		t.Fatalf("dir %q parent %q", a.Dir, a.Parent)
	}
}

func TestPathsCannotLeaveTheLibrary(t *testing.T) {
	lib, _ := library(t)
	for _, p := range []string{"../x", "/etc", "Album/../../x", "escape.wav", "..", "Album/../../../etc/passwd"} {
		if _, err := lib.List(p); err == nil {
			t.Errorf("List(%q) allowed", p)
		}
		if _, err := lib.Decode(context.Background(), p); err == nil {
			t.Errorf("Decode(%q) allowed", p)
		} else if !errors.Is(err, media.ErrBadPath) && !errors.Is(err, media.ErrNotFound) {
			t.Errorf("Decode(%q): %v", p, err)
		}
	}
}

func TestA48kWAVDecodesWithoutFFmpeg(t *testing.T) {
	lib, _ := library(t)
	a, err := lib.Decode(context.Background(), "Album/01 track.wav")
	if err != nil {
		t.Fatal(err)
	}
	if a.Rate != 48000 || len(a.L) != 4800 || len(a.R) != 4800 {
		t.Fatalf("audio %d Hz, %d/%d frames", a.Rate, len(a.L), len(a.R))
	}
	want := ramp(4800, 0.5)
	if math.Abs(float64(a.L[100])-want[100]) > 1e-6 || math.Abs(float64(a.R[100])+want[100]/2) > 1e-6 {
		t.Fatalf("samples %v %v", a.L[100], a.R[100])
	}
}

func TestOtherFormatsNeedFFmpeg(t *testing.T) {
	lib, _ := library(t)
	if _, err := lib.Decode(context.Background(), "Album/02 song.flac"); !errors.Is(err, media.ErrNoFFmpeg) {
		t.Fatalf("err %v", err)
	}
}

// A fake ffmpeg: records its arguments and writes a prepared stream of f32le stereo frames to stdout.
func fakeFFmpeg(t *testing.T, raw []byte) (bin, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	rawFile := filepath.Join(dir, "raw")
	writeFile(t, rawFile, raw)
	argsFile = filepath.Join(dir, "args")
	bin = filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\nhead -c 4 /dev/fd/3 >> '" + argsFile + "'\ncat '" + rawFile + "'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsFile
}

func TestFFmpegDecodesThroughAnOpenFile(t *testing.T) {
	var buf bytes.Buffer
	for i := 0; i < 1000; i++ {
		_ = binary.Write(&buf, binary.LittleEndian, float32(i)/1000)
		_ = binary.Write(&buf, binary.LittleEndian, -float32(i)/1000)
	}
	lib, _ := library(t)
	bin, argsFile := fakeFFmpeg(t, buf.Bytes())
	lib.FFmpeg = bin
	a, err := lib.Decode(context.Background(), "Album/02 song.flac")
	if err != nil {
		t.Fatal(err)
	}
	if a.Rate != 48000 || len(a.L) != 1000 || a.L[500] != 0.5 || a.R[500] != -0.5 {
		t.Fatalf("decoded %d Hz %d frames %v %v", a.Rate, len(a.L), a.L[500], a.R[500])
	}
	args, _ := os.ReadFile(argsFile)
	s := string(args)
	// ffmpeg reads the file we opened inside the library (fd 3), never a path it could resolve elsewhere.
	for _, want := range []string{"-i\n/dev/fd/3\n", "-ac\n2\n", "-ar\n48000\n", "-f\nf32le\n", "pipe:1", "fLaC"} {
		if !strings.Contains(s, want) {
			t.Errorf("ffmpeg args lack %q:\n%s", want, s)
		}
	}
}

func TestWriteWAV24RoundTrips(t *testing.T) {
	l := []float32{0, 0.5, -0.5, 0.25}
	r := []float32{0.1, -0.1, 0, 1}
	var buf bytes.Buffer
	if err := media.WriteWAV24(&buf, 48000, l, r); err != nil {
		t.Fatal(err)
	}
	f, err := wavio.Decode(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if f.Rate != 48000 || f.Bits != 24 || len(f.Channels) != 2 || f.Frames() != 4 {
		t.Fatalf("%+v", f)
	}
	if math.Abs(f.Channels[0][1]-0.5) > 1e-6 || math.Abs(f.Channels[1][3]-(8388607.0/8388608)) > 1e-6 {
		t.Fatalf("samples %v", f.Channels)
	}
}

func TestWAVReaderMatchesWriteWAV24AndSeeks(t *testing.T) {
	l := []float32{0, 0.5, -0.5, 0.25, 0.125}
	r := []float32{0.1, -0.1, 0, 1, -1}
	var want bytes.Buffer
	if err := media.WriteWAV24(&want, 48000, l, r); err != nil {
		t.Fatal(err)
	}
	wr := media.NewWAVReader(48000, len(l), func(i int) (float32, float32) { return l[i], r[i] })
	if wr.Size() != int64(want.Len()) {
		t.Fatalf("size %d, want %d", wr.Size(), want.Len())
	}
	got := make([]byte, 0, want.Len())
	buf := make([]byte, 7) // odd reads cross frame boundaries
	for {
		n, err := wr.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			break
		}
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatal("generated WAV differs from the written one")
	}
	if _, err := wr.Seek(50, 0); err != nil {
		t.Fatal(err)
	}
	part := make([]byte, 10)
	n, _ := wr.Read(part)
	if !bytes.Equal(part[:n], want.Bytes()[50:50+n]) {
		t.Fatal("seek read differs")
	}
}

func TestFindFFmpeg(t *testing.T) {
	if _, err := media.FindFFmpeg(filepath.Join(t.TempDir(), "nope")); !errors.Is(err, media.ErrNoFFmpeg) {
		t.Fatalf("missing explicit path: %v", err)
	}
	bin, _ := fakeFFmpeg(t, nil)
	if got, err := media.FindFFmpeg(bin); err != nil || got != bin {
		t.Fatalf("explicit: %q %v", got, err)
	}
}

// A message that says ffmpeg is missing says how to get it on the system it is missing from.
func TestInstallFFmpegIsTheSystemsOwnWay(t *testing.T) {
	if got := media.InstallFFmpeg("darwin"); got != "brew install ffmpeg" {
		t.Errorf("macOS: %q", got)
	}
	if got := media.InstallFFmpeg("linux"); strings.Contains(got, "brew") || !strings.Contains(got, "apt install ffmpeg") {
		t.Errorf("Linux: %q", got)
	}
	if got := media.InstallFFmpeg("plan9"); strings.Contains(got, "brew") || strings.Contains(got, "apt") {
		t.Errorf("another system: %q", got)
	}
}
