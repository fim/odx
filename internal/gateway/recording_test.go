package gateway_test

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/sweep"
	"github.com/fim/odx/internal/wavio"
)

// umikCal is a miniDSP-style calibration file (made-up values).
const umikCal = "\"Sens Factor =-1.378dB, SERNO: 7012345\"\n10 -2.0\n100 -0.3\n1000 0\n10000 1.2\n20000 -2.0\n"

// twoSecondSweep is a 2 s sweep, quick to analyse.
func twoSecondSweep() sweep.Params {
	p := sweep.Defaults()
	p.Seconds = 2
	p.Silence, p.Tail = 0.3, 0.5
	return p
}

// recordSweep plays p into a room (direct sound after delay samples, a reflection refl samples later at gain g)
// recorded at fs, with a2·x² distortion and quiet noise, starting lead seconds before the stimulus.
func recordSweep(p sweep.Params, fs, delay, refl int, g, a2, lead float64) []float64 {
	q := p
	q.FS = fs
	s := q.Stimulus()
	ir := make([]float64, delay+refl+1)
	ir[delay] = 1
	ir[delay+refl] += g
	for i, x := range s {
		s[i] = x + a2*x*x
	}
	y := sweep.Convolve(s, ir)
	off := int(math.Round(lead * float64(fs)))
	rec := make([]float64, off+len(y)+fs/4)
	copy(rec[off:], y)
	rng := rand.New(rand.NewSource(1))
	for i := range rec {
		rec[i] += 1e-5 * rng.NormFloat64()
	}
	return rec
}

func sweepJSON(p sweep.Params) string {
	b, _ := json.Marshal(p)
	return string(b)
}

func startRecording(t *testing.T) (*harness, string, string) {
	t.Helper()
	dir, cal := t.TempDir(), t.TempDir()
	h := startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir, CalDir: cal})
	return h, dir, cal
}

