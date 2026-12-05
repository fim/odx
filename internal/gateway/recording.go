package gateway

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/miccal"
	"github.com/fim/odx/internal/sweep"
	"github.com/fim/odx/internal/wavio"
)

// Measuring with any microphone: the gateway hands out a sweep file (GET /api/sweep.wav), something plays it while
// something else records it, and the recording comes back (POST /api/measure/recording) to be deconvolved into an
// impulse response that joins the measurement store like a unit sweep. The unit is not involved; nothing here
// touches it.

const (
	// OriginRecording marks a measurement made from a microphone recording of our own sweep.
	OriginRecording = "recording"
	// MethodFarina is how its impulse was found: Farina's swept-sine deconvolution.
	MethodFarina = "farina"
	// maxRecordingSeconds bounds an uploaded recording: the longest sweep (30 s) with its silences and margins fits.
	maxRecordingSeconds = 60
	// maxRecordingBody bounds the request: 60 s of 96 kHz stereo float is 46 MB, 61 MB as base64.
	maxRecordingBody = 96 << 20
)

// RecordingInfo is what a recorded measurement keeps about how it was made.
type RecordingInfo struct {
	Sweep      sweep.Params `json:"sweep"`
	SampleRate int          `json:"sampleRate"` // of the recording, before conversion to 48 kHz
	Bits       int          `json:"bits"`
	Float      bool         `json:"float,omitempty"`
	SweepAt    float64      `json:"sweepAt"`            // seconds into the recording at which the sweep arrived
	MarkerAt   *float64     `json:"markerAt,omitempty"` // likewise the marker, when the sweep had one
	Cal        string       `json:"cal,omitempty"`      // the calibration removed, by ID
	CalName    string       `json:"calName,omitempty"`
	// SPLOffsetDB turns the response into SPL (response dB + offset); present only with a calibration that states
	// the microphone's sensitivity.
	SPLOffsetDB        *float64 `json:"splOffsetDb,omitempty"`
	DistortionWindowMs float64  `json:"distortionWindowMs,omitempty"`
	// Via is "streamer" for an automatic measurement: the gateway played the sweep through the DEQX's streamer and
	// recorded it from Device itself.
	Via    string `json:"via,omitempty"`
	Device string `json:"device,omitempty"`
	// NoiseDB is the deconvolution's level just before the arrival, relative to the impulse's peak (sweep.Result):
	// noise during the sweep raises it. Compare takes of one session.
	NoiseDB *float64 `json:"noiseDb,omitempty"`
}

// sweepParams reads a sweep from a query: fs, from, to, seconds, level, fadeIn, fadeOut, silence, tail, marker. Absent
// keys take sweep.Defaults(); other keys, besides those in extra, are refused.
func sweepParams(q url.Values, extra ...string) (sweep.Params, error) {
	p := sweep.Defaults()
	floats := map[string]*float64{
		"from": &p.From, "to": &p.To, "seconds": &p.Seconds, "level": &p.LevelDB,
		"fadeIn": &p.FadeIn, "fadeOut": &p.FadeOut, "silence": &p.Silence, "tail": &p.Tail,
	}
	for k, vs := range q {
		v := vs[0]
		switch dst, ok := floats[k]; {
		case ok:
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return p, fmt.Errorf("%w: %s=%q is not a number", errBadRequest, k, v)
			}
			*dst = f
		case k == "fs":
			n, err := strconv.Atoi(v)
			if err != nil {
				return p, fmt.Errorf("%w: fs=%q is not a sample rate", errBadRequest, v)
			}
			p.FS = n
		case k == "marker":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return p, fmt.Errorf("%w: marker=%q is not true or false", errBadRequest, v)
			}
			p.Marker = b
		default:
			known := false
			for _, e := range extra {
				known = known || k == e
			}
			if !known {
				return p, fmt.Errorf("%w: unknown parameter %q", errBadRequest, k)
			}
		}
	}
	if err := p.Validate(); err != nil {
		return p, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	return p, nil
}

