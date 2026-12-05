package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// registry lists every tool. Each wraps one gateway endpoint (docs/DESIGN.md, "HTTP API"); the checks live there.
func registry() []toolDef {
	var t []toolDef
	t = append(t, stateTools()...)
	t = append(t, playbackTools()...)
	t = append(t, profileTools()...)
	t = append(t, eqTools()...)
	t = append(t, outputTools()...)
	t = append(t, measureTools()...)
	t = append(t, groupTools()...)
	t = append(t, validateTools()...)
	t = append(t, analysisTools()...)
	t = append(t, designTools()...)
	t = append(t, importTools()...)
	t = append(t, micTools()...)
	t = append(t, compareTools()...)
	t = append(t, prefsTools()...)
	t = append(t, streamTools()...)
	t = append(t, closedLoopTools()...)
	t = append(t, diagTools()...)
	return t
}

type none struct{}

// ---- state ----

func stateTools() []toolDef {
	return []toolDef{
		def("odx_state", "Unit state",
			"Everything the gateway knows about the DEQX unit now: connected, volumeDb (Master, dB; 0 is full scale), "+
				"maxVolumeDb (the ceiling the gateway enforces), muted, source, sources (selectable), sourceLabels (each "+
				"input's shown name with its origin: local, unit or default; the unit's own name in unit), profile and bypassed, "+
				"profiles, trims/mutes/inverts per output 0-7, delays (samples at 48 kHz), peq (parametric EQ bands) and "+
				"peqOff (EQ turned off with its bands stashed). source \"setup\" means setup (measurement) mode. "+
				"While a blind or ABX comparison runs, blind is true and the fields listed in masked (profile, EQ, "+
				"delays, trims) are hidden and volumeDb is the listener's base volume; compare names the comparison. "+
				"Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/state", nil)
			}),
		def("odx_unit_status", "Unit identity and health",
			"Firmware versions, sample rate, board voltages, temperatures and fan from the unit's status service; "+
				"errors lists any reading that failed. Cached for 10 s. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/status", nil)
			}),
		def("odx_meters_snapshot", "Level meters",
			"One frame of the unit's live level meters: in (input channels) and out (outputs 0-7), in dBFS (0 is full "+
				"scale; about -100 or less is silence). Waits up to 5 s for the first frame. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				raw, err := g.firstEvent(ctx, "/api/levels", "levels", 5*time.Second)
				if err != nil {
					return nil, err
				}
				var v any
				if err := json.Unmarshal(raw, &v); err != nil {
					return nil, err
				}
				return jsonResult(round(v, sigDigits))
			}),
	}
}

// ---- volume, mute, source, setup ----

type volumeSet struct {
	DB float64 `json:"db" jsonschema:"Master volume in dB, 0 = full scale, negative is quieter (typical listening -40..-20). Refused (HTTP 422) above the gateway's ceiling (odx_state maxVolumeDb). Rounded to the unit's 0.5 dB steps."`
}

type volumeStep struct {
	Delta float64 `json:"delta" jsonschema:"Change in dB: positive is louder, negative quieter. Steps build on the last command, so quick repeats add up. The result is still refused above the ceiling."`
}

type muteSet struct {
	Muted bool `json:"muted" jsonschema:"true mutes the Master output, false unmutes it."`
}

type sourceSet struct {
	Source string `json:"source" jsonschema:"The input to play: streaming (the Volumio streamer), rca, optical2, xlr, usb, coax, phono, optical1 or aes. Aliases such as opt1 or AES-3 and the inputs' names (odx_state sourceLabels, e.g. tv) are accepted, case-insensitively; a name two inputs share is refused."`
}

type setupSet struct {
	On bool `json:"on" jsonschema:"true enters setup (speaker calibration and measurement) mode, false returns to normal playback."`
}

