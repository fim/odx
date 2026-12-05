package gateway

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/resample"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/wavio"
)

const (
	unitRate   = 48000
	maxFIRTaps = 4096
)

// maxImportFrames bounds an imported impulse response at 48 kHz: 10 s is far more than any room decays in, and
// keeps the stored JSON and the memory it occupies sane.
const maxImportFrames = 10 * unitRate

// decodeWAV reads a base64 WAV and brings it to the unit's sample rate, refusing a file that would exceed
// maxFrames at that rate before doing the (slow) conversion. what names the thing being imported for the error.
func decodeWAV(b64, what string, maxFrames int) (*wavio.File, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("%w: wav is not base64", errBadRequest)
	}
	f, err := wavio.Decode(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	at48 := int(math.Ceil(float64(f.Frames()) * unitRate / float64(f.Rate)))
	if at48 > maxFrames {
		return nil, fmt.Errorf("%w: the %s has %d samples at 48 kHz; at most %d can be used", errBadRequest, what, at48, maxFrames)
	}
	if f.Rate != unitRate {
		for i, ch := range f.Channels {
			if f.Channels[i], err = resample.FIR(ch, f.Rate, unitRate); err != nil {
				return nil, fmt.Errorf("%w: %v", errBadRequest, err)
			}
		}
		f.Rate = unitRate
	}
	return f, nil
}

// tweeterRequest is what an import request says about the tweeter outputs (6, 7). The tweeter high-pass rule is
// always on: a filter on 6 or 7 is taken when it passes it, with no flag. tweeterProtectHz raises the rule's edge
// to the importer's real protection frequency (fir.Rules.WithTweeterEdge; never below 500 Hz).
// fullRangeOnHighOutputs is the one override: a statement that 6 and 7 drive full-range speakers, not tweeters,
// which lifts the rule for them and is logged. allowFullRangeHigh, which used to be both the only way onto 6 and 7
// and the switch that turned the rule off, is refused by name when it is true (false asked for nothing).
type tweeterRequest struct {
	AllowFullRangeHigh     bool    `json:"allowFullRangeHigh"`
	FullRangeOnHighOutputs bool    `json:"fullRangeOnHighOutputs"`
	TweeterProtectHz       float64 `json:"tweeterProtectHz"`
}

// rules are the upload rules the request asks for.
func (t tweeterRequest) rules() (fir.Rules, error) {
	if t.AllowFullRangeHigh {
		return fir.Rules{}, fmt.Errorf("%w: allowFullRangeHigh is no longer taken: a filter on outputs 6 and 7 is accepted when it passes the tweeter high-pass rule, with no flag; if outputs 6 and 7 drive full-range speakers rather than tweeters, say so with fullRangeOnHighOutputs", errBadRequest)
	}
	if t.FullRangeOnHighOutputs && t.TweeterProtectHz != 0 {
		return fir.Rules{}, fmt.Errorf("%w: tweeterProtectHz and fullRangeOnHighOutputs contradict each other: the first says outputs 6 and 7 drive tweeters, the second that they do not", errBadRequest)
	}
	rules, err := fir.DefaultRules().WithTweeterEdge(t.TweeterProtectHz)
	if err != nil {
		return fir.Rules{}, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	rules.FullRangeOnHighOutputs = t.FullRangeOnHighOutputs
	return rules, nil
}

// noteLiftedTweeterRule logs an import that goes to the unit with the tweeter rule lifted.
func (g *Gateway) noteLiftedTweeterRule(rules fir.Rules, path, name string) {
	if rules.FullRangeOnHighOutputs {
		g.log.Warn("import: tweeter high-pass rule lifted: the request states that outputs 6 and 7 drive full-range speakers", "path", path, "profile", name)
	}
}

// postImportFIR installs a filter from a WAV file as a profile: {"name", "wav" (base64), "outputs": {left, right}
// for a mono or stereo file (default 2 and 3), or "channels": {"<file channel>": output} for anything else,
// and the tweeterRequest fields}. The file may be at any rate; it is converted to 48 kHz and must then fit 4096
// taps. The bypass is built by correct.ProfileWith: band-limited and tweeter outputs keep their filter in it.
func (g *Gateway) postImportFIR(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name     string                     `json:"name"`
		WAV      string                     `json:"wav"`
		Outputs  *struct{ Left, Right int } `json:"outputs"`
		Channels map[string]int             `json:"channels"`
		tweeterRequest
	}
	if err := decodeLimit(r, &req, 64<<20); err != nil {
		fail(w, err)
		return
	}
	rules, err := req.rules()
	if err != nil {
		fail(w, err)
		return
	}
	if err := unit.ValidProfileName(req.Name); err != nil {
		fail(w, err)
		return
	}
	if g.requireProfile(req.Name, false) == nil {
		fail(w, fmt.Errorf("%w: a profile named %q already exists; choose another name", errConflict, req.Name))
		return
	}
	f, err := decodeWAV(req.WAV, "filter", maxFIRTaps)
	if err != nil {
		fail(w, err)
		return
	}
	// Which file channel goes to which output.
	placement := map[int]int{} // file channel → output
	switch {
	case len(req.Channels) > 0:
		for k, out := range req.Channels {
			ch, err := strconv.Atoi(k)
			if err != nil || ch < 0 || ch >= len(f.Channels) {
				fail(w, fmt.Errorf("%w: the file has %d channels; %q is not one of them", errBadRequest, len(f.Channels), k))
				return
			}
			placement[ch] = out
		}
	case len(f.Channels) == 1:
		l, rr := 2, 3
		if req.Outputs != nil {
			l, rr = req.Outputs.Left, req.Outputs.Right
		}
		placement[0] = l
		if rr != l {
			placement[-1] = rr // the same channel again, on the right
		}
	case len(f.Channels) == 2:
		l, rr := 2, 3
		if req.Outputs != nil {
			l, rr = req.Outputs.Left, req.Outputs.Right
		}
		placement[0], placement[1] = l, rr
	default:
		fail(w, fmt.Errorf("%w: the file has %d channels; say which goes where with \"channels\": {\"0\": 2, \"1\": 3, …}", errBadRequest, len(f.Channels)))
		return
	}
	filters := map[int][]float32{}
	for ch, out := range placement {
		src := f.Channels[max(ch, 0)]
		taps := make([]float32, maxFIRTaps)
		for i, v := range src {
			taps[i] = float32(v)
		}
		if _, dup := filters[out]; dup {
			fail(w, fmt.Errorf("%w: two file channels are sent to output %d", errBadRequest, out))
			return
		}
		filters[out] = taps
	}
	doc, err := correct.ProfileWith(filters, unitRate, rules)
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	if _, err := unit.ValidateImport(doc, req.Name, rules); err != nil {
		fail(w, err)
		return
	}
	g.noteLiftedTweeterRule(rules, r.URL.Path, req.Name)
	g.profileImport(w, r, req.Name, func(ctx context.Context, c *unit.Client) error {
		return c.ImportProfile(ctx, doc, req.Name, rules)
	})
}

