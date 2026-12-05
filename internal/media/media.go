// Package media finds and decodes the music the gateway plays through the streamer: a folder on this computer (the
// library), listed without ever leaving it, and decoded by ffmpeg (any format) or natively (a 48 kHz WAV) into the
// stereo float samples the live measurement compares the microphone against. It also writes WAV files for the
// streamer to fetch.
package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/fim/odx/internal/wavio"
)

// Rate is the sample rate everything is decoded to: the unit's, and the microphone's.
const Rate = 48000

// MaxSeconds bounds a track: decoded stereo float32 at 48 kHz is 23 MB a minute, held in memory while it plays.
const MaxSeconds = 15 * 60

var (
	// ErrNoFFmpeg: the file needs ffmpeg to decode, and there is none.
	ErrNoFFmpeg = errors.New("ffmpeg is not installed (" + InstallFFmpeg(runtime.GOOS) + "), or not where the gateway looks")
	// ErrBadPath: a path that is absolute, climbs out of the library, or goes through a link that leads out of it.
	ErrBadPath = errors.New("not a path inside the music folder")
	// ErrNotFound: no such file or folder in the library.
	ErrNotFound = errors.New("no such file in the music folder")
	// ErrNotAudio: the file is not one the library plays.
	ErrNotAudio = errors.New("not an audio file")
)

// AudioExts are the file types the library lists, lower case with the dot.
var AudioExts = []string{".wav", ".flac", ".mp3", ".m4a", ".aac", ".aif", ".aiff", ".alac", ".ogg", ".opus", ".wv", ".ape", ".dsf"}

// InstallFFmpeg is how ffmpeg is installed on the system goos (as runtime.GOOS names it), for a message that says it
// is missing.
func InstallFFmpeg(goos string) string {
	switch goos {
	case "darwin":
		return "brew install ffmpeg"
	case "linux":
		return "install your distribution's ffmpeg package, e.g. sudo apt install ffmpeg"
	}
	return "install ffmpeg"
}

// FindFFmpeg returns the ffmpeg to run: explicit if given (it must exist), else the one on PATH, else Homebrew's
// usual places. A launchd agent's PATH does not include /opt/homebrew/bin, hence the fallbacks (on Linux a package's
// ffmpeg is in /usr/bin, which a systemd service's PATH has).
func FindFFmpeg(explicit string) (string, error) {
	if explicit != "" {
		if st, err := os.Stat(explicit); err != nil || st.IsDir() {
			return "", fmt.Errorf("%w: %s", ErrNoFFmpeg, explicit)
		}
		return explicit, nil
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p, nil
	}
	for _, p := range []string{"/opt/homebrew/bin/ffmpeg", "/usr/local/bin/ffmpeg"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", ErrNoFFmpeg
}

// Library is a music folder. FFmpeg may be empty, in which case only 48 kHz WAV files decode.
type Library struct {
	Root   string
	FFmpeg string
}

// Entry is a folder or an audio file in a listing.
type Entry struct {
	Name string `json:"name"`
	Path string `json:"path"` // relative to the library, with forward slashes
	Dir  bool   `json:"dir,omitempty"`
	Size int64  `json:"size,omitempty"`
}

// Listing is one folder's contents: folders first, then audio files, each by name; hidden entries left out.
type Listing struct {
	Dir     string  `json:"dir"`              // "" for the library's top
	Parent  string  `json:"parent,omitempty"` // the folder above, when Dir is not the top
	Entries []Entry `json:"entries"`
}

// clean checks a library-relative path: forward or back slashes, no leading slash, nothing that climbs out. "" and
// "." are the top.
func clean(rel string) (string, error) {
	rel = strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, 0) {
		return "", ErrBadPath
	}
	c := path.Clean("/" + rel)[1:]
	for _, part := range strings.Split(rel, "/") {
		if part == ".." {
			return "", ErrBadPath
		}
	}
	if c == "" {
		c = "."
	}
	return c, nil
}

func (l *Library) open() (*os.Root, error) {
	if l.Root == "" {
		return nil, fmt.Errorf("%w: no music folder is configured", ErrNotFound)
	}
	r, err := os.OpenRoot(l.Root)
	if err != nil {
		return nil, fmt.Errorf("%w: the music folder %s: %v", ErrNotFound, l.Root, err)
	}
	return r, nil
}

// rootErr maps os.Root's refusals: a path that escapes (through a link) is a bad path, a missing one not found.
func rootErr(rel string, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%w: %s", ErrNotFound, rel)
	case err != nil && strings.Contains(err.Error(), "escapes"):
		return fmt.Errorf("%w: %s", ErrBadPath, rel)
	}
	return fmt.Errorf("%w: %s: %v", ErrBadPath, rel, err)
}

