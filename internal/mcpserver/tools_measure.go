package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/apierr"
	"github.com/fim/odx/internal/average"
	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/wavio"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---- measurements ----

type measureID struct {
	ID string `json:"id" jsonschema:"The measurement's id, from odx_measure_list."`
}

type measureShow struct {
	ID             string   `json:"id" jsonschema:"The measurement's id, from odx_measure_list."`
	GateMs         *float64 `json:"gateMs,omitempty" jsonschema:"Window after the impulse peak in ms for the response; default: the measurement's suggested gate (just before the first reflection)."`
	Points         int      `json:"points,omitempty" jsonschema:"How many points of the gated 1/48-octave response (20 Hz-20 kHz) to return, evenly thinned; 0 returns all (about 480)."`
	ImpulseSamples int      `json:"impulseSamples,omitempty" jsonschema:"Also return this many raw impulse samples (0 = none, at most 9600)."`
	ImpulseStart   *int     `json:"impulseStart,omitempty" jsonschema:"First impulse sample to return; default 1 ms before the peak."`
}

type measureSweep struct {
	Channel        int     `json:"channel" jsonschema:"What to sweep: output 0-5 (one driver), or -1 for the whole left side and -2 for the whole right side. Outputs 6 and 7 (tweeters) are never swept."`
	LevelDB        float64 `json:"levelDb" jsonschema:"Master volume during the sweep in dB; at most the gateway's sweep ceiling (odx_measure_list maxSweepDb). Start low (-40) and raise only if the microphone peak is too quiet."`
	Name           string  `json:"name,omitempty" jsonschema:"A label for the stored measurement, e.g. 'L seat'."`
	Filter         string  `json:"filter,omitempty" jsonschema:"Measurement filter on the unit during the sweep: empty for none (a single driver), flat (a unit impulse, the whole speaker through its crossover), or profile (the active profile's filter for filterChannels, so its correction is in the measurement; whether the unit's EQ is in a setup-mode sweep is unverified). A whole-side sweep needs flat or profile."`
	FilterChannels []int   `json:"filterChannels,omitempty" jsonschema:"With filter flat or profile: the outputs the filter goes on (never 6 or 7), e.g. [0,2] for a left side whose bass and main are outputs 0 and 2. With profile they must all carry the same filter."`
	FilterProfile  string  `json:"filterProfile,omitempty" jsonschema:"With filter profile: another profile's filter instead of the active one's."`
	Purpose        string  `json:"purpose,omitempty" jsonschema:"design (default) or validation: why the measurement is taken, kept with it."`
	Tag            string  `json:"tag,omitempty" jsonschema:"Free text kept with the measurement, e.g. a compare session's ID."`
	Subject        string  `json:"subject,omitempty" jsonschema:"What is measured, kept with it so pickers can offer the right sweeps: speaker (a whole speaker from about 1 m, for speaker correction), driver (one driver near-field) or seat (the listening position, for room EQ and validation)."`
	Points         int     `json:"points,omitempty" jsonschema:"Points of the returned response, as for odx_measure_show."`
}

type measureRename struct {
	ID   string `json:"id" jsonschema:"The measurement's id, from odx_measure_list."`
	Name string `json:"name" jsonschema:"The new name (1-128 characters). The id stays, so groups, notes and comparisons that use it are unaffected."`
}

type measureArchive struct {
	ID       string `json:"id" jsonschema:"The measurement's id, from odx_measure_list."`
	Archived bool   `json:"archived" jsonschema:"true hides it from the pages' lists and pickers by default (it stays usable everywhere); false brings it back."`
}

type measureExport struct {
	ID     string `json:"id" jsonschema:"The measurement's id."`
	Inline bool   `json:"inline,omitempty" jsonschema:"Embed the WAV (mono float32, often several hundred KB) as base64 in the result. Without it a resource link (odx://measurements/{id}/impulse.wav) is returned."`
}

const maxImpulseSamples = 9600