// postImportMeasurement stores an impulse response from a WAV file as a measurement: {"name", "wav", "channel"
// (the output it stands for, 0–5, or -1/-2 for a side), "fileChannel" when the file has more than one}.
func (g *Gateway) postImportMeasurement(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		WAV         string `json:"wav"`
		Channel     *int   `json:"channel"`
		FileChannel *int   `json:"fileChannel"`
		// What the client says about it (purpose, tag, subject, target, run): stored as the context of an import
		// (ChainImport) when it says anything; an import that says nothing has no context, as before.
		contextRequest
	}
	if err := decodeLimit(r, &req, 64<<20); err != nil {
		fail(w, err)
		return
	}
	cr := req.contextRequest
	said := cr.Purpose != "" || cr.Tag != "" || cr.Subject != "" || cr.Target != nil || cr.Run != nil
	if said {
		if err := req.contextRequest.check(); err != nil {
			fail(w, err)
			return
		}
	}
	if req.Channel == nil || *req.Channel < -2 || *req.Channel > 7 {
		fail(w, fmt.Errorf("%w: channel must be an output 0–7, or -1 (left side) / -2 (right side)", errBadRequest))
		return
	}
	f, err := decodeWAV(req.WAV, "impulse response", maxImportFrames)
	if err != nil {
		fail(w, err)
		return
	}
	pick := 0
	switch {
	case req.FileChannel != nil:
		pick = *req.FileChannel
	case len(f.Channels) > 1:
		fail(w, fmt.Errorf("%w: the file has %d channels; say which with \"fileChannel\"", errBadRequest, len(f.Channels)))
		return
	}
	if pick < 0 || pick >= len(f.Channels) {
		fail(w, fmt.Errorf("%w: the file has %d channels; %d is not one of them", errBadRequest, len(f.Channels), pick))
		return
	}
	h := f.Channels[pick]
	var pk float64
	for _, v := range h {
		pk = math.Max(pk, math.Abs(v))
	}
	if pk == 0 {
		fail(w, fmt.Errorf("%w: the file is silent", errBadRequest))
		return
	}
	// The peak is reported as the file had it; the rate conversion rescales samples to keep the response.
	m := &Measurement{
		Name: req.Name, Channel: *req.Channel, Origin: "import", At: time.Now(), FS: unitRate,
		MicPeakDBFS: 20 * math.Log10(f.Peaks[pick]), Analysis: measure.Analyse(h, unitRate), H: h,
	}
	if said { // what played is not known: the file was measured elsewhere
		c := req.contextRequest
		m.Context = &MeasureContext{Purpose: c.Purpose, Tag: c.Tag, Subject: c.Subject, Target: c.Target, Run: c.Run, Chain: ChainImport, EQ: EQUnverified}
	}
	if err := g.measure.store.put(m); err != nil {
		fail(w, fmt.Errorf("store measurement: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, g.shown(m).view(0, false))
}
