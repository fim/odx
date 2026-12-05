package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/validate"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Validation after a fix: finding measurements by the playback context they were taken in (and the sessions they
// form, e.g. around an A/B compare), and the validation report. Both read only.

type measurementsFind struct {
	Profile string  `json:"profile,omitempty" jsonschema:"Only measurements taken while this profile was active."`
	EQSet   string  `json:"eqSet,omitempty" jsonschema:"Only those taken with this saved EQ set on the unit, or 'custom' (bands matching no set) or 'off' (no bands)."`
	Purpose string  `json:"purpose,omitempty" jsonschema:"design (taken to design a correction or EQ) or validation (taken after the fix, to check it)."`
	Tag     string  `json:"tag,omitempty" jsonschema:"Only those with this tag, e.g. a compare (A/B) session's ID."`
	Since   string  `json:"since,omitempty" jsonschema:"Taken at or after this time, RFC 3339 (e.g. 2026-11-10T20:00:00Z)."`
	Until   string  `json:"until,omitempty" jsonschema:"Taken at or before this time, RFC 3339."`
	Gap     float64 `json:"gap,omitempty" jsonschema:"Minutes of pause that start a new session (default 30)."`
}

type tolerance struct {
	LowHz  float64 `json:"lowHz" jsonschema:"Lowest band centre this tolerance covers, Hz."`
	HighHz float64 `json:"highHz" jsonschema:"Highest band centre, Hz (exclusive, except for the last range)."`
	DB     float64 `json:"db" jsonschema:"Allowed deviation from the target, ± dB."`
}

type validateReport struct {
	Group          string      `json:"group,omitempty" jsonschema:"A measurement group holding the validation positions (odx_measure_groups_list). Or give left/right."`
	Left           []string    `json:"left,omitempty" jsonschema:"Validation measurement IDs, left side (positions measured after the fix)."`
	Right          []string    `json:"right,omitempty" jsonschema:"Validation measurement IDs, right side."`
	Both           []string    `json:"both,omitempty" jsonschema:"Validation measurement IDs of both speakers together (channel -3, L+R: a live measurement of music with both playing stores one per state). Checked as a part of its own (channel LR) beside the sides: no prediction, no pre-ringing, not in left against right. Never as a left or right ID."`
	DesignGroup    string      `json:"designGroup,omitempty" jsonschema:"The group the fix was designed from. Without design measurements there is no prediction and no before/after."`
	DesignLeft     []string    `json:"designLeft,omitempty" jsonschema:"Design measurement IDs, left side."`
	DesignRight    []string    `json:"designRight,omitempty" jsonschema:"Design measurement IDs, right side."`
	Profile        string      `json:"profile,omitempty" jsonschema:"The installed profile whose filter goes into the prediction; default: the one the validation measurements played through. 'none' for no filter."`
	Bypassed       *bool       `json:"bypassed,omitempty" jsonschema:"Use the profile's bypass filter; default: as the measurements' context says."`
	EQ             string      `json:"eq,omitempty" jsonschema:"The EQ in the prediction: context (default: the bands recorded with the validation measurements), unit (the unit's now), off, or a saved set's name."`
	SimulateEQ     bool        `json:"simulateEq,omitempty" jsonschema:"Apply that EQ to validation measurements whose path may not include it (setup-mode sweeps: whether the unit applies its EQ there is unverified). The result is labelled simulated."`
	SpeakerLeft    string      `json:"speakerLeft,omitempty" jsonschema:"A left speaker measurement (1 m) for the pre-ringing check; one taken without the profile is convolved with its filter (predicted)."`
	SpeakerRight   string      `json:"speakerRight,omitempty" jsonschema:"The same for the right speaker."`
	Tolerances     []tolerance `json:"tolerances,omitempty" jsonschema:"The scored tolerance ranges (the verdict), ascending; default ±3 dB 25-500 Hz, the range room EQ changes. The full range 20 Hz-20 kHz is reported beside it (fullBands: ±3 dB to 500 Hz, ±4 dB to 10 kHz, ±6 dB above), not scored."`
	Target         string      `json:"target,omitempty" jsonschema:"Target preset id: default, flat, harman2013, bk1974 or dolby-music; default: default. Or give targetSet."`
	TargetSet      string      `json:"targetSet,omitempty" jsonschema:"An EQ set's name: check against the target it was designed to (recorded with the set, or read from its name)."`
	RoomGainDB     *float64    `json:"roomGainDb,omitempty" jsonschema:"Target: bass allowance below the knee, dB (default 4), as for the room EQ."`
	KneeHz         *float64    `json:"kneeHz,omitempty" jsonschema:"Target: knee frequency, Hz (default 60)."`
	TiltDBPerOct   *float64    `json:"tiltDbPerOct,omitempty" jsonschema:"Target: tilt in dB per octave (default 0; negative lets the bass sit higher)."`
	Smooth         *float64    `json:"smooth,omitempty" jsonschema:"Smoothing in octaves before averaging (default 1/6)."`
	PreRingLimitDB *float64    `json:"preRingLimitDb,omitempty" jsonschema:"Pre-ringing limit: energy before the peak relative to the direct sound, dB (default -25)."`
	Points         int         `json:"points,omitempty" jsonschema:"Thin each curve (hz, measured, min, max, std, target, predicted, before, each position) to this many points; 0 returns all (24 per octave, about 240)."`
}