// getSweep describes the sweep a query names: the parameters with defaults filled in, the synchronised sweep length,
// where it starts in the file, and the file's length, all in seconds. A recording should run at least total plus
// the playback chain's latency.
func (g *Gateway) getSweep(w http.ResponseWriter, r *http.Request) {
	p, err := sweepParams(r.URL.Query())
	if err != nil {
		fail(w, err)
		return
	}
	fs := float64(p.FS)
	writeJSON(w, http.StatusOK, map[string]any{
		"params":     p,
		"duration":   p.Duration(),
		"sweepStart": float64(p.SweepStart()) / fs,
		"total":      float64(len(p.Stimulus())) / fs,
		"rates":      sweep.Rates,
	})
}

// getSweepWAV downloads the sweep as a 24-bit stereo WAV: ch=L or R puts it on that side only (the other silent),
// anything else on both.
func (g *Gateway) getSweepWAV(w http.ResponseWriter, r *http.Request) {
	p, err := sweepParams(r.URL.Query(), "ch")
	if err != nil {
		fail(w, err)
		return
	}
	chans, ch, err := p.Stereo(r.URL.Query().Get("ch"))
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	name := fmt.Sprintf("odx-sweep-%g-%gHz-%gs-%gdB-%gk-%s", p.From, p.To, p.Seconds, p.LevelDB, float64(p.FS)/1000, ch)
	if p.Marker {
		name += "-marker"
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, name+".wav"))
	_, _ = w.Write(wavio.EncodePCM24(p.FS, chans...))
}

