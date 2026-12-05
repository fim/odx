package mcpserver

import (
	"context"
	"net/http"

	"github.com/fim/odx/internal/signal"
	"github.com/fim/odx/internal/sweep"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The closed loop: playback through the DEQX's streamer, the gateway's own microphone, automatic measurement and
// the live transfer function with music.

type measureAuto struct {
	Side    string   `json:"side" jsonschema:"L, R or both (left then right)."`
	LevelDB *float64 `json:"levelDb,omitempty" jsonschema:"Master volume during the sweep in dB (default: 10 dB under the sweep ceiling; never above it: odx_play_status gives the ceilings)."`
	Name    string   `json:"name,omitempty" jsonschema:"A label for the measurements; the side is appended (default auto)."`
	Cal     string   `json:"cal,omitempty" jsonschema:"A calibration ID from odx_mic_cal_list (the 90 degree file for a mic aimed at the ceiling at the seat)."`
	Device  string   `json:"device,omitempty" jsonschema:"A piece of the microphone's input name (default the gateway's, umik)."`
	Seconds *float64 `json:"seconds,omitempty" jsonschema:"Sweep length in seconds, 1-30 (default 5)."`
	Purpose string   `json:"purpose,omitempty" jsonschema:"design (default) or validation."`
	Tag     string   `json:"tag,omitempty" jsonschema:"Free text kept with the measurements."`
	Subject string   `json:"subject,omitempty" jsonschema:"What is measured: speaker, driver or seat."`
	Compare string   `json:"compare,omitempty" jsonschema:"The comparison in progress, when measuring for it (required during a blind comparison); levelDb is then the listener's base volume and the option's offset is added."`
}

func (in measureAuto) body() map[string]any {
	b := map[string]any{"side": in.Side}
	if in.LevelDB != nil {
		b["levelDb"] = *in.LevelDB
	}
	if in.Seconds != nil {
		p := sweep.Defaults()
		p.Seconds = *in.Seconds
		b["sweep"] = p
	}
	for k, v := range map[string]string{"name": in.Name, "cal": in.Cal, "device": in.Device, "purpose": in.Purpose, "tag": in.Tag, "subject": in.Subject, "compare": in.Compare} {
		if v != "" {
			b[k] = v
		}
	}
	return b
}

type validateNow struct {
	LevelDB *float64 `json:"levelDb,omitempty" jsonschema:"Master volume during the sweeps in dB (default: the sweep ceiling less 10 dB)."`
	Cal     string   `json:"cal,omitempty" jsonschema:"Calibration ID (default: the only 90 degree calibration, if there is exactly one)."`
	Tag     string   `json:"tag,omitempty" jsonschema:"Tag for both measurements (default validate-YYYYMMDD-HHMM)."`
	Device  string   `json:"device,omitempty" jsonschema:"A piece of the microphone's input name."`
	Compare string   `json:"compare,omitempty" jsonschema:"The comparison in progress, when validating it (required during a blind comparison); levelDb is then the listener's base volume and the option's offset is added."`
}

type playStart struct {
	Kind     string   `json:"kind" jsonschema:"sweep, noise (pink), tone or music."`
	Side     string   `json:"side,omitempty" jsonschema:"L, R or both (default both). For music, L or R plays the track's mono mix on that speaker only."`
	LevelDB  *float64 `json:"levelDb,omitempty" jsonschema:"Master volume for a test signal in dB (required for sweep, noise and tone): a sweep at most the sweep ceiling, noise and tones at most the noise ceiling (odx_play_status gives both)."`
	VolumeDB *float64 `json:"volumeDb,omitempty" jsonschema:"Master volume for music in dB (default: left as it is; never above the volume ceiling)."`
	Seconds  *float64 `json:"seconds,omitempty" jsonschema:"Length of a test signal in seconds (sweep 1-30, noise and tone 1-120)."`
	Hz       *float64 `json:"hz,omitempty" jsonschema:"Tone frequency in Hz (default 1000)."`
	Path     string   `json:"path,omitempty" jsonschema:"For music: the track, relative to the music folder (odx_music_list)."`
	Compare  string   `json:"compare,omitempty" jsonschema:"The comparison in progress this is for (required during a blind comparison)."`
}

type musicList struct {
	Path string `json:"path,omitempty" jsonschema:"A folder inside the music folder (default its top)."`
}

type captureTest struct {
	Seconds *float64 `json:"seconds,omitempty" jsonschema:"How long to record, 0.5-5 s (default 1)."`
	Device  string   `json:"device,omitempty" jsonschema:"A piece of the input's name (default the gateway's, umik)."`
}

type liveStart struct {
	Path     string   `json:"path" jsonschema:"The track, relative to the music folder (odx_music_list)."`
	Side     string   `json:"side,omitempty" jsonschema:"both (default: stereo, left and right separated where the channels differ), or L or R (that speaker alone plays the track's mono mix: the cleanest single-side result)."`
	VolumeDB *float64 `json:"volumeDb,omitempty" jsonschema:"Master volume while the track plays, dB (default: as it is). Not allowed with compare: the comparison sets it."`
	Cal      string   `json:"cal,omitempty" jsonschema:"A calibration ID from odx_mic_cal_list."`
	Compare  string   `json:"compare,omitempty" jsonschema:"The comparison in progress: its contenders become the states (required during a blind comparison)."`
	Name     string   `json:"name,omitempty" jsonschema:"Name prefix for the stored measurements (default live)."`
}

type liveStatus struct {
	MaxPoints *int `json:"maxPoints,omitempty" jsonschema:"Thin each curve to this many points (default 48); 0 returns all."`
	States    bool `json:"states,omitempty" jsonschema:"Also return every state's averaged curves (for comparing what played), not just the live one."`
}

// thinCurves thins a live curves object {hz, sides: [{db, deg, coh}]} to n points.
func thinCurves(v any, n int) {
	c, ok := v.(map[string]any)
	if !ok || n <= 0 {
		return
	}
	hz, ok := c["hz"].([]any)
	if !ok || n >= len(hz) {
		return
	}
	idx := pick(len(hz), n)
	take := func(a []any) []any {
		out := make([]any, len(idx))
		for i, j := range idx {
			if j < len(a) {
				out[i] = a[j]
			}
		}
		return out
	}
	c["hz"] = take(hz)
	sides, _ := c["sides"].([]any)
	for _, s := range sides {
		sm, ok := s.(map[string]any)
		if !ok {
			continue
		}
		for _, k := range []string{"db", "deg", "coh"} {
			if a, ok := sm[k].([]any); ok {
				sm[k] = take(a)
			}
		}
	}
}

func closedLoopTools() []toolDef {
	sides := enum("L", "R", "both")
	return []toolDef{
		def("odx_measure_auto", "Measure automatically",
			"Measures without a browser: the gateway plays its sweep through the DEQX's own streamer (the normal "+
				"playback chain: active profile and EQ) while it records the measurement microphone plugged into its own "+
				"computer (a USB microphone such as a UMIK-1), finds the sweep "+
				"wherever the streamer's latency put it, and stores the result per side like a microphone recording "+
				"(origin recording, recording.via streamer, with the playback context). The DEQX is switched to its "+
				"streaming input at levelDb for the sweep and put back to its input and volume afterwards. Refused in "+
				"setup mode, during a blind comparison unless 'compare' names it, without a microphone (503), or above "+
				"the sweep ceiling. Takes about 10 s per side.",
			write, props(map[string][]func(*jsonschema.Schema){
				"side": {sides}, "seconds": {rng(sweep.MinSeconds, sweep.MaxSeconds)},
				"purpose": {enum(purposeEnum()...)}, "tag": {maxTagLen}, "subject": {enum(subjectEnum()...)},
			}),
			func(ctx context.Context, g *gateway, in measureAuto) (*mcp.CallToolResult, error) {
				return measureResult(ctx, g, "/api/measure/auto", in.body())
			}),
		def("odx_validate_now", "Validate now",
			"One automatic measurement of both sides at the seat (odx_measure_auto with purpose validation, subject "+
				"seat), tagged, and where to read the validation report: 'report' is the /api/validate query "+
				"(odx_validate_report with left and right), 'page' the web page. Uses the only 90 degree calibration "+
				"when there is exactly one and none is given.",
			write, props(map[string][]func(*jsonschema.Schema){"tag": {maxTagLen}}),
			func(ctx context.Context, g *gateway, in validateNow) (*mcp.CallToolResult, error) {
				b := map[string]any{}
				if in.LevelDB != nil {
					b["levelDb"] = *in.LevelDB
				}
				for k, v := range map[string]string{"cal": in.Cal, "tag": in.Tag, "device": in.Device, "compare": in.Compare} {
					if v != "" {
						b[k] = v
					}
				}
				return measureResult(ctx, g, "/api/validate/now", b)
			}),
		def("odx_play", "Play through the streamer",
			"Plays a test signal (sweep, pink noise, sine tone) or a track from the music folder through the DEQX's "+
				"streamer: the DEQX goes to its streaming input at the given Master and back to its input and volume when "+
				"it ends or on odx_play_stop (unless someone changed them meanwhile). Answers once the streamer plays. "+
				"Replaces anything the streamer was playing (AirPlay included).",
			write, props(map[string][]func(*jsonschema.Schema){
				"kind": {enum("sweep", "noise", "tone", "music")}, "side": {sides},
				"seconds": {rng(signal.MinSeconds, signal.MaxSeconds)}, "hz": {rng(10, 20000)},
			}),
			func(ctx context.Context, g *gateway, in playStart) (*mcp.CallToolResult, error) {
				b := map[string]any{"kind": in.Kind}
				if in.Side != "" {
					b["side"] = in.Side
				}
				if in.LevelDB != nil {
					b["levelDb"] = *in.LevelDB
				}
				if in.VolumeDB != nil {
					b["volumeDb"] = *in.VolumeDB
				}
				if in.Path != "" {
					b["path"] = in.Path
				}
				if in.Compare != "" {
					b["compare"] = in.Compare
				}
				switch in.Kind {
				case "sweep":
					p := sweep.Defaults()
					if in.Seconds != nil {
						p.Seconds = *in.Seconds
					}
					b["sweep"] = p
				case "noise":
					p := signal.DefaultNoise()
					if in.Seconds != nil {
						p.Seconds = *in.Seconds
					}
					b["noise"] = p
				case "tone":
					p := signal.DefaultTone()
					if in.Seconds != nil {
						p.Seconds = *in.Seconds
					}
					if in.Hz != nil {
						p.Hz = *in.Hz
					}
					b["tone"] = p
				}
				return call(ctx, g, http.MethodPost, "/api/play", b)
			}),
		def("odx_play_stop", "Stop the streamer playback",
			"Stops whatever the gateway plays through the streamer (a playback, an automatic or a live measurement) "+
				"and puts the DEQX back to its input and volume. A live measurement stores its states as it ends.",
			writeIdem, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/play/stop", map[string]any{})
			}),
		def("odx_play_status", "Streamer playback status",
			"What the gateway plays through the streamer now and played last (kind, title, stage, error, what the "+
				"DEQX goes back to), whether the streamer, the music folder and the microphone are available, and the "+
				"level ceilings. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/play", nil)
			}),
		def("odx_music_list", "List the music folder",
			"One folder of the gateway's music folder (serve --music-dir, default ~/Music): sub-folders, then audio "+
				"files (path, size). Paths are relative to the folder and cannot leave it. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, in musicList) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/music"+query("path", in.Path), nil)
			}),
		def("odx_capture_devices", "List microphone inputs",
			"The audio inputs of the computer the gateway runs on (macOS: ffmpeg's avfoundation; Linux: ALSA), and which one the gateway records "+
				"from (by a piece of its name, default umik), or why none matches. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/capture/devices", nil)
			}),
		def("odx_capture_test", "Test the microphone",
			"Records a moment from the gateway's microphone and reports its peak and RMS level: the check that ffmpeg "+
				"runs, the microphone is plugged in and the system lets the gateway hear it (digital silence means it "+
				"does not: on macOS the microphone permission is missing, on Linux the input is muted; the error says what "+
				"to do). Nothing is stored and the DEQX is not touched.",
			readOnly, props(map[string][]func(*jsonschema.Schema){"seconds": {rng(0.5, 5)}}),
			func(ctx context.Context, g *gateway, in captureTest) (*mcp.CallToolResult, error) {
				b := map[string]any{}
				if in.Seconds != nil {
					b["seconds"] = *in.Seconds
				}
				if in.Device != "" {
					b["device"] = in.Device
				}
				return call(ctx, g, http.MethodPost, "/api/capture/test", b)
			}),
		def("odx_live_start", "Start a live measurement",
			"Measures the room's transfer function from music: plays a track from the music folder through the "+
				"streamer while recording the microphone, aligns the recording to the track (clock drift tracked), and "+
				"averages H = Sxy/Sxx with its coherence. Every profile, bypass, EQ or comparison-contender change starts "+
				"a new state with its own average; at the end each state with at least 10 s of music is stored as a "+
				"measurement (origin live, method transfer-function, purpose validation, tag live:<id>). During a blind "+
				"comparison states are named by contender label only. Follow it with odx_live_status; end it with "+
				"odx_live_stop (or let the track end).",
			write, props(map[string][]func(*jsonschema.Schema){"side": {sides}}),
			func(ctx context.Context, g *gateway, in liveStart) (*mcp.CallToolResult, error) {
				b := map[string]any{"path": in.Path}
				if in.Side != "" {
					b["side"] = in.Side
				}
				if in.VolumeDB != nil {
					b["volumeDb"] = *in.VolumeDB
				}
				for k, v := range map[string]string{"cal": in.Cal, "compare": in.Compare, "name": in.Name} {
					if v != "" {
						b[k] = v
					}
				}
				return liveResult(ctx, g, http.MethodPost, "/api/live", b, 48)
			}),
		def("odx_live_status", "Live measurement status",
			"The live measurement running (or the last one): alignment (locked, clock drift in ppm, position in the "+
				"track), the states with their labels and seconds of music, the timeline of changes, and the live curve "+
				"(hz, and per side db, deg, coh: coherence 0-1, below about 0.5 the reading is unreliable). Each state "+
				"carries a verdict: quality (where the coherence holds, seconds of music, grade and summary), the target "+
				"it is checked against and checks per curve (the validation report's rule: third octaves 25-500 Hz within ±3 dB, "+
				"worst deviation, RMS, pass); the session carries lock (steadiness) and effects (the measured change "+
				"between states against what the EQ bands were designed to do). With states, every state's averaged "+
				"curves. Read-only.",
			readOnly, props(map[string][]func(*jsonschema.Schema){"maxPoints": {rng(0, 1000)}}),
			func(ctx context.Context, g *gateway, in liveStatus) (*mcp.CallToolResult, error) {
				n := 48
				if in.MaxPoints != nil {
					n = *in.MaxPoints
				}
				path := "/api/live"
				if in.States {
					path = "/api/live/snapshots"
				}
				return liveResult(ctx, g, http.MethodGet, path, nil, n)
			}),
		def("odx_live_stop", "Stop the live measurement",
			"Ends the live measurement: stores every state with enough music as a measurement (IDs in 'stored' and "+
				"per state), stops the streamer and puts the DEQX back to its input and volume.",
			writeIdem, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return liveResult(ctx, g, http.MethodPost, "/api/live/stop", map[string]any{}, 48)
			}),
	}
}

