package streamer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/fim/odx/internal/media"
)

// ErrNoFFmpeg: the stream needs ffmpeg to decode (or the output needs it to play), and there is none.
var ErrNoFFmpeg = errors.New("ffmpeg is not installed (" + media.InstallFFmpeg(runtime.GOOS) + "), or not where the gateway looks")

// FindFFmpeg returns the ffmpeg to run: explicit if given (it must exist), else the one on PATH, else Homebrew's
// usual places (a launchd agent's PATH does not include /opt/homebrew/bin).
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

// FFmpegDecoder is the gateway's Decoder: an ffmpeg child per stream, decoding to s32le stereo at the source's own
// rate (never resampled). Raw PCM ("pcm") is converted here without ffmpeg, so it works with Bin empty.
//
// A compressed stream must start as a container SniffCodec knows, and as one its codec hint allows ("aac" may be
// ADTS or MP4, "alac" and "mp4" are MP4, "aiff" is AIFF; no hint allows any of them, a hint the decoder does not
// know allows none): otherwise Decode fails with ErrUnrecognised and nothing is played. Decode reads the stream's start to find out, so it returns once that has
// arrived (at most 64 kB, more behind a long ID3v2 tag).
//
// What it cannot know: a mono source is duplicated and a multichannel one mixed down to stereo by ffmpeg; a lossy
// or floating-point source has no native depth and is reported as 24 bits. Raw PCM is little-endian (SwapBytes turns
// a big-endian stream around first), 16, 24 (packed, 3 bytes) or 32 bits, one or two channels.
type FFmpegDecoder struct {
	Bin string // ffmpeg's path; empty: only raw PCM decodes
}

// audioLine matches ffmpeg's description of an audio stream: "Stream #0:0: Audio: flac, 44100 Hz, stereo, s32 (24 bit)".
var audioLine = regexp.MustCompile(`Stream #\d+:\d+.*: Audio: [^,]+, (\d+) Hz, [^,]+, (\w+)(?: \((\d+) bit\))?`)

func (d *FFmpegDecoder) Decode(ctx context.Context, enc io.Reader, codec string, in Format) (Format, io.ReadCloser, error) {
	if codec == "pcm" {
		return decodePCM(enc, in)
	}
	if d.Bin == "" {
		return Format{}, nil, ErrNoFFmpeg
	}
	// ffmpeg is never left to guess what the stream is, nor told more than the stream itself shows: read as a
	// format it is not, data comes out as noise at full scale. So the container is known by its magic first, must
	// agree with the hint, and is named to ffmpeg; anything else is refused before ffmpeg is started.
	demuxer, enc, err := identify(enc, codec)
	if err != nil {
		return Format{}, nil, err
	}
	// The whitelist confines the input to the pipe: nothing in a stream can make ffmpeg open a file or a URL.
	args := []string{"-hide_banner", "-nostdin", "-nostats", "-loglevel", "info", "-protocol_whitelist", "pipe",
		"-f", demuxer, "-i", "pipe:0", "-map", "0:a:0", "-vn", "-ac", "2", "-c:a", "pcm_s32le", "-bitexact", "-f", "wav", "pipe:1"}
	cctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(cctx, d.Bin, args...)
	cmd.WaitDelay = 2 * time.Second // a killed decode never hangs on its pipes
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return Format{}, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return Format{}, nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return Format{}, nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return Format{}, nil, fmt.Errorf("%w: %v", ErrNoFFmpeg, err)
	}
	r := &ffReader{cmd: cmd, cancel: cancel, out: bufio.NewReaderSize(stdout, 1<<16), pipes: []io.Closer{stdin, stdout, stderr}}
	// The source is copied in by us, not by os/exec: a source that never ends must not hold up Wait.
	go func() {
		_, _ = io.Copy(stdin, enc)
		_ = stdin.Close()
	}()
	// ffmpeg describes its input on stderr before it writes anything: the first audio line carries the depth.
	bits := make(chan int, 1)
	r.errDone = make(chan struct{})
	go func() {
		defer close(r.errDone)
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		sent := false
		for sc.Scan() {
			line := sc.Text()
			r.note(line)
			if m := audioLine.FindStringSubmatch(line); m != nil && !sent {
				sent = true
				bits <- depthOf(m[2], m[3])
			}
		}
		if !sent {
			bits <- 0
		}
	}()
	rate, err := readWAVHeader(r.out)
	if err != nil {
		<-r.errDone // ffmpeg has said why by now, or will not
		_ = r.Close()
		return Format{}, nil, fmt.Errorf("streamer: decode: %v: %s", err, r.said())
	}
	f := Format{Rate: rate, Channels: 2, Bits: 24}
	select {
	case b := <-bits:
		if b != 0 {
			f.Bits = b
		}
	case <-time.After(500 * time.Millisecond): // the header came, the description did not: keep 24
	}
	if !f.Valid() {
		_ = r.Close()
		return Format{}, nil, fmt.Errorf("%w: the stream is at %d Hz", ErrFormat, rate)
	}
	return f, r, nil
}