func playbackTools() []toolDef {
	return []toolDef{
		def("odx_volume_set", "Set volume",
			"Sets Master volume to an absolute level in dB. Writes to the unit. The gateway refuses levels above its "+
				"ceiling (see odx_state maxVolumeDb) and nothing is sent then. Returns the applied volumeDb. During a "+
				"blind comparison the level is the listener's base volume (the contender's offset stays under it).",
			writeIdem, props(map[string][]func(*jsonschema.Schema){"db": {rng(-127, 0)}}),
			func(ctx context.Context, g *gateway, in volumeSet) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/volume", map[string]float64{"db": in.DB})
			}),
		def("odx_volume_step", "Change volume",
			"Raises or lowers Master volume by a relative amount in dB. Writes to the unit. Refused above the "+
				"ceiling. Returns the applied volumeDb.",
			write, props(map[string][]func(*jsonschema.Schema){"delta": {rng(-30, 30)}}),
			func(ctx context.Context, g *gateway, in volumeStep) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/volume", map[string]float64{"delta": in.Delta})
			}),
		def("odx_mute_set", "Mute or unmute",
			"Mutes or unmutes the Master output. Writes to the unit. Shortly after a source switch the write is held "+
				"until the switch settles (a few seconds).",
			writeIdem, nil, func(ctx context.Context, g *gateway, in muteSet) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/mute", map[string]bool{"muted": in.Muted})
			}),
		def("odx_source_set", "Select input",
			"Selects the input source. Writes to the unit. Setup mode is not a source: use odx_setup_mode.",
			writeIdem, nil, func(ctx context.Context, g *gateway, in sourceSet) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/source", map[string]string{"source": in.Source})
			}),
		def("odx_setup_mode", "Setup mode on/off",
			"Enters or leaves the unit's setup (calibration) mode. Writes to the unit. Setup mode is required for "+
				"odx_measure_sweep; entering it takes over the outputs and drops Master to about -98 dB, and leaving it "+
				"restores normal playback. Always leave setup mode when measuring is done.",
			writeIdem, nil, func(ctx context.Context, g *gateway, in setupSet) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/setup", map[string]bool{"on": in.On})
			}),
	}
}

// ---- profiles ----

type profileName struct {
	Name string `json:"name" jsonschema:"The profile's exact name, as odx_profile_list shows it."`
}

type profileUse struct {
	Name   string `json:"name" jsonschema:"The profile's exact name, as odx_profile_list shows it."`
	Bypass bool   `json:"bypass,omitempty" jsonschema:"Select the profile's bypass version (pass-through, no correction filter) instead of the corrected one. Only for profiles with hasBypass."`
}

type profileBypass struct {
	On bool `json:"on" jsonschema:"true switches the active profile to its bypass (uncorrected) version, false back to the corrected one."`
}

type profileRename struct {
	From string `json:"from" jsonschema:"The existing profile's exact name."`
	To   string `json:"to" jsonschema:"The new name."`
}

type profileExport struct {
	Name   string `json:"name" jsonschema:"The profile's exact name."`
	Inline bool   `json:"inline,omitempty" jsonschema:"Include the whole document (often megabytes: it carries the filters and measurements) as an embedded resource. Without it, a summary and a resource link (odx://profiles/{name}/export.json) are returned."`
}

type profileImport struct {
	Profile map[string]any `json:"profile" jsonschema:"The .deqx-profile.json document, as odx_profile_export produces it."`
	Name    string         `json:"name,omitempty" jsonschema:"Name for the new profile; defaults to the document's profileName. Must not exist yet."`
	tweeterFields
}

// tweeterFields are the import tools' say about the tweeter outputs (6, 7). The tweeter high-pass rule is always
// on: a filter on 6 or 7 is taken when it passes, with no flag.
type tweeterFields struct {
	TweeterProtectHz       float64 `json:"tweeterProtectHz,omitempty" jsonschema:"Raise the tweeter high-pass rule's edge from 500 Hz to the tweeters' real protection frequency: filters on 6 and 7 must then be at least 20 dB down below it and 30 dB down below 0.4 times it. 500 to 20000; leave out for 500."`
	FullRangeOnHighOutputs bool    `json:"fullRangeOnHighOutputs,omitempty" jsonschema:"States that outputs 6 and 7 drive full-range speakers, not tweeters, which lifts the tweeter high-pass rule for them (the gateway logs it). Never set it to get a tweeter filter installed: a tweeter's filter passes the rule as it is. Leave false unless the user confirms the wiring."`
}

