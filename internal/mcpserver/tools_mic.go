package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/sweep"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MaxRecordingBase64 caps a recording sent through odx_measure_recording: 12 MiB of base64 is 9 MiB of WAV, about
// 48 s of 48 kHz mono float or 65 s of 24-bit, enough for any default-length sweep recording. It sits under the MCP
// SDK's 16 MiB frame limit on stdio (odx mcp), so a refusal here, with its reason, comes before the transport would
// drop the message. The gateway's own limits (60 s, 96 MB body) still apply behind it.
const MaxRecordingBase64 = 12 << 20

// sweepParams are the sweep's parameters as the gateway's /api/sweep takes them; pointers so a set 0 is sent.
type sweepParams struct {
	FS      *int     `json:"fs,omitempty" jsonschema:"Sample rate of the sweep file: 44100, 48000 (default), 88200 or 96000. It does not change the analysis but bounds 'to'."`
	From    *float64 `json:"from,omitempty" jsonschema:"Start frequency in Hz (default 20)."`
	To      *float64 `json:"to,omitempty" jsonschema:"End frequency in Hz (default 20000; at most half the sample rate)."`
	Seconds *float64 `json:"seconds,omitempty" jsonschema:"Sweep length in seconds, 1-30 (default 5). The synchronised sweep may differ slightly; 'duration' in odx_sweep_info is the real one."`
	Level   *float64 `json:"level,omitempty" jsonschema:"Peak level of the sweep in dBFS, -60..0 (default -6). How loud it plays is up to the playback volume."`
	FadeIn  *float64 `json:"fadeIn,omitempty" jsonschema:"Fade at the start of the sweep, seconds (default 0.05)."`
	FadeOut *float64 `json:"fadeOut,omitempty" jsonschema:"Fade at its end, seconds (default 0.02)."`
	Silence *float64 `json:"silence,omitempty" jsonschema:"Silence before the sweep, seconds (default 0.5)."`
	Tail    *float64 `json:"tail,omitempty" jsonschema:"Silence after the sweep, seconds (default 1), so the room's decay is in the file."`
	Marker  *bool    `json:"marker,omitempty" jsonschema:"Put a short chirp 0.5 s before the sweep (default false). Use it when playback is started by hand, so the sweep is found in a long recording."`
}

// sweepTweaks bounds the sweep parameters from the sweep package, which enforces them. 'to' and the fades are also
// bound to the rate and the length (at most half the rate; the fades together a quarter of the length), which the
// schema can only cap at their widest.
func sweepTweaks() map[string][]func(*jsonschema.Schema) {
	rates := make([]any, len(sweep.Rates))
	for i, r := range sweep.Rates {
		rates[i] = r
	}
	nyquist := float64(slices.Max(sweep.Rates)) / 2
	return map[string][]func(*jsonschema.Schema){
		"fs": {enum(rates...)}, "from": {rng(sweep.MinFromHz, sweep.MaxFromHz)}, "to": {above(4 * sweep.MinFromHz), atMost(nyquist)},
		"seconds": {rng(sweep.MinSeconds, sweep.MaxSeconds)}, "level": {rng(sweep.MinLevelDB, sweep.MaxLevelDB)},
		"fadeIn": {rng(0, sweep.MaxSeconds/4.0)}, "fadeOut": {rng(0, sweep.MaxSeconds/4.0)},
		"silence": {rng(0, sweep.MaxSilenceS)}, "tail": {rng(0, sweep.MaxTailS)},
	}
}

// values is p as query values (for /api/sweep) or body fields (for /api/measure/recording), set fields only.
func (p sweepParams) values() (url.Values, map[string]any) {
	q, m := url.Values{}, map[string]any{}
	set := func(k string, v any, s string) { q.Set(k, s); m[k] = v }
	if p.FS != nil {
		set("fs", *p.FS, strconv.Itoa(*p.FS))
	}
	for _, f := range []struct {
		query, body string
		v           *float64
	}{{"from", "from", p.From}, {"to", "to", p.To}, {"seconds", "seconds", p.Seconds}, {"level", "levelDb", p.Level},
		{"fadeIn", "fadeIn", p.FadeIn}, {"fadeOut", "fadeOut", p.FadeOut}, {"silence", "silence", p.Silence}, {"tail", "tail", p.Tail}} {
		if f.v != nil {
			q.Set(f.query, strconv.FormatFloat(*f.v, 'f', -1, 64))
			m[f.body] = *f.v
		}
	}
	if p.Marker != nil {
		set("marker", *p.Marker, strconv.FormatBool(*p.Marker))
	}
	return q, m
}