func measureTools() []toolDef {
	pts := func(n int) func(*jsonschema.Schema) { return dflt(n) }
	return []toolDef{
		def("odx_measure_list", "List measurements",
			"Measurement state and the stored sweeps: setup (unit in setup mode), connected (measurement engine "+
				"reachable), running and stage of a sweep in progress, maxSweepDb (the sweep level ceiling) and "+
				"measurements (id, name, channel: an output 0-5, -1/-2 the left/right side, -3 both speakers together "+
				"(L+R, from a live measurement of music; neither side, so room EQ, groups and Validate's left/right "+
				"refuse it), levelDb, at, fs, micPeakDbfs, analysis with peakMs, reflectionMs, gateMs, noiseDb). Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				v, err := g.json(ctx, http.MethodGet, "/api/measure", nil)
				if err != nil {
					return nil, err
				}
				return jsonResult(round(v, 6))
			}),
		def("odx_measure_show", "Show measurement",
			"One measurement with its analysis and its gated frequency response (absolute dB), thinned to points. "+
				"Optionally a slice of the raw impulse response. Read-only.",
			readOnly, props(map[string][]func(*jsonschema.Schema){"points": {pts(96), rng(0, 1000)}, "impulseSamples": {rng(0, maxImpulseSamples)}, "gateMs": {rng(0.1, 10000)}}),
			func(ctx context.Context, g *gateway, in measureShow) (*mcp.CallToolResult, error) {
				v, err := g.json(ctx, http.MethodGet, "/api/measure/"+esc(in.ID)+query("gate", in.GateMs, "h", "0"), nil)
				if err != nil {
					return nil, err
				}
				m, err := object(v)
				if err != nil {
					return nil, err
				}
				if in.ImpulseSamples > 0 {
					// The WAV is the impulse as float32 binary: a fraction of the size of the JSON array, and
					// precise far beyond the 4 digits returned.
					b, _, err := g.raw(ctx, http.MethodGet, "/api/measure/"+esc(in.ID)+"/wav", nil)
					if err != nil {
						return nil, err
					}
					f, err := wavio.Decode(b)
					if err != nil || len(f.Channels) == 0 {
						return nil, fmt.Errorf("the gateway's impulse WAV could not be read: %v", err)
					}
					m["impulse"] = impulseSlice(f.Channels[0], m, in.ImpulseStart, in.ImpulseSamples)
				}
				thin(m, in.Points, "response")
				return jsonResult(round(m, sigDigits))
			}),
		def("odx_measure_sweep", "Run a sweep",
			"Plays a log sweep through the unit and records it with the measurement microphone, storing the result. "+
				"Requires setup mode (odx_setup_mode on). Sets Master to levelDb for the sweep, which is audible and "+
				"refused above the sweep ceiling; tweeter outputs 6 and 7 are never swept. Takes 10-30 s. Returns the "+
				"stored measurement with its analysis and gated response.",
			write, props(map[string][]func(*jsonschema.Schema){
				"channel": {rng(-2, 5)}, "levelDb": {rng(-127, 0)}, "filter": {enum("", "flat", "profile")}, "points": {pts(96), rng(0, 1000)},
				"purpose": {enum(purposeEnum()...)}, "tag": {maxTagLen}, "subject": {enum(subjectEnum()...)},
			}),
			func(ctx context.Context, g *gateway, in measureSweep) (*mcp.CallToolResult, error) {
				body := map[string]any{"channel": in.Channel, "levelDb": in.LevelDB, "name": in.Name, "filter": in.Filter}
				if len(in.FilterChannels) > 0 {
					body["filterChannels"] = in.FilterChannels
				}
				for k, v := range map[string]string{"filterProfile": in.FilterProfile, "purpose": in.Purpose, "tag": in.Tag, "subject": in.Subject} {
					if v != "" {
						body[k] = v
					}
				}
				v, err := g.json(ctx, http.MethodPost, "/api/measure/sweep", body)
				if err != nil {
					return nil, err
				}
				m, err := object(v)
				if err != nil {
					return nil, err
				}
				thin(m, in.Points, "response")
				return jsonResult(round(m, sigDigits))
			}),
		def("odx_measure_stop", "Stop sweep",
			"Stops a running sweep on the unit. Harmless when none is running.",
			writeIdem, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/measure/stop", nil)
			}),
		def("odx_measure_delete", "Delete measurement",
			"Deletes a stored measurement from the gateway. Destructive and permanent (export it first if needed). "+
				"The unit is not touched.",
			destroyIdem, nil, func(ctx context.Context, g *gateway, in measureID) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodDelete, "/api/measure/"+esc(in.ID), nil)
			}),
		def("odx_measure_rename", "Rename measurement",
			"Gives a stored measurement another name. Its id never changes, so the measurement groups, notes, "+
				"comparisons and contexts that refer to it are unaffected. Returns the measurement (no impulse).",
			writeIdem, nil, func(ctx context.Context, g *gateway, in measureRename) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPatch, "/api/measure/"+esc(in.ID), map[string]string{"name": in.Name})
			}),
		def("odx_measure_archive", "Archive measurement",
			"Archives a stored measurement (archived true) or brings it back (false). Archived measurements are "+
				"hidden from the web pages' lists and pickers unless asked for, and still work everywhere: nothing is "+
				"deleted. Prefer this to odx_measure_delete for a take that is not wanted any more.",
			writeIdem, nil, func(ctx context.Context, g *gateway, in measureArchive) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPatch, "/api/measure/"+esc(in.ID), map[string]bool{"archived": in.Archived})
			}),
		def("odx_measure_export", "Export impulse WAV",
			"The measurement's impulse response as a mono float32 WAV (what REW imports). Returns a resource link, "+
				"or the WAV itself (base64) with inline. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, in measureExport) (*mcp.CallToolResult, error) {
				uri := "odx://measurements/" + esc(in.ID) + "/impulse.wav"
				if !in.Inline { // the link is enough: check the measurement exists, without building the WAV twice
					if err := measurementExists(ctx, g, in.ID); err != nil {
						return nil, err
					}
					return &mcp.CallToolResult{Content: []mcp.Content{
						&mcp.TextContent{Text: fmt.Sprintf("Impulse of measurement %s as a mono float32 WAV: read the linked resource for the file, or call again with inline: true.", in.ID)},
						&mcp.ResourceLink{URI: uri, Name: in.ID + ".wav", MIMEType: "audio/wav"},
					}}, nil
				}
				b, _, err := g.raw(ctx, http.MethodGet, "/api/measure/"+esc(in.ID)+"/wav", nil)
				if err != nil {
					return nil, err
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{
					URI: uri, MIMEType: "audio/wav", Blob: b,
				}}}}, nil
			}),
	}
}