// purposeEnum is validate.Purposes for a schema enum.
func purposeEnum() []any {
	out := make([]any, len(validate.Purposes))
	for i, p := range validate.Purposes {
		out[i] = p
	}
	return out
}

// subjectEnum is validate.Subjects for a schema enum.
func subjectEnum() []any {
	out := make([]any, len(validate.Subjects))
	for i, s := range validate.Subjects {
		out[i] = s
	}
	return out
}

// maxTagLen bounds a tag property by validate.MaxTagLen.
func maxTagLen(s *jsonschema.Schema) { n := validate.MaxTagLen; s.MaxLength = &n }

func validateTools() []toolDef {
	return []toolDef{
		def("odx_measurements_find", "Find measurements by context",
			"Stored measurements filtered by the playback context they were taken in (profile, EQ set, purpose, tag, "+
				"time), newest first and without impulses, each with its context: purpose, tag, profile, bypassed, "+
				"eqSet with the bands, volumeDb (Master), chain (profile = normal playback through the profile and EQ, "+
				"a microphone recording; flat/driver = setup-mode sweep without the correction; profile-fir = setup-mode "+
				"sweep with the profile's filter loaded) and eq (applied, or unverified for setup-mode sweeps). Older "+
				"measurements have no context and match only filters that ask nothing of it. Also returns sessions: runs "+
				"of measurements in one context without a long pause (id, from, to, profile, eqSet, tag, purposes, count, "+
				"left and right IDs, both for measurements of both speakers together), e.g. everything measured around an A/B compare whose ID was the tag. A measurement "+
				"taken during a listening comparison carries compare (its ID, also the default tag) and compareLabel; "+
				"while that comparison is blind and running its context is hidden (hidden: true, no profile, EQ or "+
				"volume) and a validation report on it is refused, until the comparison ends. Read-only.",
			readOnly, props(map[string][]func(*jsonschema.Schema){
				"purpose": {enum(purposeEnum()...)}, "tag": {maxTagLen}, "gap": {above(0), atMost(validate.MaxSessionGapMin)},
			}),
			func(ctx context.Context, g *gateway, in measurementsFind) (*mcp.CallToolResult, error) {
				v, err := g.json(ctx, http.MethodGet, "/api/measurements"+query("profile", in.Profile, "eqSet", in.EQSet,
					"purpose", in.Purpose, "tag", in.Tag, "since", in.Since, "until", in.Until, "gap", in.Gap), nil)
				if err != nil {
					return nil, err
				}
				return jsonResult(round(v, sigDigits))
			}),
		def("odx_validate_report", "Validation report",
			"Checks the room after a fix (correction profile and/or room EQ installed) from validation measurements "+
				"taken through it: per side, the averaged measured response at the seat against the room-EQ target "+
				"per third octave with tolerance bands (pass/fail per band), against the prediction (the design "+
				"measurements run through the profile's filter and the EQ), the position spread, decay per octave "+
				"before (design) and after (validation), and pre-ringing of the corrected speaker; left against "+
				"right per band; with both, both speakers together (L+R, channel -3) against the target as a part of its own (channel LR, no prediction); a plain-language summary, pass, and notes on anything assumed (e.g. EQ inclusion "+
				"unverified in setup-mode sweeps, which simulateEq covers by simulation). Curves are relative to each "+
				"side's level over 300-600 Hz. Reads the installed profile's filter from the unit; changes nothing. "+
				"Read-only.",
			readOnly, props(map[string][]func(*jsonschema.Schema){
				"roomGainDb":     {rng(-roomeq.MaxRoomGainDB, roomeq.MaxRoomGainDB)},
				"tiltDbPerOct":   {rng(-roomeq.MaxTiltDBPerOct, roomeq.MaxTiltDBPerOct)},
				"kneeHz":         {above(0)},
				"smooth":         {rng(roomeq.MinSmoothOctaves, roomeq.MaxSmoothOctaves)},
				"preRingLimitDb": {rng(validate.MinPreRingLimitDB, validate.MaxPreRingLimitDB)},
				"points":         {dflt(96), atLeast(0)},
				"tolerances": {func(s *jsonschema.Schema) {
					n := validate.MaxTolerances
					s.MaxItems = &n
					it := s.Items
					if it == nil || it.Properties == nil {
						panic("tolerances: no item schema")
					}
					rng(validate.MinHz, validate.MaxHz)(it.Properties["lowHz"])
					rng(validate.MinHz, validate.MaxHz)(it.Properties["highHz"])
					above(0)(it.Properties["db"])
					atMost(validate.MaxToleranceDB)(it.Properties["db"])
				}},
			}),
			func(ctx context.Context, g *gateway, in validateReport) (*mcp.CallToolResult, error) {
				q := url.Values{}
				set := func(k, v string) {
					if v != "" {
						q.Set(k, v)
					}
				}
				set("group", in.Group)
				set("left", strings.Join(in.Left, ","))
				set("right", strings.Join(in.Right, ","))
				set("both", strings.Join(in.Both, ","))
				set("designGroup", in.DesignGroup)
				set("designLeft", strings.Join(in.DesignLeft, ","))
				set("designRight", strings.Join(in.DesignRight, ","))
				set("profile", in.Profile)
				set("eq", in.EQ)
				set("speakerLeft", in.SpeakerLeft)
				set("speakerRight", in.SpeakerRight)
				set("target", in.Target)
				set("targetSet", in.TargetSet)
				if in.Bypassed != nil {
					q.Set("bypassed", fmt.Sprint(*in.Bypassed))
				}
				if in.SimulateEQ {
					q.Set("simulateEq", "true")
				}
				if len(in.Tolerances) > 0 {
					ts := make([]validate.Tolerance, len(in.Tolerances))
					for i, t := range in.Tolerances {
						ts[i] = validate.Tolerance{LowHz: t.LowHz, HighHz: t.HighHz, DB: t.DB}
					}
					q.Set("tol", validate.FormatTolerances(ts))
				}
				for k, v := range map[string]*float64{"roomGainDb": in.RoomGainDB, "kneeHz": in.KneeHz, "tiltDbPerOct": in.TiltDBPerOct, "smooth": in.Smooth, "preRingLimitDb": in.PreRingLimitDB} {
					if v != nil {
						q.Set(k, fmt.Sprint(*v))
					}
				}
				v, err := g.json(ctx, http.MethodGet, "/api/validate?"+q.Encode(), nil)
				if err != nil {
					return nil, err
				}
				m, err := object(v)
				if err != nil {
					return nil, err
				}
				sides, _ := m["sides"].([]any)
				for _, s := range sides {
					side, ok := s.(map[string]any)
					if !ok {
						continue
					}
					thin(side, in.Points, "hz", "measured", "min", "max", "std", "target", "predicted", "before")
					if pos, ok := side["positions"].([]any); ok {
						for _, p := range pos {
							if pm, ok := p.(map[string]any); ok {
								thin(pm, in.Points, "db")
							}
						}
					}
				}
				return jsonResult(round(m, sigDigits))
			}),
	}
}