// IsAudio says whether a file name has one of AudioExts.
func IsAudio(name string) bool {
	return slices.Contains(AudioExts, strings.ToLower(filepath.Ext(name)))
}

// List lists the folder rel (relative to the library).
func (l *Library) List(rel string) (*Listing, error) {
	c, err := clean(rel)
	if err != nil {
		return nil, err
	}
	root, err := l.open()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	d, err := root.Open(c)
	if err != nil {
		return nil, rootErr(rel, err)
	}
	defer d.Close()
	st, err := d.Stat()
	if err != nil || !st.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a folder", ErrNotFound, rel)
	}
	des, err := d.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rel, err)
	}
	out := &Listing{Entries: []Entry{}}
	if c != "." {
		out.Dir = c
		if p := path.Dir(c); p != "." {
			out.Parent = p
		}
	}
	var dirs, files []Entry
	for _, de := range des {
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		p := name
		if c != "." {
			p = c + "/" + name
		}
		switch {
		case de.IsDir():
			dirs = append(dirs, Entry{Name: name, Path: p, Dir: true})
		case IsAudio(name):
			var size int64
			if info, err := de.Info(); err == nil {
				size = info.Size()
			}
			files = append(files, Entry{Name: name, Path: p, Size: size})
		}
	}
	byName := func(a, b Entry) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) }
	slices.SortFunc(dirs, byName)
	slices.SortFunc(files, byName)
	out.Entries = append(append(out.Entries, dirs...), files...)
	return out, nil
}

// Audio is a decoded track: stereo float samples at Rate.
type Audio struct {
	Rate int
	L, R []float32
}

// Seconds is the track's length.
func (a *Audio) Seconds() float64 { return float64(len(a.L)) / float64(a.Rate) }

// Decode decodes the audio file rel to stereo at Rate. A WAV already at Rate decodes natively; anything else goes
// through ffmpeg, which reads the file the library opened (so it can never be pointed outside the library, even
// through a link swapped in meanwhile).
func (l *Library) Decode(ctx context.Context, rel string) (*Audio, error) {
	c, err := clean(rel)
	if err != nil {
		return nil, err
	}
	if !IsAudio(c) {
		return nil, fmt.Errorf("%w: %s", ErrNotAudio, rel)
	}
	root, err := l.open()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(c)
	if err != nil {
		return nil, rootErr(rel, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a file", ErrNotFound, rel)
	}
	if strings.EqualFold(filepath.Ext(c), ".wav") {
		if a, err := decodeWAV(f, st.Size()); err == nil {
			return a, nil
		} else if l.FFmpeg == "" {
			return nil, fmt.Errorf("%w (%s: %v)", ErrNoFFmpeg, rel, err)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
	}
	if l.FFmpeg == "" {
		return nil, ErrNoFFmpeg
	}
	return l.ffmpegDecode(ctx, f, rel)
}

// decodeWAV takes a WAV only when it is at Rate with one or two channels; anything else is ffmpeg's job.
func decodeWAV(f *os.File, size int64) (*Audio, error) {
	if size > int64(MaxSeconds)*Rate*2*8+1<<20 {
		return nil, fmt.Errorf("longer than %d minutes", MaxSeconds/60)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	w, err := wavio.Decode(b)
	if err != nil {
		return nil, err
	}
	if w.Rate != Rate || len(w.Channels) > 2 {
		return nil, fmt.Errorf("%d Hz, %d channels: not %d Hz mono or stereo", w.Rate, len(w.Channels), Rate)
	}
	if w.Frames() > MaxSeconds*Rate {
		return nil, fmt.Errorf("longer than %d minutes", MaxSeconds/60)
	}
	a := &Audio{Rate: Rate, L: make([]float32, w.Frames()), R: make([]float32, w.Frames())}
	right := w.Channels[len(w.Channels)-1]
	for i, v := range w.Channels[0] {
		a.L[i], a.R[i] = float32(v), float32(right[i])
	}
	return a, nil
}

func (l *Library) ffmpegDecode(ctx context.Context, f *os.File, rel string) (*Audio, error) {
	cmd := exec.CommandContext(ctx, l.FFmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
		"-i", "/dev/fd/3", "-map", "0:a:0", "-vn", "-ac", "2", "-ar", fmt.Sprint(Rate), "-f", "f32le", "-t", fmt.Sprint(MaxSeconds+1), "pipe:1")
	cmd.ExtraFiles = []*os.File{f}  // fd 3
	cmd.WaitDelay = 2 * time.Second // a cancelled decode never hangs on its pipes
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoFFmpeg, err)
	}
	a := &Audio{Rate: Rate}
	r := bufio.NewReaderSize(out, 1<<16)
	var frame [8]byte
	var rerr error
	for {
		if _, err := io.ReadFull(r, frame[:]); err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				rerr = err
			}
			break
		}
		a.L = append(a.L, math.Float32frombits(binary.LittleEndian.Uint32(frame[0:4])))
		a.R = append(a.R, math.Float32frombits(binary.LittleEndian.Uint32(frame[4:8])))
	}
	werr := cmd.Wait()
	switch {
	case rerr != nil:
		return nil, fmt.Errorf("decode %s: %w", rel, rerr)
	case werr != nil:
		return nil, fmt.Errorf("decode %s: ffmpeg: %v: %s", rel, werr, strings.TrimSpace(stderr.String()))
	case len(a.L) == 0:
		return nil, fmt.Errorf("decode %s: no audio", rel)
	case len(a.L) > MaxSeconds*Rate:
		return nil, fmt.Errorf("decode %s: longer than %d minutes", rel, MaxSeconds/60)
	}
	return a, nil
}