// measurementExists checks the stored list for id, which is cheap: the list carries no impulse data.
func measurementExists(ctx context.Context, g *gateway, id string) error {
	var list struct {
		Measurements []struct{ ID string } `json:"measurements"`
	}
	b, _, err := g.raw(ctx, http.MethodGet, "/api/measure", nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	for _, m := range list.Measurements {
		if m.ID == id {
			return nil
		}
	}
	return refused(&apierr.Error{Status: http.StatusNotFound, Message: fmt.Sprintf("no measurement %q", id)})
}

// impulseSlice cuts count samples out of the impulse h of measurement m, from start (default 1 ms before the peak).
func impulseSlice(h []float64, m map[string]any, start *int, count int) map[string]any {
	fs, _ := m["fs"].(float64)
	from := 0
	if start != nil {
		from = *start
	} else if a, ok := m["analysis"].(map[string]any); ok {
		pk, _ := a["peakIndex"].(float64)
		from = int(pk) - int(fs/1000)
	}
	from = max(0, min(from, len(h)))
	to := min(len(h), from+min(count, maxImpulseSamples))
	samples := make([]any, 0, to-from)
	for _, v := range h[from:to] {
		samples = append(samples, v)
	}
	return map[string]any{"start": from, "fs": fs, "total": len(h), "samples": samples}
}

// ---- analysis ----

type analysisResponse struct {
	ID         string   `json:"id" jsonschema:"The measurement's id."`
	EQ         string   `json:"eq,omitempty" jsonschema:"Simulate an EQ on the impulse first: unit (the bands on the unit now) or the name of a saved EQ set. The measured side's bands apply. Leave out for none."`
	GateMs     *float64 `json:"gateMs,omitempty" jsonschema:"Window after time zero in ms; default the measurement's suggested gate. Longer windows resolve lower frequencies (and include the room)."`
	FullRecord bool     `json:"fullRecord,omitempty" jsonschema:"Use the whole record after time zero instead of a gate (in-room, low-frequency view)."`
	Lo         *float64 `json:"lo,omitempty" jsonschema:"Lowest frequency in Hz (default 20)."`
	Hi         *float64 `json:"hi,omitempty" jsonschema:"Highest frequency in Hz (default 20000)."`
	Points     int      `json:"points,omitempty" jsonschema:"Number of log-spaced frequencies, at most 200."`
	Smooth     *float64 `json:"smooth,omitempty" jsonschema:"Fractional-octave smoothing width in octaves (e.g. 0.333 for 1/3 octave); default 1/12."`
}

type analysisDetail struct {
	ID         string   `json:"id" jsonschema:"The measurement's id."`
	EQ         string   `json:"eq,omitempty" jsonschema:"Simulate an EQ on the impulse first: unit (the bands on the unit now) or the name of a saved EQ set. The measured side's bands apply. Leave out for none."`
	GateMs     *float64 `json:"gateMs,omitempty" jsonschema:"Window after time zero in ms; default the measurement's suggested gate."`
	FullRecord bool     `json:"fullRecord,omitempty" jsonschema:"Use the whole record after time zero instead of a gate."`
	StepMs     *float64 `json:"stepMs,omitempty" jsonschema:"Length of the step response in ms after time zero (default 5, or the record if shorter). Past the first reflection (reflectionMs in the result) the step includes the room."`
	Lo         *float64 `json:"lo,omitempty" jsonschema:"Lowest frequency in Hz (default 20)."`
	Hi         *float64 `json:"hi,omitempty" jsonschema:"Highest frequency in Hz (default 20000)."`
	Points     int      `json:"points,omitempty" jsonschema:"Number of log-spaced frequencies."`
	Smooth     *float64 `json:"smooth,omitempty" jsonschema:"Fractional-octave smoothing width in octaves; default none."`
	StepPoints int      `json:"stepPoints,omitempty" jsonschema:"Thin the step response to this many points; 0 returns all."`
	Delay      string   `json:"delay,omitempty" jsonschema:"Time zero: fit (default; the delay that best straightens the phase over max(1/window, 200 Hz) to 10 kHz, between samples) or peak (the impulse's peak sample, as older results)."`
	Phase      string   `json:"phase,omitempty" jsonschema:"measured (default) or excess: the measured phase less the minimum phase its magnitude implies, i.e. what crossovers and delay add beyond a minimum-phase filter."`
	Polarity   string   `json:"polarity,omitempty" jsonschema:"auto (default: an impulse whose peak is negative is flipped first, reported as polarityFlipped) or asis."`
	Profile    string   `json:"profile,omitempty" jsonschema:"With correction: run the measurement through this profile's filter for its output (a whole-side sweep takes the side's one filter; refused for a multi-way profile whose outputs differ). Compare with the same call without it for before/after."`
	Bypass     bool     `json:"bypass,omitempty" jsonschema:"With profile: use the profile's bypass filter."`
}

type analysisWaterfall struct {
	ID     string   `json:"id" jsonschema:"The measurement's id."`
	EQ     string   `json:"eq,omitempty" jsonschema:"Simulate an EQ on the impulse first: unit (the bands on the unit now) or the name of a saved EQ set. The measured side's bands apply. Leave out for none."`
	Preset string   `json:"preset,omitempty" jsonschema:"room (15-500 Hz, 1/6 octave, slices every 5 ms to 200 ms: modes and ringing) or speaker (200 Hz-20 kHz over the measurement's gate)."`
	Lo     *float64 `json:"lo,omitempty" jsonschema:"Lowest frequency in Hz (overrides the preset)."`
	Hi     *float64 `json:"hi,omitempty" jsonschema:"Highest frequency in Hz (overrides the preset)."`
	EndMs  *float64 `json:"endMs,omitempty" jsonschema:"Where the analysis windows end, ms after time zero."`
	StepMs *float64 `json:"stepMs,omitempty" jsonschema:"Time between slices in ms."`
	RiseMs *float64 `json:"riseMs,omitempty" jsonschema:"Window rise time in ms."`
	Slices int      `json:"slices,omitempty" jsonschema:"Number of time slices, at most 60."`
	Points int      `json:"points,omitempty" jsonschema:"Frequencies per slice, at most 200."`
	Smooth *float64 `json:"smooth,omitempty" jsonschema:"Smoothing width in octaves."`
}

type analysisSpectrogram struct {
	ID       string   `json:"id" jsonschema:"The measurement's id."`
	EQ       string   `json:"eq,omitempty" jsonschema:"Simulate an EQ on the impulse first: unit (the bands on the unit now) or the name of a saved EQ set. The measured side's bands apply. Leave out for none."`
	Preset   string   `json:"preset,omitempty" jsonschema:"room or speaker: the frequency and time ranges to start from."`
	Lo       *float64 `json:"lo,omitempty" jsonschema:"Lowest frequency in Hz."`
	Hi       *float64 `json:"hi,omitempty" jsonschema:"Highest frequency in Hz."`
	WindowMs *float64 `json:"windowMs,omitempty" jsonschema:"Hann window length in ms (longer: finer frequency, coarser time)."`
	StartMs  *float64 `json:"startMs,omitempty" jsonschema:"First frame centre, ms after time zero (may be negative)."`
	EndMs    *float64 `json:"endMs,omitempty" jsonschema:"Last frame centre, ms after time zero."`
	Frames   int      `json:"frames,omitempty" jsonschema:"Number of time frames, at most 100."`
	Points   int      `json:"points,omitempty" jsonschema:"Frequencies per frame, at most 200."`
}

type analysisDecay struct {
	ID       string   `json:"id" jsonschema:"The measurement's id."`
	EQ       string   `json:"eq,omitempty" jsonschema:"Simulate an EQ on the impulse first: unit (the bands on the unit now) or the name of a saved EQ set. With it the result has after as well as decay."`
	Fraction int      `json:"fraction,omitempty" jsonschema:"Band width: 1 for octave bands, 3 for third-octave bands."`
	Lo       *float64 `json:"lo,omitempty" jsonschema:"Lowest band centre in Hz (default 31.5)."`
	Hi       *float64 `json:"hi,omitempty" jsonschema:"Highest band centre in Hz (default 8000)."`
}

func gateParam(gate *float64, full bool) any {
	if full {
		return "max"
	}
	return gate
}

func analysisTools() []toolDef {
	return []toolDef{
		def("odx_analysis_response", "Frequency response",
			"A measurement's smoothed magnitude response in absolute dB at log-spaced frequencies (freqs, db), "+
				"optionally through a simulated EQ. Read-only: nothing is written to the unit.",
			readOnly, props(map[string][]func(*jsonschema.Schema){"points": {dflt(96), rng(2, analysis.MaxPoints)}}),
			func(ctx context.Context, g *gateway, in analysisResponse) (*mcp.CallToolResult, error) {
				return analysisView(ctx, g, in.ID, "response", query("eq", in.EQ, "lo", in.Lo, "hi", in.Hi, "points", in.Points, "smooth", in.Smooth, "gate", gateParam(in.GateMs, in.FullRecord)), nil)
			}),
		def("odx_analysis_detail", "Phase, group delay, step",
			"Magnitude (magDb), unwrapped phase (phaseDeg) and group delay (groupDelayMs) with the delay to time zero "+
				"(delayMs, fitted by default; delayMethod) removed, an inverted impulse flipped first (polarityFlipped), "+
				"and the step response (stepTimes, step) with its minimum-phase ideal (stepMinPhase) and the first "+
				"reflection (reflectionMs). Points below trustedFromHz (1/window) are flagged false in trusted: the window "+
				"cannot resolve them. With profile, the measurement is first run through that profile's filter "+
				"(correction names it). Read-only.",
			readOnly, props(map[string][]func(*jsonschema.Schema){
				"points": {dflt(96), rng(2, analysis.MaxPoints)}, "stepPoints": {dflt(100)}, "stepMs": {dflt(analysis.DefaultStepMs), above(0)},
				"delay":    {enum(string(analysis.DelayFit), string(analysis.DelayPeak))},
				"phase":    {enum(string(analysis.PhaseMeasured), string(analysis.PhaseExcess))},
				"polarity": {enum(string(analysis.PolarityAuto), string(analysis.PolarityAsIs))},
			}),
			func(ctx context.Context, g *gateway, in analysisDetail) (*mcp.CallToolResult, error) {
				bypass := ""
				if in.Bypass {
					bypass = "1"
				}
				return analysisView(ctx, g, in.ID, "detail", query("eq", in.EQ, "step", in.StepMs, "lo", in.Lo, "hi", in.Hi, "points", in.Points, "smooth", in.Smooth, "gate", gateParam(in.GateMs, in.FullRecord),
					"delay", in.Delay, "phase", in.Phase, "polarity", in.Polarity, "profile", in.Profile, "bypass", bypass),
					func(m map[string]any) { thin(m, in.StepPoints, "stepTimes", "step", "stepMinPhase") })
			}),
		def("odx_analysis_waterfall", "Waterfall (CSD)",
			"Cumulative spectral decay: db[time][freq] relative to the first slice's peak (0 dB), with times (ms) and "+
				"freqs (Hz). Shows modes and resonances that keep ringing. Read-only. Defaults are small for "+
				"readability; raise slices/points for more detail.",
			readOnly, props(map[string][]func(*jsonschema.Schema){"preset": {enum("room", "speaker")}, "slices": {dflt(20), rng(1, analysis.MaxSlices)}, "points": {dflt(40), rng(2, analysis.MaxPoints)}}),
			func(ctx context.Context, g *gateway, in analysisWaterfall) (*mcp.CallToolResult, error) {
				return analysisView(ctx, g, in.ID, "waterfall", query("eq", in.EQ, "preset", in.Preset, "lo", in.Lo, "hi", in.Hi, "end", in.EndMs,
					"step", in.StepMs, "rise", in.RiseMs, "slices", in.Slices, "points", in.Points, "smooth", in.Smooth), nil)
			}),
		def("odx_analysis_spectrogram", "Spectrogram",
			"Short-time spectrum: db[time][freq] relative to the grid maximum, with times (frame centres, ms) and "+
				"freqs (Hz). Read-only. Defaults are small; raise frames/points for more detail.",
			readOnly, props(map[string][]func(*jsonschema.Schema){"preset": {enum("room", "speaker")}, "frames": {dflt(30), rng(1, analysis.MaxFrames)}, "points": {dflt(40), rng(2, analysis.MaxPoints)}}),
			func(ctx context.Context, g *gateway, in analysisSpectrogram) (*mcp.CallToolResult, error) {
				return analysisView(ctx, g, in.ID, "spectrogram", query("eq", in.EQ, "preset", in.Preset, "lo", in.Lo, "hi", in.Hi, "window", in.WindowMs,
					"start", in.StartMs, "end", in.EndMs, "frames", in.Frames, "points", in.Points), nil)
			}),
		def("odx_analysis_decay", "Decay times (RT)",
			"Per-band decay times from the Schroeder integral: EDT and T20 in seconds with reliability flags, and a "+
				"limitation text saying what the record can and cannot show. With eq, after holds the same for the "+
				"equalised impulse. Needs at least 50 ms of record after time zero. Read-only.",
			readOnly, props(map[string][]func(*jsonschema.Schema){"fraction": {enum(1, 3)}}),
			func(ctx context.Context, g *gateway, in analysisDecay) (*mcp.CallToolResult, error) {
				return analysisView(ctx, g, in.ID, "decay", query("eq", in.EQ, "fraction", in.Fraction, "lo", in.Lo, "hi", in.Hi), nil)
			}),
	}
}

// analysisView fetches one analysis view, shapes it and rounds it.
func analysisView(ctx context.Context, g *gateway, id, view, q string, shape func(map[string]any)) (*mcp.CallToolResult, error) {
	v, err := g.json(ctx, http.MethodGet, "/api/measure/"+esc(id)+"/"+view+q, nil)
	if err != nil {
		return nil, err
	}
	m, err := object(v)
	if err != nil {
		return nil, err
	}
	if shape != nil {
		shape(m)
	}
	return jsonResult(round(m, sigDigits))
}

// ---- room EQ and speaker correction ----

// averageOpts chooses how a measurement group's positions are combined, as the gateway's averaging takes it.
type averageOpts struct {
	Method       string   `json:"method,omitempty" jsonschema:"How the positions combine: power (default; the mean of their power, the usual room average) or db (the mean of their dB levels, which weighs dips more)."`
	Normalize    string   `json:"normalize,omitempty" jsonschema:"band (default): match each position's level over the reference band before averaging, so a louder position does not dominate; none: average as measured."`
	RefLowHz     *float64 `json:"refLowHz,omitempty" jsonschema:"Bottom of the band the positions are level-matched over, Hz (default 300)."`
	RefHighHz    *float64 `json:"refHighHz,omitempty" jsonschema:"Top of that band, Hz (default 600)."`
	CentreWeight *float64 `json:"centreWeight,omitempty" jsonschema:"Weight of each side's first position (the centre of the seat in a guided session) against 1 for the others (default 1)."`
}

// averageTweak bounds the "average" object's fields from the averaging package.
func averageTweak(p map[string]*jsonschema.Schema) {
	a := p["average"]
	if a == nil || a.Properties == nil {
		panic("schema has no average object")
	}
	props(map[string][]func(*jsonschema.Schema){
		"method": {enum("power", "db")}, "normalize": {enum("band", "none")},
		"refLowHz": {above(0)}, "refHighHz": {above(0)},
		"centreWeight": {above(0), atMost(average.MaxCentreWeight)},
	})(a.Properties)
}

type roomEQ struct {
	Left         string       `json:"left,omitempty" jsonschema:"Id of the left side's in-room sweep, taken at the listening position (a whole-side sweep, channel -1)."`
	Right        string       `json:"right,omitempty" jsonschema:"Id of the right side's in-room sweep (channel -2)."`
	Group        string       `json:"group,omitempty" jsonschema:"Name of a measurement group (odx_measure_groups_list) instead of left/right: each side's positions are averaged first, and peaks the positions disagree about are left alone."`
	Average      *averageOpts `json:"average,omitempty" jsonschema:"With group: how its positions are averaged."`
	RoomGainDB   *float64     `json:"roomGainDb,omitempty" jsonschema:"Bass rise of the target below the knee, dB (default 4)."`
	KneeHz       *float64     `json:"kneeHz,omitempty" jsonschema:"Knee of the target, Hz (default 60): the room gain holds below it and tapers to 0 dB at 300 Hz."`
	TiltDBPerOct *float64     `json:"tiltDbPerOct,omitempty" jsonschema:"Slope added to the whole target, dB per octave about 424 Hz (the middle of the 300-600 Hz reference band); negative lets the bass sit higher (default 0)."`
	MaxBands     *int         `json:"maxBands,omitempty" jsonschema:"Most cuts per side (default 4)."`
	MaxCutDB     *float64     `json:"maxCutDb,omitempty" jsonschema:"Deepest cut, dB (default 8). Room EQ only ever cuts."`
	ToleranceDB  *float64     `json:"toleranceDb,omitempty" jsonschema:"Peaks within this many dB of the target are left alone (default 1.5)."`
	Points       int          `json:"points,omitempty" jsonschema:"Thin each side's before/after curves to this many points; 0 returns all."`
}

// roomEQPreview adds what only the preview takes: an EQ to fit on top of.
type roomEQPreview struct {
	roomEQ
	Bands *[]band `json:"bands,omitempty" jsonschema:"An EQ the proposal is fitted on top of: each side's own and the both-channel bands are applied to its sweep first, so the proposal only adds what they leave. Leave out to fit from scratch."`
}

func (r roomEQPreview) body() map[string]any {
	b := r.roomEQ.body()
	if r.Bands != nil {
		b["bands"] = *r.Bands
	}
	return b
}

func (r roomEQ) body() map[string]any {
	b := map[string]any{}
	if r.Left != "" {
		b["left"] = r.Left
	}
	if r.Right != "" {
		b["right"] = r.Right
	}
	if r.Group != "" {
		b["group"] = r.Group
	}
	if r.Average != nil {
		b["average"] = r.Average
	}
	if r.RoomGainDB != nil {
		b["roomGainDb"] = *r.RoomGainDB
	}
	if r.KneeHz != nil {
		b["kneeHz"] = *r.KneeHz
	}
	if r.TiltDBPerOct != nil {
		b["tiltDbPerOct"] = *r.TiltDBPerOct
	}
	if r.MaxBands != nil {
		b["maxBands"] = *r.MaxBands
	}
	if r.MaxCutDB != nil {
		b["maxCutDb"] = *r.MaxCutDB
	}
	if r.ToleranceDB != nil {
		b["toleranceDb"] = *r.ToleranceDB
	}
	return b
}

type outputs struct {
	Left  int `json:"left" jsonschema:"Output the left filter goes on (0-5)."`
	Right int `json:"right" jsonschema:"Output the right filter goes on (0-5)."`
}

type correction struct {
	Left          string          `json:"left,omitempty" jsonschema:"Id of the left speaker's measurement (a quasi-anechoic sweep near the speaker)."`
	Right         string          `json:"right,omitempty" jsonschema:"Id of the right speaker's measurement."`
	GateMs        float64         `json:"gateMs,omitempty" jsonschema:"Window after the impulse peak, ms; 1000/gateMs is the lowest corrected frequency. Default: each measurement's suggested gate."`
	MaxHz         float64         `json:"maxHz,omitempty" jsonschema:"Highest corrected frequency, Hz."`
	BoostDB       float64         `json:"boostDb,omitempty" jsonschema:"Most the filter may raise any frequency, dB."`
	CutDB         float64         `json:"cutDb,omitempty" jsonschema:"Most the filter may lower any frequency, dB (0-60)."`
	SmoothOctaves float64         `json:"smoothOctaves,omitempty" jsonschema:"Smoothing of the measured response in octaves, 1/48..1 (default 1/12)."`
	LinearPhase   bool            `json:"linearPhase,omitempty" jsonschema:"Correct the magnitude only, leaving the speaker's phase as it is (default false: magnitude and phase are both corrected)."`
	Outputs       *outputs        `json:"outputs,omitempty" jsonschema:"Where the filters go; default left 2, right 3 (a passive speaker's main outputs). Other outputs are silent in the built profile."`
	Engine        string          `json:"engine,omitempty" jsonschema:"ours (default): odx's speaker correction, designed from sweeps taken about 1 m from each speaker. room: the in-room correction from seat sweeps (left/right name each side's seat sweep): a frequency-dependent window, a target, minimum phase, optionally excess phase; stacked on the profile the seat was measured through. With room, boostDb and cutDb apply (default +3/-20) and gateMs, maxHz, smoothOctaves and linearPhase are refused; its own settings go in room."`
	Room          *roomCorrection `json:"room,omitempty" jsonschema:"The room engine's settings, each optional (engine room only)."`
}

// speakerMaxHz is maxHz's schema default: the speaker correction's top frequency.
const speakerMaxHz = 20000

// roomCorrection is the room engine's settings, as /api/correct/preview takes them under "room" (the target by
// preset name here).
type roomCorrection struct {
	LowHz        float64  `json:"lowHz,omitempty" jsonschema:"Lowest corrected frequency, Hz (default 20)."`
	HighHz       float64  `json:"highHz,omitempty" jsonschema:"Highest corrected frequency, Hz (default 500: above it the 1 m speaker correction has done the work)."`
	Target       string   `json:"target,omitempty" jsonschema:"Target preset: default (+4 dB below 60 Hz), flat, harman2013, bk1974 or dolby-music."`
	RoomGainDB   *float64 `json:"roomGainDb,omitempty" jsonschema:"The default target's room gain below the knee, dB."`
	KneeHz       *float64 `json:"kneeHz,omitempty" jsonschema:"The default target's knee, Hz."`
	TiltDBPerOct *float64 `json:"tiltDbPerOct,omitempty" jsonschema:"Tilt of the whole target, dB per octave."`
	Positions    *struct {
		Left  []string `json:"left,omitempty" jsonschema:"More seat sweeps of the left side, averaged in level with left."`
		Right []string `json:"right,omitempty" jsonschema:"More seat sweeps of the right side."`
	} `json:"positions,omitempty" jsonschema:"More positions around the seat per side (30-40 cm apart); the phase correction uses only what they agree on."`
	CentreWeight *float64 `json:"centreWeight,omitempty" jsonschema:"Weight of the main seat (left/right) against 1 for each other position (default 1)."`
	Phase        *struct {
		On     bool    `json:"on" jsonschema:"Also correct the excess phase, as far as the pre-ringing limits allow (default off)."`
		LowHz  float64 `json:"lowHz,omitempty" jsonschema:"Lowest frequency of the phase correction, Hz (default 100)."`
		HighHz float64 `json:"highHz,omitempty" jsonschema:"Highest, Hz (default 1000)."`
	} `json:"phase,omitempty" jsonschema:"The excess-phase correction."`
	Base string `json:"base,omitempty" jsonschema:"none: the sweeps measured the uncorrected speaker (for imports, whose context does not say). Left out: read from the sweeps' context."`
}

type correctionPreview struct {
	correction
	Points int `json:"points,omitempty" jsonschema:"Thin each side's measured/gain/corrected curves to this many points; 0 returns all (about 480)."`
}

type correctionInstall struct {
	correction
	Name string `json:"name" jsonschema:"Name of the new profile; must not exist on the unit yet."`
}

func (c correction) body() (map[string]any, error) {
	b := map[string]any{"params": map[string]any{
		"gateMs": c.GateMs, "maxHz": c.MaxHz, "boostDb": c.BoostDB, "cutDb": c.CutDB,
		"smoothOctaves": c.SmoothOctaves, "linearPhase": c.LinearPhase,
	}}
	switch c.Engine {
	case "", "ours":
		if c.Room != nil {
			return nil, errors.New("room settings need engine room")
		}
	case "room":
		// maxHz arrives at its schema default (20000) when left out, so only another value is the speaker's asking.
		if c.GateMs != 0 || (c.MaxHz != 0 && c.MaxHz != speakerMaxHz) || c.SmoothOctaves != 0 || c.LinearPhase {
			return nil, errors.New("gateMs, maxHz, smoothOctaves and linearPhase are the speaker correction's; engine room takes room")
		}
		delete(b, "params")
		b["engine"] = "room"
		room := map[string]any{}
		if r := c.Room; r != nil {
			raw, err := json.Marshal(r)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(raw, &room); err != nil {
				return nil, err
			}
			if r.Target != "" {
				room["target"] = map[string]any{"id": r.Target}
			}
		}
		// Always as given: the schema fills its defaults (+3/-20, the room's too) when they are left out, and 0 is
		// a real value (no boost, or no cut).
		room["boostDb"], room["cutDb"] = c.BoostDB, c.CutDB
		b["room"] = room
	default:
		return nil, fmt.Errorf("engine is ours or room, not %q", c.Engine)
	}
	if c.Left != "" {
		b["left"] = c.Left
	}
	if c.Right != "" {
		b["right"] = c.Right
	}
	if c.Outputs != nil {
		b["outputs"] = map[string]int{"left": c.Outputs.Left, "right": c.Outputs.Right}
	}
	return b, nil
}

// shapeSides thins the curves of every side in a preview.
func shapeSides(v any, n int, curves ...string) (*mcp.CallToolResult, error) {
	m, err := object(v)
	if err != nil {
		return nil, err
	}
	sides, _ := m["sides"].([]any)
	for _, s := range sides {
		if side, ok := s.(map[string]any); ok {
			for _, c := range curves {
				thin(side, n, c)
			}
		}
	}
	return jsonResult(round(m, sigDigits))
}

func designTools() []toolDef {
	// Bounds come from the packages that enforce them, so the schema cannot drift from the validator. The knee must
	// lie inside the proposal's range, which the tools leave at roomeq's defaults.
	rd := roomeq.Defaults()
	roomAdj := map[string][]func(*jsonschema.Schema){
		"points": {dflt(48)}, "maxBands": {rng(0, roomeq.MaxBands)}, "maxCutDb": {above(0), atMost(roomeq.MaxCutDB)},
		"roomGainDb": {rng(-roomeq.MaxRoomGainDB, roomeq.MaxRoomGainDB)}, "toleranceDb": {atLeast(0)},
		"kneeHz": {rng(rd.LowHz, rd.HighHz)}, "tiltDbPerOct": {rng(-roomeq.MaxTiltDBPerOct, roomeq.MaxTiltDBPerOct)},
	}
	roomTweak := func(p map[string]*jsonschema.Schema) { props(roomAdj)(p); averageTweak(p) }
	roomPreviewTweak := func(p map[string]*jsonschema.Schema) { roomTweak(p); bandItems("bands")(p) }
	corrAdj := map[string][]func(*jsonschema.Schema){
		"maxHz": {dflt(speakerMaxHz), rng(100, 24000)}, "boostDb": {dflt(3), rng(0, correct.MaxBoostDB)},
		"cutDb": {dflt(20), rng(0, correct.MaxCutDB)}, "smoothOctaves": {rng(correct.MinSmoothOctaves, correct.MaxSmoothOctaves)},
		"engine": {enum("ours", "room")},
	}
	previewAdj := map[string][]func(*jsonschema.Schema){"points": {dflt(64)}}
	maps.Copy(previewAdj, corrAdj)
	return []toolDef{
		def("odx_roomeq_preview", "Preview room EQ",
			"Proposes parametric cuts for room modes from in-room sweeps taken at the listening position, per side: "+
				"bands (Fc, dB, Q, channel), and the response before/after against the target (dB relative to the "+
				"reference level). Nothing is written to the unit. Review the bands, then odx_roomeq_apply.",
			readOnly, roomPreviewTweak, func(ctx context.Context, g *gateway, in roomEQPreview) (*mcp.CallToolResult, error) {
				v, err := g.json(ctx, http.MethodPost, "/api/roomeq/preview", in.body())
				if err != nil {
					return nil, err
				}
				return shapeSides(v, in.Points, "before", "after")
			}),
		def("odx_roomeq_apply", "Apply room EQ",
			"Runs the same proposal as odx_roomeq_preview and writes the cuts to the active profile's PEQ. "+
				"Destructive: each side that receives cuts has its existing bands replaced (bands on the other side "+
				"and on both channels are kept). Save the current bands first (odx_eq_sets_save) to be able to go back.",
			destroy, roomTweak, func(ctx context.Context, g *gateway, in roomEQ) (*mcp.CallToolResult, error) {
				v, err := g.json(ctx, http.MethodPost, "/api/roomeq/apply", in.body())
				if err != nil {
					return nil, err
				}
				return shapeSides(v, in.Points, "before", "after")
			}),
		def("odx_correct_preview", "Preview speaker correction",
			"Designs an FIR speaker correction from the measurements and returns, per side, the measured response, "+
				"the filter's gain and the corrected result (dB relative to the target level, 20 Hz-maxHz), with lowHz "+
				"(where correction starts), levelDb and aheadLossDb. engine room designs the in-room correction from seat "+
				"sweeps instead (each side adds target, notes and room: base, positions, extensionHz, notFilled, phase). "+
				"Nothing is written to the unit.",
			readOnly, props(previewAdj), func(ctx context.Context, g *gateway, in correctionPreview) (*mcp.CallToolResult, error) {
				b, err := in.body()
				if err != nil {
					return nil, err
				}
				v, err := g.json(ctx, http.MethodPost, "/api/correct/preview", b)
				if err != nil {
					return nil, err
				}
				return shapeSides(v, in.Points, "measured", "gain", "corrected", "target")
			}),
		def("odx_correct_install", "Install speaker correction",
			"Designs the correction as odx_correct_preview does and installs it on the unit as a new profile "+
				"(filters on their outputs, other outputs silent, a pass-through bypass version). Destructive: writes "+
				"filters to the unit, through the same safety checks as any imported profile. The name must be new. "+
				"Select it afterwards with odx_profile_use. Can take a minute.",
			destroy, props(corrAdj),
			func(ctx context.Context, g *gateway, in correctionInstall) (*mcp.CallToolResult, error) {
				b, err := in.correction.body()
				if err != nil {
					return nil, err
				}
				b["name"] = in.Name
				return call(ctx, g, http.MethodPost, "/api/correct/install", b)
			}),
	}
}

// ---- imports ----

type importEQText struct {
	Text    string `json:"text" jsonschema:"The filter file's text: REW 'Export filter settings as text', or an Equalizer APO config (Filter: ON PK Fc ... Gain ... Q ...; Channel: lines scope bands)."`
	Channel string `json:"channel,omitempty" jsonschema:"L or R to load the bands onto one side; leave out for the file's own channel scoping (both, if it has none)."`
	Append  bool   `json:"append,omitempty" jsonschema:"Add to the bands already on that channel instead of replacing them."`
}

type importFIR struct {
	Name      string         `json:"name" jsonschema:"Name of the new profile; must not exist on the unit yet."`
	WAVBase64 string         `json:"wavBase64" jsonschema:"The filter as a WAV file (PCM or float, any sample rate), base64-encoded. It is converted to 48 kHz and must then fit 4096 taps."`
	Outputs   *outputs       `json:"outputs,omitempty" jsonschema:"For a mono or stereo file: the outputs the left and right filters go on (default 2 and 3). A mono file goes on both."`
	Channels  map[string]int `json:"channels,omitempty" jsonschema:"For any other file: which file channel goes on which output, e.g. {\"0\": 2, \"1\": 6} for a woofer and a tweeter."`
	tweeterFields
}

type importMeasurement struct {
	Name        string `json:"name" jsonschema:"A label for the stored measurement."`
	WAVBase64   string `json:"wavBase64" jsonschema:"The impulse response as a WAV file (any sample rate, at most 10 s at 48 kHz), base64-encoded."`
	Channel     int    `json:"channel" jsonschema:"What it measured: output 0-7, or -1 for the left side and -2 for the right side."`
	FileChannel *int   `json:"fileChannel,omitempty" jsonschema:"Which channel of a multi-channel file to use."`
}

func importTools() []toolDef {
	return []toolDef{
		def("odx_import_eq_text", "Import EQ text",
			"Loads parametric EQ bands from a REW or Equalizer APO filter text into the active profile's PEQ. "+
				"Destructive: unless append is set, the bands on the channels the import speaks for are replaced. "+
				"Returns the imported count, the resulting bands and the file's preamp (not applied).",
			destroy, props(map[string][]func(*jsonschema.Schema){"channel": {enum("L", "R")}}),
			func(ctx context.Context, g *gateway, in importEQText) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/peq/import", in)
			}),
		def("odx_import_fir", "Import FIR filter",
			"Installs an FIR filter from a WAV as a new profile on the unit. Destructive: writes filters to the unit "+
				"after the usual safety checks (tweeter high-pass on 6 and 7, gain, length), on the filter and on the "+
				"bypass the gateway builds (an output whose filter is band-limited, and every tweeter output, keeps "+
				"its filter in the bypass). Can take a minute.",
			destroy, nil, func(ctx context.Context, g *gateway, in importFIR) (*mcp.CallToolResult, error) {
				body := map[string]any{"name": in.Name, "wav": in.WAVBase64}
				if in.TweeterProtectHz != 0 {
					body["tweeterProtectHz"] = in.TweeterProtectHz
				}
				if in.FullRangeOnHighOutputs {
					body["fullRangeOnHighOutputs"] = true
				}
				if in.Outputs != nil {
					body["outputs"] = map[string]int{"left": in.Outputs.Left, "right": in.Outputs.Right}
				}
				if len(in.Channels) > 0 {
					body["channels"] = in.Channels
				}
				return call(ctx, g, http.MethodPost, "/api/import/fir", body)
			}),
		def("odx_import_measurement", "Import impulse response",
			"Stores an impulse response from a WAV (e.g. exported from REW) as a measurement on the gateway, so the "+
				"analysis, room EQ and correction tools can use it. Adds data; the unit is not touched.",
			write, props(map[string][]func(*jsonschema.Schema){"channel": {rng(-2, 7)}}),
			func(ctx context.Context, g *gateway, in importMeasurement) (*mcp.CallToolResult, error) {
				body := map[string]any{"name": in.Name, "wav": in.WAVBase64, "channel": in.Channel}
				if in.FileChannel != nil {
					body["fileChannel"] = *in.FileChannel
				}
				v, err := g.json(ctx, http.MethodPost, "/api/import/measurement", body)
				if err != nil {
					return nil, err
				}
				m, err := object(v)
				if err != nil {
					return nil, err
				}
				thin(m, 96, "response")
				return jsonResult(round(m, sigDigits))
			}),
	}
}