func profileTools() []toolDef {
	return []toolDef{
		def("odx_profile_list", "List profiles",
			"The unit's profiles (name, hasBypass) with the active one and whether it is bypassed. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				v, err := g.json(ctx, http.MethodGet, "/api/state", nil)
				if err != nil {
					return nil, err
				}
				s, err := object(v)
				if err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"active": s["profile"], "bypassed": s["bypassed"], "profiles": s["profiles"], "blind": s["blind"]})
			}),
		def("odx_profile_use", "Select profile",
			"Makes a profile active (optionally its bypass version). Writes to the unit; the profile's own PEQ and "+
				"delays come with it. Returns the new state.",
			writeIdem, nil, func(ctx context.Context, g *gateway, in profileUse) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/profile", map[string]any{"name": in.Name, "bypass": in.Bypass})
			}),
		def("odx_profile_bypass", "Bypass correction",
			"Switches the active profile between its corrected and bypass versions (a pass-through on full-range "+
				"outputs; an output behind a crossover keeps its band limits). Writes to the unit. "+
				"Refused (404) when the active profile has no bypass version. Returns the new state.",
			writeIdem, nil, func(ctx context.Context, g *gateway, in profileBypass) (*mcp.CallToolResult, error) {
				// The gateway picks the active profile under its profile lock: no read-then-write race here.
				return call(ctx, g, http.MethodPost, "/api/profile/bypass", map[string]bool{"on": in.On})
			}),
		def("odx_profile_rename", "Rename profile",
			"Renames a profile on the unit. Destructive: the old name stops existing, and anything referring to it "+
				"(a saved EQ off state follows the rename) must use the new one.",
			destroy, nil, func(ctx context.Context, g *gateway, in profileRename) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/profile/rename", map[string]string{"from": in.From, "to": in.To})
			}),
		def("odx_profile_duplicate", "Duplicate profile",
			"Copies a profile on the unit under a name the unit chooses. Writes to the unit; nothing is overwritten.",
			write, nil, func(ctx context.Context, g *gateway, in profileName) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/profile/duplicate", map[string]string{"name": in.Name})
			}),
		def("odx_profile_delete", "Delete profile",
			"Deletes a profile and its filters from the unit. Destructive and permanent: export it first "+
				"(odx_profile_export) if it might be wanted again. Confirm with the user before calling.",
			destroyIdem, nil, func(ctx context.Context, g *gateway, in profileName) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/profile/delete", map[string]string{"name": in.Name})
			}),
		def("odx_profile_export", "Export profile",
			"Reads a profile from the unit as an importable .deqx-profile.json document. Read-only (it can take up "+
				"to a minute). Returns a summary and a resource link unless inline is set.",
			readOnly, nil, func(ctx context.Context, g *gateway, in profileExport) (*mcp.CallToolResult, error) {
				b, err := g.profileExport(ctx, in.Name)
				if err != nil {
					return nil, err
				}
				uri := "odx://profiles/" + esc(in.Name) + "/export.json"
				if in.Inline {
					return &mcp.CallToolResult{Content: []mcp.Content{&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{
						URI: uri, MIMEType: "application/json", Text: string(b),
					}}}}, nil
				}
				var doc map[string]any
				if err := json.Unmarshal(b, &doc); err != nil {
					return nil, err
				}
				sum := map[string]any{"name": in.Name, "bytes": len(b), "keys": summarise(doc)}
				size := int64(len(b))
				res, err := jsonResult(sum)
				if err != nil {
					return nil, err
				}
				res.Content = append(res.Content, &mcp.ResourceLink{URI: uri, Name: in.Name + ".deqx-profile.json", MIMEType: "application/json", Size: &size})
				return res, nil
			}),
		def("odx_profile_import", "Import profile",
			"Creates a new profile on the unit from a .deqx-profile.json document. Installs filters on the unit "+
				"(destructive): its FIR is safety-checked first (tweeter high-pass, gain, length, format) and refused if "+
				"it fails. The name must not exist yet. Can take a minute.",
			destroy, nil, func(ctx context.Context, g *gateway, in profileImport) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/profile/import", in)
			}),
	}
}