type measureRecording struct {
	Name        string   `json:"name" jsonschema:"A label for the stored measurement."`
	Channel     int      `json:"channel" jsonschema:"What was measured: output 0-7, or -1 for the left side and -2 for the right side."`
	WAVBase64   string   `json:"wavBase64" jsonschema:"The microphone recording as a WAV file (PCM or float, any sample rate, at most 60 s), base64-encoded, at most 12 MiB of base64 (checked by the tool, which says so rather than echoing the data). It must hold the whole sweep described by the sweep parameters and at least half a second after it."`
	FileChannel *int     `json:"fileChannel,omitempty" jsonschema:"Which channel of a multi-channel recording holds the microphone (required when there is more than one)."`
	Cal         string   `json:"cal,omitempty" jsonschema:"A calibration ID from odx_mic_cal_list to remove the microphone's response (the 0 degree file for a mic aimed at the speaker, 90 for one aimed at the ceiling)."`
	IRSeconds   *float64 `json:"irSeconds,omitempty" jsonschema:"Length of the stored impulse in seconds (default 1)."`
	Purpose     string   `json:"purpose,omitempty" jsonschema:"design (default) or validation (a measurement taken after the fix, through the normal playback chain, to check it)."`
	Tag         string   `json:"tag,omitempty" jsonschema:"Free text kept with the measurement, e.g. a compare session's ID."`
	Subject     string   `json:"subject,omitempty" jsonschema:"What was measured: speaker (about 1 m), driver (near-field) or seat (the listening position)."`
	sweepParams
}

type micCalAdd struct {
	Text     string `json:"text" jsonschema:"The calibration file's text: 'frequency dB' lines, optionally after miniDSP's header line \"Sens Factor =-1.2dB, SERNO: 7012345\"."`
	FileName string `json:"fileName,omitempty" jsonschema:"The file's name, e.g. 7012345_90deg.txt; it names the calibration when the text has no serial number and gives the angle when 'angle' is left out."`
	Name     string `json:"name,omitempty" jsonschema:"A display name."`
	Angle    *int   `json:"angle,omitempty" jsonschema:"0 (on axis: the mic aimed at the speaker) or 90 (aimed at the ceiling, for the listening seat)."`
}

type micCalID struct {
	ID string `json:"id" jsonschema:"The calibration's ID, from odx_mic_cal_list."`
}

type distortionRead struct {
	ID              string   `json:"id" jsonschema:"The measurement's id, from odx_measure_list: a unit sweep with raw data, or a microphone recording."`
	Order           int      `json:"order,omitempty" jsonschema:"Highest harmonic, 2-9 (default 5). Unit sweeps only: a recording's distortion was computed when it was stored."`
	WindowMs        float64  `json:"windowMs,omitempty" jsonschema:"Cap on every harmonic window in ms (unit sweeps only)."`
	Smooth          float64  `json:"smooth,omitempty" jsonschema:"Smoothing in octaves, 1/48..1 (unit sweeps only; default 1/3)."`
	PointsPerOctave int      `json:"pointsPerOctave,omitempty" jsonschema:"Output resolution per octave (unit sweeps only; default 12)."`
	MaxPoints       *int     `json:"maxPoints,omitempty" jsonschema:"Thin the points to this many (default 48); 0 returns every point."`
	IncludeImpulses bool     `json:"includeImpulses,omitempty" jsonschema:"Keep each harmonic's impulse response (thousands of samples); left out by default."`
	_               struct{} `json:"-"`
}

