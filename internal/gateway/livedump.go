package gateway

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fim/odx/internal/media"
)

// liveDumpSeconds bounds one session's dump: five minutes of each stream is 170 MB.
const liveDumpSeconds = 300

// liveDump keeps what a live session's engine was given, for working out a bad run afterwards (Config.LiveDumpDir):
// <dir>/<session>/mic.f32 is the recording, refL.f32 and refR.f32 the reference as laid on the recording's clock,
// each raw little-endian float32 mono at 48 kHz, and meta.json says what the session was. Nothing leaves the
// gateway's computer; the files are for whoever runs it.
type liveDump struct {
	mu       sync.Mutex
	dir      string
	mic      *dumpFile
	l, r     *dumpFile
	disabled bool
}

type dumpFile struct {
	f    *os.File
	w    *bufio.Writer
	left int64 // samples it may still take
}

func newDumpFile(path string) (*dumpFile, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return &dumpFile{f: f, w: bufio.NewWriterSize(f, 1<<16), left: liveDumpSeconds * media.Rate}, nil
}

func (d *dumpFile) put(v float32) {
	if d.left <= 0 {
		return
	}
	d.left--
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], math.Float32bits(v))
	_, _ = d.w.Write(b[:])
}

func (d *dumpFile) close() {
	_ = d.w.Flush()
	_ = d.f.Close()
}

// newLiveDump opens a session's dump under dir; nil (and no dump) when dir is empty or cannot be written.
func (g *Gateway) newLiveDump(dir, id string, meta map[string]any) *liveDump {
	if dir == "" {
		return nil
	}
	sub := filepath.Join(dir, id)
	if err := os.MkdirAll(sub, 0o700); err != nil {
		g.log.Warn("live: no dump for this session", "err", err)
		return nil
	}
	d := &liveDump{dir: sub}
	var err error
	if d.mic, err = newDumpFile(filepath.Join(sub, "mic.f32")); err == nil {
		if d.l, err = newDumpFile(filepath.Join(sub, "refL.f32")); err == nil {
			d.r, err = newDumpFile(filepath.Join(sub, "refR.f32"))
		}
	}
	if err != nil {
		g.log.Warn("live: no dump for this session", "err", err)
		d.close()
		return nil
	}
	meta["rate"], meta["format"], meta["began"] = media.Rate, "float32 little-endian mono", time.Now().UTC()
	if b, err := json.MarshalIndent(meta, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(sub, "meta.json"), b, 0o600)
	}
	g.log.Info("live: this session is dumped for diagnosis", "dir", sub)
	return d
}

func (d *liveDump) micSamples(x []float64) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.disabled {
		return
	}
	for _, v := range x {
		d.mic.put(float32(v))
	}
}

func (d *liveDump) refSamples(l, r []float32) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.disabled {
		return
	}
	for i := range l {
		d.l.put(l[i])
		d.r.put(r[i])
	}
}

func (d *liveDump) close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.disabled {
		return
	}
	d.disabled = true
	for _, f := range []*dumpFile{d.mic, d.l, d.r} {
		if f != nil {
			f.close()
		}
	}
}