// summarise describes a document's top-level fields without their contents: scalars as they are, arrays by length,
// objects by their keys.
func summarise(doc map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range doc {
		switch x := v.(type) {
		case []any:
			out[k] = fmt.Sprintf("array of %d", len(x))
		case map[string]any:
			keys := make([]string, 0, len(x))
			for kk := range x {
				keys = append(keys, kk)
			}
			if len(keys) > 20 {
				out[k] = fmt.Sprintf("object with %d keys", len(keys))
			} else {
				out[k] = "object: " + strings.Join(slices.Sorted(slices.Values(keys)), ", ")
			}
		case string:
			if len(x) > 200 {
				out[k] = fmt.Sprintf("string of %d bytes", len(x))
			} else {
				out[k] = x
			}
		default:
			out[k] = x
		}
	}
	return out
}

// ---- EQ ----

// band is one parametric EQ band, as the gateway's API takes it.
type band struct {
	Fc      float64 `json:"Fc" jsonschema:"Centre frequency in Hz, 10-24000."`
	DB      float64 `json:"dB" jsonschema:"Gain in dB, -24..24 (negative cuts)."`
	Q       float64 `json:"Q" jsonschema:"Quality factor, 0.1-30 (higher is narrower)."`
	Channel string  `json:"channel,omitempty" jsonschema:"L or R for one side; leave out for both."`
}

func bandItems(field string) schemaTweak {
	return func(p map[string]*jsonschema.Schema) {
		it := p[field].Items
		if it == nil {
			panic("bands schema has no items")
		}
		rng(10, 24000)(it.Properties["Fc"])
		rng(-24, 24)(it.Properties["dB"])
		rng(0.1, 30)(it.Properties["Q"])
		enum("L", "R")(it.Properties["channel"])
	}
}

type eqSet struct {
	Bands []band `json:"bands" jsonschema:"The complete new band list; it replaces every band on the active profile. Empty clears the EQ."`
}

type eqSetName struct {
	Name string `json:"name" jsonschema:"The EQ set's name (1-64 characters, no /, not off or unit)."`
}

type eqSetSave struct {
	Name  string  `json:"name" jsonschema:"The EQ set's name (1-64 characters, no /, not off or unit). An existing set of this name is overwritten."`
	Bands *[]band `json:"bands,omitempty" jsonschema:"The bands to save. Leave out to save the unit's current bands (the stashed ones while the EQ is off)."`
}

func eqTools() []toolDef {
	return []toolDef{
		def("odx_eq_get", "Read EQ",
			"The active profile's parametric EQ bands (Fc Hz, dB, Q, channel L/R or both) and whether the EQ is off "+
				"(bands stashed). Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				v, err := g.json(ctx, http.MethodGet, "/api/state", nil)
				if err != nil {
					return nil, err
				}
				s, err := object(v)
				if err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"profile": s["profile"], "bypassed": s["bypassed"], "bands": s["peq"], "off": s["peqOff"], "blind": s["blind"]})
			}),
		def("odx_eq_set", "Write EQ",
			"Replaces the active profile's parametric EQ with the bands given. Destructive: the previous bands are "+
				"overwritten (save them first with odx_eq_sets_save if they matter). Returns the bands as the unit "+
				"holds them.",
			destroyIdem, bandItems("bands"), func(ctx context.Context, g *gateway, in eqSet) (*mcp.CallToolResult, error) {
				if in.Bands == nil {
					in.Bands = []band{}
				}
				return call(ctx, g, http.MethodPut, "/api/peq", in)
			}),
		def("odx_eq_clear", "Clear EQ",
			"Removes every parametric EQ band from the active profile. Destructive; to switch the EQ off reversibly "+
				"use odx_eq_off instead.",
			destroyIdem, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPut, "/api/peq", map[string]any{"bands": []band{}})
			}),
		def("odx_eq_sets_list", "List EQ sets",
			"The EQ sets saved on the gateway (name and bands) and whether the active profile's EQ is off. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/peq/sets", nil)
			}),
		def("odx_eq_sets_save", "Save EQ set",
			"Saves an EQ set on the gateway (not the unit): the bands given, or the unit's current bands. Overwrites "+
				"a set of the same name.",
			destroyIdem, bandItems("bands"), func(ctx context.Context, g *gateway, in eqSetSave) (*mcp.CallToolResult, error) {
				body := map[string]any{}
				if in.Bands != nil {
					body["bands"] = *in.Bands
				}
				return call(ctx, g, http.MethodPut, "/api/peq/sets/"+esc(in.Name), body)
			}),
		def("odx_eq_sets_use", "Apply EQ set",
			"Writes a saved EQ set to the active profile's PEQ, replacing its bands. Destructive for the bands that "+
				"were there.",
			destroyIdem, nil, func(ctx context.Context, g *gateway, in eqSetName) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/peq/sets/"+esc(in.Name)+"/apply", nil)
			}),
		def("odx_eq_sets_forget", "Delete EQ set",
			"Deletes a saved EQ set from the gateway. The unit is not touched.",
			destroyIdem, nil, func(ctx context.Context, g *gateway, in eqSetName) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodDelete, "/api/peq/sets/"+esc(in.Name), nil)
			}),
		def("odx_peq_limits", "PEQ band limits",
			"The limits every parametric EQ band must stay within (inclusive): fcMinHz/fcMaxHz, gainMinDb/gainMaxDb, "+
				"qMin/qMax and the channels (\"\" is both). The gateway refuses any band outside them. Read-only; needs no unit.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/peq/limits", nil)
			}),
		def("odx_eq_off", "EQ off",
			"Turns the active profile's EQ off: stashes its bands on the gateway and clears them on the unit. A no-op "+
				"if already off. Reversible with odx_eq_on while the same profile (and bypass state) is active.",
			destroyIdem, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/peq/off", nil)
			}),
		def("odx_eq_on", "EQ on",
			"Restores the bands odx_eq_off stashed for the active profile. Refused (409) when this profile's EQ is not off.",
			destroyIdem, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/peq/on", nil)
			}),
		def("odx_undo", "Undo the last EQ or profile write",
			"Puts back the profile variant (profile, bypass), its EQ bands and its EQ off state from just before the last "+
				"EQ or profile-select write (state.undo says what that was). One level, used once; 409 when there is "+
				"nothing to undo or a blind comparison runs, 404 when that profile no longer exists.",
			destroy, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/undo", map[string]any{})
			}),
	}
}