func micTools() []toolDef {
	return []toolDef{
		def("odx_sweep_info", "Describe a measurement sweep",
			"Describes the exponential sweep the gateway generates for measuring with any microphone (no unit "+
				"involvement): the parameters with defaults filled in, its real duration, where it starts in the file and "+
				"the file's total length (s). Record for at least total plus the playback latency. The file itself is at "+
				"GET /api/sweep.wav with the same query plus ch=L|R|LR (24-bit WAV), to play from any player or the "+
				"streamer. Read-only.",
			readOnly, props(sweepTweaks()), func(ctx context.Context, g *gateway, in sweepParams) (*mcp.CallToolResult, error) {
				q, _ := in.values()
				path := "/api/sweep"
				if len(q) > 0 {
					path += "?" + q.Encode()
				}
				v, err := g.json(ctx, http.MethodGet, path, nil)
				if err != nil {
					return nil, err
				}
				m, err := object(v)
				if err != nil {
					return nil, err
				}
				m["wavPath"] = "/api/sweep.wav?" + q.Encode()
				return jsonResult(m)
			}),
		def("odx_measure_recording", "Measure from a mic recording",
			"Analyses a microphone recording of the gateway's sweep (any mic, any player; see odx_sweep_info) into a "+
				"stored measurement: the impulse response at 48 kHz with its peak 3 ms in, gated response, and harmonic "+
				"distortion (read it with odx_measure_distortion). Pass the same sweep parameters the played file was "+
				"made with. Refused when no sweep is found, the recording clipped, or it stops right after the sweep. "+
				"Adds data; the unit is not touched.",
			write, props(func() map[string][]func(*jsonschema.Schema) {
				t := sweepTweaks()
				t["channel"] = []func(*jsonschema.Schema){rng(-2, 7)}
				t["irSeconds"] = []func(*jsonschema.Schema){rng(sweep.MinIRSeconds, sweep.MaxIRSeconds)}
				t["purpose"] = []func(*jsonschema.Schema){enum(purposeEnum()...)}
				t["tag"] = []func(*jsonschema.Schema){maxTagLen}
				t["subject"] = []func(*jsonschema.Schema){enum(subjectEnum()...)}
				return t
			}()),
			func(ctx context.Context, g *gateway, in measureRecording) (*mcp.CallToolResult, error) {
				if len(in.WAVBase64) > MaxRecordingBase64 {
					return nil, fmt.Errorf("the recording is %d MB of base64; at most %d MB is accepted", len(in.WAVBase64)>>20, MaxRecordingBase64>>20)
				}
				_, sw := in.values()
				body := map[string]any{"name": in.Name, "channel": in.Channel, "wav": in.WAVBase64, "sweep": sw}
				if in.FileChannel != nil {
					body["fileChannel"] = *in.FileChannel
				}
				if in.Cal != "" {
					body["cal"] = in.Cal
				}
				if in.Purpose != "" {
					body["purpose"] = in.Purpose
				}
				if in.Tag != "" {
					body["tag"] = in.Tag
				}
				if in.Subject != "" {
					body["subject"] = in.Subject
				}
				if in.IRSeconds != nil {
					body["irSeconds"] = *in.IRSeconds
				}
				v, err := g.json(ctx, http.MethodPost, "/api/measure/recording", body)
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
		def("odx_measure_distortion", "Harmonic distortion",
			"Harmonic distortion of a stored measurement against the frequency played: per point the fundamental's "+
				"level (fundDb), each harmonic's level h[] and its noise floor noise[] in dB relative to the fundamental "+
				"(listed in 'orders'; null above topHz), thdPct and thdNoisePct (what THD reads from noise alone; a "+
				"harmonic near its noise is not resolved). The same for unit sweeps (computed from the raw sweep, options "+
				"apply) and microphone recordings (stored when measured). Read-only.",
			readOnly, props(map[string][]func(*jsonschema.Schema){
				"order":           {rng(2, measure.MaxDistortionOrder)},
				"smooth":          {rng(measure.MinDistortionSmoothOctaves, measure.MaxDistortionSmoothOctaves)},
				"pointsPerOctave": {rng(1, measure.MaxDistortionPointsPerOctave)}, "maxPoints": {rng(0, 1000)},
				"windowMs": {atLeast(0)},
			}),
			func(ctx context.Context, g *gateway, in distortionRead) (*mcp.CallToolResult, error) {
				v, err := g.json(ctx, http.MethodGet, "/api/measure/"+esc(in.ID)+"/distortion"+
					query("order", in.Order, "window", in.WindowMs, "smooth", in.Smooth, "points", in.PointsPerOctave), nil)
				if err != nil {
					return nil, err
				}
				m, err := object(v)
				if err != nil {
					return nil, err
				}
				if !in.IncludeImpulses {
					if hs, ok := m["harmonics"].([]any); ok {
						for _, h := range hs {
							if hm, ok := h.(map[string]any); ok {
								delete(hm, "ir")
							}
						}
					}
				}
				n := 48
				if in.MaxPoints != nil {
					n = *in.MaxPoints
				}
				thin(m, n, "points")
				return jsonResult(round(m, sigDigits))
			}),
		def("odx_mic_cal_list", "List mic calibrations",
			"The microphone calibration files stored on the gateway: id, name, angle (0 or 90 degrees), serial, "+
				"sensFactorDb (sensitivity, for approximate SPL), points and frequency range. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/mic/cal", nil)
			}),
		def("odx_mic_cal_add", "Add a mic calibration",
			"Stores a microphone calibration file (miniDSP UMIK-1 or REW format) on the gateway, for "+
				"odx_measure_recording's 'cal'. Its ID is '<serial>-<angle>' (or the file name's); uploading a file with "+
				"the same ID replaces it. The unit is not touched.",
			writeIdem, props(map[string][]func(*jsonschema.Schema){"angle": {enum(0, 90)}}),
			func(ctx context.Context, g *gateway, in micCalAdd) (*mcp.CallToolResult, error) {
				body := map[string]any{"text": in.Text}
				if in.FileName != "" {
					body["fileName"] = in.FileName
				}
				if in.Name != "" {
					body["name"] = in.Name
				}
				if in.Angle != nil {
					body["angle"] = *in.Angle
				}
				return call(ctx, g, http.MethodPost, "/api/mic/cal", body)
			}),
		def("odx_mic_cal_remove", "Remove a mic calibration",
			"Deletes a stored microphone calibration file. Destructive: measurements already made keep their "+
				"correction, but the file is gone. 404 if there is none.",
			destroyIdem, nil, func(ctx context.Context, g *gateway, in micCalID) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodDelete, "/api/mic/cal/"+esc(in.ID), nil)
			}),
	}
}