func TestRecordingBecomesAMeasurement(t *testing.T) {
	h, dir, _ := startRecording(t)
	p := twoSecondSweep()
	const fs = 44100
	rec := recordSweep(p, fs, 120, 143, -0.35, 0.05, 0.4) // reflection 3.24 ms after the direct sound
	body := fmt.Sprintf(`{"name":"umik left","channel":2,"wav":%q,"sweep":%s}`, b64(wavio.EncodePCM24(fs, rec)), sweepJSON(p))
	code, m := h.do("POST", "/api/measure/recording", body)
	if code != 200 {
		t.Fatalf("recording: %d %v", code, m)
	}
	if m["origin"] != "recording" || m["method"] != "farina" || m["fs"] != 48000.0 || m["channel"] != 2.0 || m["name"] != "umik left" {
		t.Fatalf("measurement %v", m)
	}
	an := m["analysis"].(map[string]any)
	if math.Abs(an["peakMs"].(float64)-3) > 0.03 || an["polarity"] != 1.0 || math.Abs(an["reflectionMs"].(float64)-143.0/fs*1000) > 0.3 {
		t.Fatalf("analysis %v", an)
	}
	info := m["recording"].(map[string]any)
	if info["sampleRate"] != float64(fs) || info["bits"] != 24.0 || info["cal"] != nil {
		t.Fatalf("recording info %v", info)
	}
	if n, ok := info["noiseDb"].(float64); !ok || n > -40 {
		t.Fatalf("noise before the arrival %v, want it stored and low for a clean take", info["noiseDb"])
	}
	if at := info["sweepAt"].(float64); math.Abs(at-(0.4+p.Silence+120.0/fs)) > 2.0/fs {
		t.Fatalf("sweep found at %v", at)
	}
	if _, has := m["distortion"]; has {
		t.Fatal("the reply carries the distortion; it belongs to /api/measure/{id}/distortion")
	}
	if r, _ := m["response"].([]any); len(r) == 0 {
		t.Fatal("no response in the reply")
	}
	id := m["id"].(string)
	if !strings.HasSuffix(id, "-ch2") {
		t.Fatalf("id %q", id)
	}
	// Listed without the heavy parts; fetched with them; on disk.
	_, st := h.do("GET", "/api/measure", "")
	list := st["measurements"].([]any)
	if len(list) != 1 {
		t.Fatalf("list %v", st)
	}
	if _, has := list[0].(map[string]any)["distortion"]; has {
		t.Fatal("listing carries the distortion data")
	}
	_, one := h.do("GET", "/api/measure/"+id, "")
	if _, has := one["distortion"]; has {
		t.Fatal("GET carries the distortion; it belongs to /api/measure/{id}/distortion")
	}
	// Distortion comes from the same endpoint as a unit sweep's, in the same shape.
	code, d := h.do("GET", "/api/measure/"+id+"/distortion", "")
	if code != 200 || d["id"] != id || d["fs"] != float64(fs) || fmt.Sprint(d["orders"]) != "[2 3 4 5]" {
		t.Fatalf("distortion: %d id %v fs %v orders %v", code, d["id"], d["fs"], d["orders"])
	}
	sw := d["sweep"].(map[string]any)
	if sw["startHz"] != p.From || math.Abs(sw["rateS"].(float64)-p.Rate()) > 1e-9 || d["topHz"] != math.Min(p.To, 0.45*fs) || len(d["harmonics"].([]any)) != 4 {
		t.Fatalf("distortion sweep %v top %v", sw, d["topHz"])
	}
	pts := d["points"].([]any)
	if len(pts) < 50 {
		t.Fatalf("%d distortion points", len(pts))
	}
	// x + 0.05·x² at −6 dBFS: H2 is 0.05·0.5/2, −30 dB, read at 1 kHz.
	var at1k map[string]any
	for _, x := range pts {
		pt := x.(map[string]any)
		if at1k == nil || math.Abs(math.Log(pt["hz"].(float64)/1000)) < math.Abs(math.Log(at1k["hz"].(float64)/1000)) {
			at1k = pt
		}
	}
	hd2 := at1k["h"].([]any)[0].(float64)
	if want := 20 * math.Log10(0.05*math.Pow(10, p.LevelDB/20)/2); math.Abs(hd2-want) > 1.5 || at1k["thdPct"].(float64) <= 0 || at1k["noise"].([]any)[0] == nil {
		t.Fatalf("1 kHz point %v, want H2 %.1f dB", at1k, want)
	}
	if code, _ := h.do("GET", "/api/measure/"+id+"/distortion?order=3", ""); code != 400 {
		t.Fatalf("options on a recording's stored distortion: %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, id+".json")); err != nil {
		t.Fatal(err)
	}
	// The stored measurement feeds the existing analyses unchanged.
	if code, _ := h.do("GET", "/api/measure/"+id+"/detail", ""); code != 200 {
		t.Fatalf("detail: %d", code)
	}
	// It survives a restart.
	h2 := startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir, CalDir: t.TempDir()})
	_, again := h2.do("GET", "/api/measure/"+id, "")
	if again["origin"] != "recording" || again["recording"] == nil {
		t.Fatalf("reloaded %v", again["recording"])
	}
}