// depthOf is how many bits of ffmpeg's sample format carry signal.
func depthOf(sampleFmt, rawBits string) int {
	switch rawBits {
	case "16":
		return 16
	case "24", "20":
		return 24
	case "32":
		return 32
	}
	switch strings.TrimSuffix(sampleFmt, "p") {
	case "u8", "s16":
		return 16
	case "s32", "s64":
		return 32
	}
	return 24 // floats: a lossy codec, or a float file
}

// readWAVHeader reads up to the data chunk of the WAV ffmpeg writes to a pipe and returns its rate.
func readWAVHeader(r io.Reader) (int, error) {
	var riff [12]byte
	if _, err := io.ReadFull(r, riff[:]); err != nil {
		return 0, fmt.Errorf("no audio came out (%v)", err)
	}
	if string(riff[:4]) != "RIFF" || string(riff[8:]) != "WAVE" {
		return 0, errors.New("not the WAV asked for")
	}
	rate := 0
	for {
		var ch [8]byte
		if _, err := io.ReadFull(r, ch[:]); err != nil {
			return 0, fmt.Errorf("the WAV header is cut short (%v)", err)
		}
		size := int64(binary.LittleEndian.Uint32(ch[4:]))
		switch string(ch[:4]) {
		case "data":
			if rate == 0 {
				return 0, errors.New("the WAV has no format")
			}
			return rate, nil
		case "fmt ":
			if size < 16 || size > 1<<10 {
				return 0, errors.New("the WAV's format is malformed")
			}
			b := make([]byte, size+size&1)
			if _, err := io.ReadFull(r, b); err != nil {
				return 0, err
			}
			if ch := binary.LittleEndian.Uint16(b[2:]); ch != 2 {
				return 0, fmt.Errorf("%d channels came out, not 2", ch)
			}
			if bits := binary.LittleEndian.Uint16(b[14:]); bits != 32 {
				return 0, fmt.Errorf("%d-bit samples came out, not 32", bits)
			}
			rate = int(binary.LittleEndian.Uint32(b[4:]))
		default:
			if size > 1<<20 {
				return 0, errors.New("the WAV header is malformed")
			}
			if _, err := io.CopyN(io.Discard, r, size+size&1); err != nil {
				return 0, err
			}
		}
	}
}

// ffReader is a decode in progress: ffmpeg's PCM, and the child behind it.
type ffReader struct {
	cmd     *exec.Cmd
	cancel  context.CancelFunc
	out     *bufio.Reader
	pipes   []io.Closer // our ends of the child's pipes
	errDone chan struct{}

	mu     sync.Mutex
	stderr []string // the last lines ffmpeg said
	closed bool
	once   sync.Once
}

func (r *ffReader) note(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stderr = append(r.stderr, line)
	if len(r.stderr) > 8 {
		r.stderr = r.stderr[len(r.stderr)-8:]
	}
}

func (r *ffReader) said() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.stderr) == 0 {
		return "ffmpeg said nothing"
	}
	return strings.TrimSpace(strings.Join(r.stderr, "; "))
}

func (r *ffReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	n, err := r.out.Read(p)
	if err == io.EOF {
		// The stream ended: by itself (the source ended) or because ffmpeg gave up part-way, which is an error.
		<-r.errDone
		if werr := r.wait(); werr != nil {
			r.mu.Lock()
			closed := r.closed
			r.mu.Unlock()
			if !closed {
				return n, fmt.Errorf("streamer: decode: ffmpeg: %v: %s", werr, r.said())
			}
		}
	}
	return n, err
}

func (r *ffReader) wait() error {
	var err error
	r.once.Do(func() { err = r.cmd.Wait() })
	return err
}

// Close stops ffmpeg at once.
func (r *ffReader) Close() error {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.cancel() // kills the child
	// Our ends are closed too: something the child started may outlive it holding the other ends, and neither the
	// description reader nor a Read in flight may wait for that.
	for _, p := range r.pipes {
		_ = p.Close()
	}
	<-r.errDone
	_ = r.wait()
	return nil
}