// postRecording analyses a recording of one of our sweeps and stores the result: {"name", "channel" (the output it
// stands for: 0–7, or -1/-2 for a side), "wav" (base64, any rate, PCM or float), "fileChannel" (needed when the file
// has more than one), "sweep" (the parameters it was generated with; omitted fields take the defaults), "cal" (a
// calibration ID), "irSeconds" (impulse length, default 1)}.
func (g *Gateway) postRecording(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string        `json:"name"`
		Channel     *int          `json:"channel"`
		WAV         string        `json:"wav"`
		FileChannel *int          `json:"fileChannel"`
		Sweep       *sweep.Params `json:"sweep"`
		Cal         string        `json:"cal"`
		IRSeconds   float64       `json:"irSeconds"`
		// Play is the playback (POST /api/play) that played the sweep: its context is the measurement's, and a
		// playback that did not play to the end is refused.
		Play string `json:"play"`
		// Device names the input the recording was made with, as the recorder knows it (a browser's label).
		Device string `json:"device"`
		contextRequest
	}
	p := sweep.Defaults()
	req.Sweep = &p // fields the client leaves out keep their defaults
	if err := decodeLimit(r, &req, maxRecordingBody); err != nil {
		fail(w, err)
		return
	}
	if req.Channel == nil || *req.Channel < -2 || *req.Channel > 7 {
		fail(w, fmt.Errorf("%w: channel must be an output 0–7, or -1 (left side) / -2 (right side)", errBadRequest))
		return
	}
	if req.Sweep == nil {
		req.Sweep = &p
	}
	if err := req.contextRequest.check(); err != nil {
		fail(w, err)
		return
	}
	if err := req.Sweep.Validate(); err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	var played *MeasureContext
	if req.Play != "" {
		c, err := g.playedContext(req.Play)
		if err != nil {
			fail(w, err)
			return
		}
		played = c
	}
	var cal *calEntry
	if req.Cal != "" {
		c, ok := g.cals.get(req.Cal)
		if !ok {
			fail(w, fmt.Errorf("%w: no calibration %q", errNotFound, req.Cal))
			return
		}
		cal = c
	}
	raw, err := base64.StdEncoding.DecodeString(req.WAV)
	if err != nil {
		fail(w, fmt.Errorf("%w: wav is not base64", errBadRequest))
		return
	}
	f, err := wavio.Decode(raw)
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	if secs := float64(f.Frames()) / float64(f.Rate); secs > maxRecordingSeconds {
		fail(w, fmt.Errorf("%w: the recording is %.0f s long; at most %d s can be used", errBadRequest, secs, maxRecordingSeconds))
		return
	}
	pick := 0
	switch {
	case req.FileChannel != nil:
		pick = *req.FileChannel
	case len(f.Channels) > 1:
		fail(w, fmt.Errorf("%w: the recording has %d channels; say which holds the microphone with \"fileChannel\"", errBadRequest, len(f.Channels)))
		return
	}
	if pick < 0 || pick >= len(f.Channels) {
		fail(w, fmt.Errorf("%w: the recording has %d channels; %d is not one of them", errBadRequest, len(f.Channels), pick))
		return
	}
	opts := sweep.Options{OutFS: unitRate, IRSeconds: req.IRSeconds}
	if cal != nil {
		opts.Cal = &cal.Cal
	}
	res, err := sweep.Analyse(f.Channels[pick], f.Rate, *req.Sweep, opts)
	switch {
	case errors.Is(err, sweep.ErrNoSweep):
		fail(w, fmt.Errorf("%w: no sweep found in the recording: check the input device, and that the sweep played and was heard", errBadRequest))
		return
	case err != nil:
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	case res.Clipped:
		fail(w, fmt.Errorf("%w: the recording clipped (peak %.1f dBFS); turn the playback down and measure again", errBadRequest, res.PeakDBFS))
		return
	}
	info := &RecordingInfo{Sweep: *req.Sweep, SampleRate: f.SourceRate, Bits: f.Bits, Float: f.Float}
	if d := strings.TrimSpace(req.Device); d != "" {
		if r := []rune(d); len(r) > 120 {
			d = string(r[:120])
		}
		info.Device = "browser: " + d
	}
	if played != nil {
		info.Via = "streamer"
	}
	// The sweep played through the unit's normal chain: the playback's context when the gateway played it, else what
	// the unit plays now (moments after a sweep played some other way).
	mctx := g.captureContext(req.contextRequest, ChainProfile)
	if played != nil {
		c := *played
		c.Purpose, c.Subject, c.Target, c.Run = mctx.Purpose, mctx.Subject, mctx.Target, mctx.Run
		if req.Tag != "" {
			c.Tag = mctx.Tag
		}
		mctx = &c
	}
	m := recordingMeasurement(req.Name, *req.Channel, res, info, cal, mctx)
	if err := g.measure.store.put(m); err != nil {
		fail(w, fmt.Errorf("store measurement: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, g.shown(m).view(0, false))
}

// recordingMeasurement is the measurement a recording's analysis makes: info says how it was recorded (the sweep,
// the file's format or the device); what the analysis found is added here.
func recordingMeasurement(name string, channel int, res *sweep.Result, info *RecordingInfo, cal *calEntry, mctx *MeasureContext) *Measurement {
	info.SweepAt, info.SPLOffsetDB, info.DistortionWindowMs = res.SweepAt, res.SPLOffsetDB, res.DistortionWindow*1000
	if !math.IsNaN(res.NoiseDB) && !math.IsInf(res.NoiseDB, 0) {
		n := math.Round(res.NoiseDB*10) / 10
		info.NoiseDB = &n
	}
	if res.MarkerAt >= 0 {
		info.MarkerAt = &res.MarkerAt
	}
	if cal != nil {
		info.Cal, info.CalName = cal.ID, cal.Name
	}
	return &Measurement{
		Name: name, Channel: channel, Origin: OriginRecording, At: time.Now(), FS: res.FS,
		MicPeakDBFS: res.PeakDBFS, Method: MethodFarina, Analysis: measure.Analyse(res.IR, res.FS), H: res.IR,
		Recording: info, Distortion: finiteDistortion(res.Distortion), Context: mctx,
	}
}

// finiteDistortion clears values JSON cannot carry (a silent band gives −Inf dB), keeping every point.
func finiteDistortion(d *measure.Distortion) *measure.Distortion {
	if d == nil {
		return nil
	}
	clean := func(v *float64) *float64 {
		if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
			return nil
		}
		return v
	}
	for i := range d.Points {
		pt := &d.Points[i]
		if math.IsNaN(pt.FundDB) || math.IsInf(pt.FundDB, 0) {
			pt.FundDB = -240
		}
		for j := range pt.H {
			pt.H[j], pt.Noise[j] = clean(pt.H[j]), clean(pt.Noise[j])
		}
		pt.THDPct, pt.THDNoisePct = clean(pt.THDPct), clean(pt.THDNoisePct)
	}
	return d
}

// ninety recognises a 90° calibration by name: miniDSP's "<serial>_90deg.txt", or "90°" / "90 deg" / a lone "90" as a
// word. A serial number that merely contains the digits 90 does not count.
var ninety = regexp.MustCompile(`(?i)(^|[^0-9])90(\s*(deg|degrees|°))?($|[^0-9])`)

// calEntry is a stored calibration file.
type calEntry struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	FileName   string     `json:"fileName,omitempty"`
	Angle      int        `json:"angle"` // 0 (on axis) or 90 (pointing up, for in-room seat measurements)
	UploadedAt time.Time  `json:"uploadedAt"`
	Cal        miccal.Cal `json:"cal"`
}