func TestRecordingRefusesWhatItCannotUse(t *testing.T) {
	h, _, _ := startRecording(t)
	p := twoSecondSweep()
	const fs = 48000
	good := recordSweep(p, fs, 50, 100, 0.2, 0, 0.2)
	post := func(body string) (int, string) {
		code, out := h.do("POST", "/api/measure/recording", body)
		e, _ := out["error"].(string)
		return code, e
	}
	// Clipped.
	loud := make([]float64, len(good))
	for i, v := range good {
		loud[i] = math.Max(-1, math.Min(1, v*4))
	}
	if code, e := post(fmt.Sprintf(`{"name":"x","channel":2,"wav":%q,"sweep":%s}`, b64(wavio.EncodePCM24(fs, loud)), sweepJSON(p))); code != 400 || !strings.Contains(e, "clip") {
		t.Fatalf("clipped: %d %s", code, e)
	}
	// No sweep in it.
	rng := rand.New(rand.NewSource(2))
	noise := make([]float64, 4*fs)
	for i := range noise {
		noise[i] = 0.01 * rng.NormFloat64()
	}
	if code, e := post(fmt.Sprintf(`{"name":"x","channel":2,"wav":%q,"sweep":%s}`, b64(wavio.EncodePCM24(fs, noise)), sweepJSON(p))); code != 400 || !strings.Contains(e, "no sweep") {
		t.Fatalf("noise: %d %s", code, e)
	}
	wav := b64(wavio.EncodePCM24(fs, good))
	for name, body := range map[string]string{
		"channel":     fmt.Sprintf(`{"name":"x","channel":9,"wav":%q,"sweep":%s}`, wav, sweepJSON(p)),
		"no channel":  fmt.Sprintf(`{"name":"x","wav":%q,"sweep":%s}`, wav, sweepJSON(p)),
		"bad sweep":   fmt.Sprintf(`{"name":"x","channel":2,"wav":%q,"sweep":{"from":0}}`, wav),
		"not a wav":   fmt.Sprintf(`{"name":"x","channel":2,"wav":"bm90IGEgd2F2","sweep":%s}`, sweepJSON(p)),
		"stereo":      fmt.Sprintf(`{"name":"x","channel":2,"wav":%q,"sweep":%s}`, b64(wavio.EncodePCM24(fs, good, good)), sweepJSON(p)),
		"file ch":     fmt.Sprintf(`{"name":"x","channel":2,"fileChannel":1,"wav":%q,"sweep":%s}`, wav, sweepJSON(p)),
		"ir length":   fmt.Sprintf(`{"name":"x","channel":2,"wav":%q,"sweep":%s,"irSeconds":30}`, wav, sweepJSON(p)),
		"unknown key": fmt.Sprintf(`{"name":"x","channel":2,"wav":%q,"sweep":%s,"gain":3}`, wav, sweepJSON(p)),
	} {
		if code, e := post(body); code != 400 {
			t.Errorf("%s: %d %s", name, code, e)
		}
	}
	if code, _ := post(fmt.Sprintf(`{"name":"x","channel":2,"wav":%q,"sweep":%s,"cal":"nope"}`, wav, sweepJSON(p))); code != 404 {
		t.Fatalf("unknown calibration: %d", code)
	}
	// A stereo file with the channel named works; omitted sweep fields take the defaults.
	q := sweep.Defaults()
	q.Seconds = 2
	rec := recordSweep(q, fs, 50, 100, 0.2, 0, 0.2)
	if code, e := post(fmt.Sprintf(`{"name":"x","channel":-1,"fileChannel":1,"wav":%q,"sweep":{"seconds":2}}`, b64(wavio.EncodePCM24(fs, make([]float64, len(rec)), rec)))); code != 200 {
		t.Fatalf("stereo with fileChannel and default sweep fields: %d %s", code, e)
	}
}

func TestCalibrationFilesAndTheirUse(t *testing.T) {
	h, _, calDir := startRecording(t)
	code, c := h.do("POST", "/api/mic/cal", fmt.Sprintf(`{"fileName":"7012345_90deg.txt","text":%q}`, umikCal))
	if code != 200 || c["id"] != "7012345-90" || c["angle"] != 90.0 || c["serial"] != "7012345" || c["sensFactorDb"] != -1.378 || c["points"] != 5.0 {
		t.Fatalf("90° upload: %d %v", code, c)
	}
	code, c = h.do("POST", "/api/mic/cal", fmt.Sprintf(`{"fileName":"7012345.txt","name":"UMIK-1 on axis","text":%q}`, umikCal))
	if code != 200 || c["id"] != "7012345-0" || c["angle"] != 0.0 || c["name"] != "UMIK-1 on axis" {
		t.Fatalf("0° upload: %d %v", code, c)
	}
	// A serial that merely contains 90 is not the 90° file.
	code, c = h.do("POST", "/api/mic/cal", `{"fileName":"7090123.txt","text":"\"Sens Factor =-1dB, SERNO: 7090123\"\n20 0\n20000 1\n"}`)
	if code != 200 || c["id"] != "7090123-0" || c["angle"] != 0.0 {
		t.Fatalf("serial with 90 in it: %d %v", code, c)
	}
	h.do("DELETE", "/api/mic/cal/7090123-0", "")
	// Explicit angle wins over the file name; a file without a serial is named after its file.
	code, c = h.do("POST", "/api/mic/cal", `{"fileName":"my mic 90.txt","angle":0,"text":"20 0\n20000 1\n"}`)
	if code != 200 || c["id"] != "my_mic_90-0" || c["angle"] != 0.0 {
		t.Fatalf("plain upload: %d %v", code, c)
	}
	for name, body := range map[string]string{
		"garbage": `{"fileName":"x.txt","text":"hello"}`,
		"angle":   fmt.Sprintf(`{"fileName":"x.txt","angle":45,"text":%q}`, umikCal),
		"no name": `{"text":"20 0\n20000 1\n"}`,
	} {
		if code, _ := h.do("POST", "/api/mic/cal", body); code != 400 {
			t.Errorf("%s: %d", name, code)
		}
	}
	_, list := h.do("GET", "/api/mic/cal", "")
	cals := list["cals"].([]any)
	if len(cals) != 3 || cals[0].(map[string]any)["id"] != "7012345-0" {
		t.Fatalf("list %v", list)
	}
	// Persisted outside the measurements directory, and reloaded.
	if _, err := os.Stat(filepath.Join(calDir, "7012345-90.json")); err != nil {
		t.Fatal(err)
	}
	h2 := startWith(t, newFakeUnit(t), gateway.Config{DataDir: t.TempDir(), CalDir: calDir})
	if _, l2 := h2.do("GET", "/api/mic/cal", ""); len(l2["cals"].([]any)) != 3 {
		t.Fatalf("after restart %v", l2)
	}

	// A recording through the 0° file: calibrated, with an SPL offset.
	p := twoSecondSweep()
	const fs = 48000
	rec := recordSweep(p, fs, 50, 100, 0.2, 0, 0.2)
	code, m := h.do("POST", "/api/measure/recording", fmt.Sprintf(`{"name":"cal","channel":3,"cal":"7012345-0","wav":%q,"sweep":%s}`, b64(wavio.EncodePCM24(fs, rec)), sweepJSON(p)))
	if code != 200 {
		t.Fatalf("calibrated recording: %d %v", code, m)
	}
	info := m["recording"].(map[string]any)
	if info["cal"] != "7012345-0" || math.Abs(info["splOffsetDb"].(float64)-(94+18+1.378+p.LevelDB)) > 1e-6 {
		t.Fatalf("recording info %v", info)
	}

	if code, _ := h.do("DELETE", "/api/mic/cal/7012345-90", ""); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := h.do("DELETE", "/api/mic/cal/7012345-90", ""); code != 404 {
		t.Fatalf("second delete: %d", code)
	}
	if _, err := os.Stat(filepath.Join(calDir, "7012345-90.json")); !os.IsNotExist(err) {
		t.Fatalf("file left behind: %v", err)
	}
}