// decodePCM converts raw little-endian PCM to the hub's s32le stereo as it is read.
func decodePCM(enc io.Reader, in Format) (Format, io.ReadCloser, error) {
	if (in.Channels != 1 && in.Channels != 2) || (in.Bits != 16 && in.Bits != 24 && in.Bits != 32) {
		return Format{}, nil, fmt.Errorf("%w: raw PCM with %d channels of %d bits", ErrFormat, in.Channels, in.Bits)
	}
	out := Format{Rate: in.Rate, Channels: 2, Bits: in.Bits}
	if !out.Valid() {
		return Format{}, nil, fmt.Errorf("%w: raw PCM at %d Hz", ErrFormat, in.Rate)
	}
	if in.Channels == 2 && in.Bits == 32 {
		return out, io.NopCloser(enc), nil
	}
	return out, &pcmReader{src: bufio.NewReaderSize(enc, 1<<15), width: in.Bits / 8, mono: in.Channels == 1}, nil
}

type pcmReader struct {
	src   *bufio.Reader
	width int // bytes a sample
	mono  bool
	in    []byte
	out   bytes.Buffer
}

func (p *pcmReader) Read(b []byte) (int, error) {
	for p.out.Len() == 0 {
		frame := p.width * 2
		if p.mono {
			frame = p.width
		}
		// Whole input frames only; a partial last one is dropped.
		want := max(len(b)/8, 1) * frame
		if cap(p.in) < want {
			p.in = make([]byte, want)
		}
		n, err := io.ReadAtLeast(p.src, p.in[:want], frame)
		n -= n % frame
		for i := 0; i < n; i += p.width {
			var v uint32
			switch p.width {
			case 2:
				v = uint32(binary.LittleEndian.Uint16(p.in[i:])) << 16
			case 3:
				v = uint32(p.in[i])<<8 | uint32(p.in[i+1])<<16 | uint32(p.in[i+2])<<24
			default:
				v = binary.LittleEndian.Uint32(p.in[i:])
			}
			var s [4]byte
			binary.LittleEndian.PutUint32(s[:], v)
			p.out.Write(s[:])
			if p.mono {
				p.out.Write(s[:])
			}
		}
		if err != nil {
			if p.out.Len() > 0 {
				break
			}
			if err == io.ErrUnexpectedEOF {
				err = io.EOF
			}
			return 0, err
		}
	}
	return p.out.Read(b)
}

func (p *pcmReader) Close() error { return nil }

// SwapBytes reverses the byte order of each width-byte sample of r: a front end with big-endian PCM (SlimProto, AIFF)
// passes it through this before Decode's "pcm". A partial last sample is dropped.
func SwapBytes(r io.Reader, width int) io.Reader {
	return &swapper{src: bufio.NewReaderSize(r, 1<<15), width: width}
}

type swapper struct {
	src   *bufio.Reader
	width int
}

func (s *swapper) Read(p []byte) (int, error) {
	if len(p) < s.width {
		return 0, io.ErrShortBuffer
	}
	want := len(p) - len(p)%s.width
	n, err := io.ReadAtLeast(s.src, p[:want], s.width)
	n -= n % s.width
	for i := 0; i < n; i += s.width {
		for a, b := i, i+s.width-1; a < b; a, b = a+1, b-1 {
			p[a], p[b] = p[b], p[a]
		}
	}
	if n > 0 {
		return n, nil
	}
	if err == io.ErrUnexpectedEOF {
		err = io.EOF
	}
	return 0, err
}

// wavHeader is the header of an endless PCM WAV in f with bits per sample (the sizes say "unknown": 0xFFFFFFFF).
func wavHeader(f Format, bits int) []byte {
	hdr := make([]byte, 44)
	block := bits / 8 * f.Channels
	copy(hdr[0:], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:], 0xFFFFFFFF)
	copy(hdr[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(hdr[16:], 16)
	binary.LittleEndian.PutUint16(hdr[20:], 1)
	binary.LittleEndian.PutUint16(hdr[22:], uint16(f.Channels))
	binary.LittleEndian.PutUint32(hdr[24:], uint32(f.Rate))
	binary.LittleEndian.PutUint32(hdr[28:], uint32(f.Rate*block))
	binary.LittleEndian.PutUint16(hdr[32:], uint16(block))
	binary.LittleEndian.PutUint16(hdr[34:], uint16(bits))
	copy(hdr[36:], "data")
	binary.LittleEndian.PutUint32(hdr[40:], 0xFFFFFFFF)
	return hdr
}