// WriteWAV24 writes l and r (the same length, full scale ±1) as a 24-bit stereo PCM WAV with exact sizes in its
// header, as players that seek or check the length need.
func WriteWAV24(w io.Writer, rate int, l, r []float32) error {
	if len(l) != len(r) {
		return errors.New("wav: channels differ in length")
	}
	data := uint32(len(l) * 6)
	bw := bufio.NewWriterSize(w, 1<<16)
	hdr := make([]byte, 44)
	copy(hdr[0:], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:], 36+data+data&1)
	copy(hdr[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(hdr[16:], 16)
	binary.LittleEndian.PutUint16(hdr[20:], 1)
	binary.LittleEndian.PutUint16(hdr[22:], 2)
	binary.LittleEndian.PutUint32(hdr[24:], uint32(rate))
	binary.LittleEndian.PutUint32(hdr[28:], uint32(rate*6))
	binary.LittleEndian.PutUint16(hdr[32:], 6)
	binary.LittleEndian.PutUint16(hdr[34:], 24)
	copy(hdr[36:], "data")
	binary.LittleEndian.PutUint32(hdr[40:], data)
	if _, err := bw.Write(hdr); err != nil {
		return err
	}
	var s [6]byte
	put := func(o int, v float32) {
		n := int32(math.Max(-8388608, math.Min(8388607, math.Round(float64(v)*8388608))))
		s[o], s[o+1], s[o+2] = byte(n), byte(n>>8), byte(n>>16)
	}
	for i := range l {
		put(0, l[i])
		put(3, r[i])
		if _, err := bw.Write(s[:]); err != nil {
			return err
		}
	}
	if data&1 == 1 {
		_ = bw.WriteByte(0)
	}
	return bw.Flush()
}

// WAV24Size is the size WriteWAV24 writes for n frames.
func WAV24Size(n int) int64 { return 44 + int64(n)*6 }

// WAVReader is a 24-bit stereo WAV generated on demand from a frame function, seekable (so an HTTP server can answer
// range requests) without the file ever existing.
type WAVReader struct {
	hdr    []byte
	frames int
	frame  func(i int) (l, r float32)
	pos    int64
}

// NewWAVReader serves frames frames at rate, frame i from frame(i).
func NewWAVReader(rate, frames int, frame func(i int) (l, r float32)) *WAVReader {
	var b bytes.Buffer
	_ = WriteWAV24(&b, rate, nil, nil)
	hdr := b.Bytes()
	data := uint32(frames * 6)
	binary.LittleEndian.PutUint32(hdr[4:], 36+data)
	binary.LittleEndian.PutUint32(hdr[40:], data)
	return &WAVReader{hdr: hdr, frames: frames, frame: frame}
}

// Size is the file's length in bytes.
func (w *WAVReader) Size() int64 { return WAV24Size(w.frames) }

func (w *WAVReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) && w.pos < w.Size() {
		if w.pos < 44 {
			k := copy(p[n:], w.hdr[w.pos:])
			n += k
			w.pos += int64(k)
			continue
		}
		off := w.pos - 44
		i, within := int(off/6), int(off%6)
		l, r := w.frame(i)
		var s [6]byte
		put := func(o int, v float32) {
			q := int32(math.Max(-8388608, math.Min(8388607, math.Round(float64(v)*8388608))))
			s[o], s[o+1], s[o+2] = byte(q), byte(q>>8), byte(q>>16)
		}
		put(0, l)
		put(3, r)
		k := copy(p[n:], s[within:])
		n += k
		w.pos += int64(k)
	}
	if n == 0 && w.pos >= w.Size() {
		return 0, io.EOF
	}
	return n, nil
}

func (w *WAVReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += w.pos
	case io.SeekEnd:
		offset += w.Size()
	default:
		return 0, errors.New("wav: bad whence")
	}
	if offset < 0 {
		return 0, errors.New("wav: seek before the start")
	}
	w.pos = offset
	return offset, nil
}
