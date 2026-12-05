package mcpserver

import (
	"context"
	"net/http"

	"github.com/fim/odx/internal/compare"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---- listening comparisons (level-matched, optionally blind) ----

type compareContender struct {
	Profile string `json:"profile" jsonschema:"The profile's exact name, from odx_profile_list."`
	Bypass  bool   `json:"bypass,omitempty" jsonschema:"Play the profile's bypass (uncorrected) version."`
	EQ      string `json:"eq,omitempty" jsonschema:"An EQ set's name (odx_eq_sets_list), or off for no EQ. Leave out for the bands the profile has stored."`
}

type compareSeat struct {
	Left  string `json:"left,omitempty" jsonschema:"Id of the left side's whole-side seat measurement (channel -1); default the newest."`
	Right string `json:"right,omitempty" jsonschema:"Id of the right side's whole-side seat measurement (channel -2); default the newest."`
}

type compareCreate struct {
	Mode       string             `json:"mode,omitempty" jsonschema:"ab: labelled A/B(/C/D), identities and offsets shown. blind: shuffled numbers, rate them, revealed at the end. abx: exactly two contenders, X is A or B at random per trial."`
	Contenders []compareContender `json:"contenders" jsonschema:"What to compare, 2 to 4: each a profile (normal or bypass) with an EQ."`
	Seat       *compareSeat       `json:"seat,omitempty" jsonschema:"The seat measurements the loudness is predicted from; default the newest whole-side ones."`
	Trials     int                `json:"trials,omitempty" jsonschema:"ABX trials (abx mode only; default 10)."`
}

type compareID struct {
	ID string `json:"id" jsonschema:"The comparison's id, from odx_compare_create or odx_compare_list."`
}

type compareSelect struct {
	ID    string `json:"id" jsonschema:"The comparison's id."`
	Label string `json:"label" jsonschema:"What to play: A, B, C or D (ab), 1-4 (blind), or A, B or X (abx)."`
}

type compareTrim struct {
	ID    string  `json:"id" jsonschema:"The comparison's id."`
	Label string  `json:"label" jsonschema:"The label to trim (not X)."`
	DB    float64 `json:"db" jsonschema:"Manual trim in dB added to the predicted offset, for when ears or a later measurement disagree with the prediction. Takes effect at the next switch to it."`
}

type compareRate struct {
	ID     string `json:"id" jsonschema:"The comparison's id."`
	Label  string `json:"label" jsonschema:"The label to rate."`
	Rating int    `json:"rating" jsonschema:"The listener's score for it; 0 clears the rating."`
}

type compareABX struct {
	ID     string `json:"id" jsonschema:"The id of a labelled comparison of exactly two contenders."`
	Trials int    `json:"trials,omitempty" jsonschema:"Number of trials."`
}

type compareAnswer struct {
	ID     string `json:"id" jsonschema:"The comparison's id."`
	Answer string `json:"answer" jsonschema:"The listener's answer for the trial in progress: X is A, or X is B."`
}

func compareTools() []toolDef {
	trials := func(s *jsonschema.Schema) {
		rng(compare.MinTrials, compare.MaxTrials)(s)
		dflt(compare.DefaultTrials)(s)
	}
	return []toolDef{
		def("odx_compare_list", "List comparisons",
			"The listening comparison in progress (active) and the recent ones, newest first. A blind or ABX "+
				"comparison shows nothing that identifies its contenders until it has ended. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/compare", nil)
			}),
		def("odx_compare_show", "Show comparison",
			"One comparison: its labels (with identity, predicted loudness and offsets unless blind), the label "+
				"playing, ratings, ABX progress, and once ended the reveal and the ABX score with its p-value. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, in compareID) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/compare/"+esc(in.ID), nil)
			}),
		def("odx_compare_create", "Start a comparison",
			"Starts a level-matched listening comparison of 2-4 contenders. The gateway predicts each one's loudness "+
				"at the seat (pink noise through the seat measurement, the profile's filter and the EQ, K-weighted) "+
				"and trims every contender down to the quietest, so a louder one never wins by being louder. Nothing "+
				"is switched yet: use odx_compare_select. Reads each profile's filter from the unit once (can take "+
				"a while). In blind and abx modes the state tools hide the profile, EQ and Master until it ends. Only "+
				"one comparison runs at a time.",
			write, func(p map[string]*jsonschema.Schema) {
				enum(string(compare.Labelled), string(compare.Blind), string(compare.ABX))(p["mode"])
				dflt(string(compare.Labelled))(p["mode"])
				lo, hi := compare.MinContenders, compare.MaxContenders
				p["contenders"].MinItems, p["contenders"].MaxItems = &lo, &hi
				// No schema default here: the SDK would fill it in, and trials outside abx mode are refused.
				rng(compare.MinTrials, compare.MaxTrials)(p["trials"])
			}, func(ctx context.Context, g *gateway, in compareCreate) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/compare", in)
			}),
		def("odx_compare_select", "Play a contender",
			"Switches to a label's contender and sets Master to the listener's base volume plus its offset: the "+
				"profile is selected and confirmed, the EQ applied, the volume written and read back. Writes to the "+
				"unit, and an EQ set is written into that profile's stored EQ (destructive, as odx_eq_sets_use). "+
				"Refused, with nothing changed, if the match would need Master above the ceiling. The base follows "+
				"any volume change the listener makes between switches.",
			destroy, nil, func(ctx context.Context, g *gateway, in compareSelect) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/compare/"+esc(in.ID)+"/select", map[string]string{"label": in.Label})
			}),
		def("odx_compare_trim", "Trim a contender",
			"Sets a manual level trim on one label, added to its predicted offset (kept in the comparison). It "+
				"applies at the next switch to that label. X cannot be trimmed.",
			writeIdem, props(map[string][]func(*jsonschema.Schema){"db": {rng(-compare.MaxTrimDB, compare.MaxTrimDB)}}),
			func(ctx context.Context, g *gateway, in compareTrim) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/compare/"+esc(in.ID)+"/trim", map[string]any{"label": in.Label, "db": in.DB})
			}),
		def("odx_compare_rate", "Rate a contender",
			"Records the listener's rating of a label (ab or blind mode). Blind ratings are matched to the "+
				"contenders only at the end.",
			writeIdem, props(map[string][]func(*jsonschema.Schema){"rating": {rng(0, compare.MaxRating)}}),
			func(ctx context.Context, g *gateway, in compareRate) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/compare/"+esc(in.ID)+"/rate", map[string]any{"label": in.Label, "rating": in.Rating})
			}),
		def("odx_compare_abx_start", "Start ABX trials",
			"Turns a labelled comparison of exactly two contenders into an ABX test: in each trial X is A or B at "+
				"random, chosen and kept by the gateway. The listener may play A, B and X freely, then answers. From "+
				"now on the state tools hide what is playing.",
			write, props(map[string][]func(*jsonschema.Schema){"trials": {trials}}),
			func(ctx context.Context, g *gateway, in compareABX) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/compare/"+esc(in.ID)+"/abx", map[string]int{"trials": in.Trials})
			}),
		def("odx_compare_answer", "Answer an ABX trial",
			"Records the listener's answer for the trial in progress (X is A, or X is B) and moves to the next. "+
				"Answers are not scored until the end; after the last trial the test ends and the result shows the "+
				"score, the exact one-sided binomial p-value and every trial's truth.",
			write, props(map[string][]func(*jsonschema.Schema){"answer": {enum("A", "B")}}),
			func(ctx context.Context, g *gateway, in compareAnswer) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/compare/"+esc(in.ID)+"/answer", map[string]string{"answer": in.Answer})
			}),
		def("odx_compare_end", "End a comparison",
			"Ends the comparison: reveals a blind order and the ABX trials answered so far (scored), and lifts the "+
				"blind masking. The unit stays as it is.",
			write, nil, func(ctx context.Context, g *gateway, in compareID) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/compare/"+esc(in.ID)+"/end", nil)
			}),
		def("odx_compare_abandon", "Abandon a comparison",
			"Drops a comparison without a reveal and lifts the blind masking. Its ratings and answers are lost.",
			destroyIdem, nil, func(ctx context.Context, g *gateway, in compareID) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodDelete, "/api/compare/"+esc(in.ID), nil)
			}),
	}
}