// calSummary is a calibration as listings show it: the curve's size, not the curve.
type calSummary struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	FileName     string    `json:"fileName,omitempty"`
	Angle        int       `json:"angle"`
	Serial       string    `json:"serial,omitempty"`
	SensFactorDB *float64  `json:"sensFactorDb,omitempty"`
	Points       int       `json:"points"`
	LowHz        float64   `json:"lowHz"`
	HighHz       float64   `json:"highHz"`
	UploadedAt   time.Time `json:"uploadedAt"`
}

func (c *calEntry) summary() calSummary {
	p := c.Cal.Points
	return calSummary{
		ID: c.ID, Name: c.Name, FileName: c.FileName, Angle: c.Angle, Serial: c.Cal.Serial,
		SensFactorDB: c.Cal.SensFactorDB, Points: len(p), LowHz: p[0].Hz, HighHz: p[len(p)-1].Hz, UploadedAt: c.UploadedAt,
	}
}

func (g *Gateway) getCals(w http.ResponseWriter, r *http.Request) {
	list := g.cals.list()
	out := make([]calSummary, len(list))
	for i, c := range list {
		out[i] = c.summary()
	}
	writeJSON(w, http.StatusOK, map[string]any{"cals": out})
}

// postCal stores a calibration file: {"text", "fileName"?, "name"?, "angle"?: 0 | 90}. Without an angle, a file
// name or name mentioning 90 (miniDSP ships "<serial>_90deg.txt") is the 90° file. The ID is "<serial>-<angle>",
// or the file name's when the file has no serial; uploading the same file again replaces it.
func (g *Gateway) postCal(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text     string `json:"text"`
		FileName string `json:"fileName"`
		Name     string `json:"name"`
		Angle    *int   `json:"angle"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	c, err := miccal.Parse(req.Text)
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	base := strings.TrimSuffix(req.FileName, ".txt")
	base = strings.TrimSuffix(base, ".TXT")
	angle := 0
	switch {
	case req.Angle != nil:
		angle = *req.Angle
	case ninety.MatchString(req.FileName) || ninety.MatchString(req.Name):
		angle = 90
	}
	if angle != 0 && angle != 90 {
		fail(w, fmt.Errorf("%w: angle must be 0 or 90", errBadRequest))
		return
	}
	stem := fileName(c.Serial)
	if stem == "" {
		stem = fileName(base)
	}
	if stem == "" {
		stem = fileName(req.Name)
	}
	if stem == "" {
		fail(w, fmt.Errorf("%w: the file has no serial number; give it a fileName or name", errBadRequest))
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.TrimSpace(req.FileName)
	}
	if name == "" {
		name = stem
	}
	e := &calEntry{
		ID: fmt.Sprintf("%.60s-%d", stem, angle), Name: name, FileName: req.FileName, Angle: angle,
		UploadedAt: time.Now().UTC(), Cal: *c,
	}
	if err := g.cals.put(e); err != nil {
		fail(w, fmt.Errorf("store calibration: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, e.summary())
}

func (g *Gateway) deleteCal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := g.cals.remove(id); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}