// ---- outputs: trims, delays, polarity ----

type trimSet struct {
	Channel int      `json:"channel" jsonschema:"Output 0-7. 6 and 7 are the tweeter outputs."`
	DB      *float64 `json:"db,omitempty" jsonschema:"Output trim in dB, -12..12 in 0.5 dB steps."`
	Muted   *bool    `json:"muted,omitempty" jsonschema:"Mute (true) or unmute (false) this output."`
}

type polaritySet struct {
	Channel  int  `json:"channel" jsonschema:"Output 0-7."`
	Inverted bool `json:"inverted" jsonschema:"true inverts this output's polarity, false restores normal polarity."`
}

type delaySet struct {
	Channel int `json:"channel" jsonschema:"Output 0-7."`
	Samples int `json:"samples" jsonschema:"Delay in samples at 48 kHz (0-48000; 48 samples = 1 ms, about 34 cm of sound travel)."`
}

func outputTools() []toolDef {
	return []toolDef{
		def("odx_trim_set", "Output trim / mute",
			"Sets one output's trim and/or mute. Writes to the unit. Give db, muted or both.",
			writeIdem, props(map[string][]func(*jsonschema.Schema){"channel": {rng(0, 7)}, "db": {rng(-12, 12)}}),
			func(ctx context.Context, g *gateway, in trimSet) (*mcp.CallToolResult, error) {
				body := map[string]any{"channel": in.Channel}
				if in.DB != nil {
					body["db"] = *in.DB
				}
				if in.Muted != nil {
					body["muted"] = *in.Muted
				}
				return call(ctx, g, http.MethodPost, "/api/trim", body)
			}),
		def("odx_polarity_set", "Output polarity",
			"Inverts or restores one output's polarity. Writes to the unit.",
			writeIdem, props(map[string][]func(*jsonschema.Schema){"channel": {rng(0, 7)}}),
			func(ctx context.Context, g *gateway, in polaritySet) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/trim", map[string]any{"channel": in.Channel, "inverted": in.Inverted})
			}),
		def("odx_delay_set", "Output delay",
			"Sets one output's delay on the active profile. Writes to the unit. Returns all eight delays.",
			writeIdem, props(map[string][]func(*jsonschema.Schema){"channel": {rng(0, 7)}, "samples": {rng(0, 48000)}}),
			func(ctx context.Context, g *gateway, in delaySet) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/delay", in)
			}),
	}
}