func measureResult(ctx context.Context, g *gateway, path string, body map[string]any) (*mcp.CallToolResult, error) {
	v, err := g.json(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	m, err := object(v)
	if err != nil {
		return nil, err
	}
	if ms, ok := m["measurements"].([]any); ok {
		for _, x := range ms {
			if mm, ok := x.(map[string]any); ok {
				delete(mm, "h")
				thin(mm, 48, "response")
			}
		}
	}
	return jsonResult(round(m, sigDigits))
}

// liveResult thins every curve in a live answer to n points.
func liveResult(ctx context.Context, g *gateway, method, path string, body any, n int) (*mcp.CallToolResult, error) {
	v, err := g.json(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	m, err := object(v)
	if err != nil {
		return nil, err
	}
	walk := func(s map[string]any) {
		thinCurves(s["live"], n)
		if sts, ok := s["states"].([]any); ok {
			for _, st := range sts {
				if sm, ok := st.(map[string]any); ok {
					thinCurves(sm["curves"], n)
					// The verdict's target curve is for the page's plot; its words and numbers stay.
					if v, ok := sm["verdict"].(map[string]any); ok {
						if t, ok := v["target"].(map[string]any); ok {
							delete(t, "db")
						}
					}
				}
			}
		}
	}
	walk(m)
	if s, ok := m["session"].(map[string]any); ok {
		walk(s)
	}
	return jsonResult(round(m, sigDigits))
}