// ---- streamer ----

type streamCmd struct {
	Command string `json:"command" jsonschema:"play, pause, stop, toggle (play/pause), next or prev."`
}

func streamTools() []toolDef {
	return []toolDef{
		def("odx_stream_status", "Now playing",
			"What the Volumio streamer is playing: status, title, artist, album, position. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/stream", nil)
			}),
		def("odx_stream_control", "Streamer transport",
			"Sends a transport command to the Volumio streamer. Changes playback; the DEQX unit is not touched (select "+
				"the streaming source with odx_source_set to hear it).",
			write, props(map[string][]func(*jsonschema.Schema){"command": {enum("play", "pause", "stop", "toggle", "next", "prev")}}),
			func(ctx context.Context, g *gateway, in streamCmd) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/stream/"+esc(in.Command), nil)
			}),
	}
}

// ---- diagnostics ----

type diagRead struct {
	ID       string `json:"id" jsonschema:"The log's id, from odx_diag_list."`
	Tail     int    `json:"tail,omitempty" jsonschema:"Return only the last this many lines (after filtering); 0 returns all, which can be hundreds of KB."`
	Contains string `json:"contains,omitempty" jsonschema:"Keep only lines containing this text (case-insensitive)."`
}

func diagTools() []toolDef {
	return []toolDef{
		def("odx_diag_list", "List unit logs",
			"The diagnostic logs the unit offers (id, label). Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/diag", nil)
			}),
		def("odx_diag_read", "Read unit log",
			"One of the unit's diagnostic logs as text, optionally filtered and cut to its last lines. Read-only.",
			readOnly, props(map[string][]func(*jsonschema.Schema){"tail": {dflt(200), rng(0, 1000000)}}),
			func(ctx context.Context, g *gateway, in diagRead) (*mcp.CallToolResult, error) {
				b, _, err := g.raw(ctx, http.MethodGet, "/api/diag/"+esc(in.ID), nil)
				if err != nil {
					return nil, err
				}
				lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
				total := len(lines)
				if in.Contains != "" {
					want := strings.ToLower(in.Contains)
					kept := lines[:0]
					for _, l := range lines {
						if strings.Contains(strings.ToLower(l), want) {
							kept = append(kept, l)
						}
					}
					lines = kept
				}
				matched := len(lines)
				if in.Tail > 0 && len(lines) > in.Tail {
					lines = lines[len(lines)-in.Tail:]
				}
				head := fmt.Sprintf("[log %s: %d lines", in.ID, total)
				if in.Contains != "" {
					head += fmt.Sprintf(", %d containing %q", matched, in.Contains)
				}
				head += fmt.Sprintf("; showing the last %d]\n", len(lines))
				return textResult(head + strings.Join(lines, "\n")), nil
			}),
	}
}