func TestSweepDownload(t *testing.T) {
	h := start(t)
	code, hdr, body := h.raw("GET", "/api/sweep.wav?fs=44100&seconds=2&from=20&to=20000&level=-12&ch=L")
	if code != 200 || hdr.Get("Content-Type") != "audio/wav" || !strings.Contains(hdr.Get("Content-Disposition"), "odx-sweep") {
		t.Fatalf("download: %d %v", code, hdr)
	}
	f, err := wavio.Decode(body)
	if err != nil {
		t.Fatal(err)
	}
	p := sweep.Defaults()
	p.FS, p.Seconds, p.LevelDB = 44100, 2, -12
	want := p.Stimulus()
	if f.Rate != 44100 || len(f.Channels) != 2 || f.Frames() != len(want) {
		t.Fatalf("%d Hz, %d channels, %d frames (want %d)", f.Rate, len(f.Channels), f.Frames(), len(want))
	}
	for i, v := range want {
		if math.Abs(f.Channels[0][i]-v) > 1.0/(1<<22) || f.Channels[1][i] != 0 {
			t.Fatalf("frame %d: %v / %v, want %v on the left only", i, f.Channels[0][i], f.Channels[1][i], v)
		}
	}
	_, _, both := h.raw("GET", "/api/sweep.wav?seconds=2&marker=1")
	fb, _ := wavio.Decode(both)
	m := sweep.Defaults()
	m.Seconds, m.Marker = 2, true
	if fb.Rate != 48000 || fb.Frames() != len(m.Stimulus()) || fb.Channels[1][m.SweepStart()+1000] == 0 || fb.Channels[1][m.MarkerStart()+700] == 0 {
		t.Fatal("default: 48 kHz on both channels")
	}
	for _, q := range []string{"fs=22050", "from=abc", "level=3", "ch=C", "seconds=100", "nonsense=1"} {
		if code, _, _ := h.raw("GET", "/api/sweep.wav?"+q); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
	// The description: what the file holds and how long to record.
	code, d := h.do("GET", "/api/sweep?seconds=2&marker=true", "")
	if code != 200 {
		t.Fatalf("describe: %d %v", code, d)
	}
	sp := d["params"].(map[string]any)
	if sp["seconds"] != 2.0 || sp["marker"] != true || d["duration"].(float64) < 1.9 || d["sweepStart"].(float64) <= p.Silence || d["total"].(float64) <= d["duration"].(float64) {
		t.Fatalf("describe %v", d)
	}
}
