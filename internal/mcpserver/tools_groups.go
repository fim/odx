package mcpserver

import (
	"context"
	"net/http"

	"github.com/fim/odx/internal/average"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Measurement groups are microphone positions around the seat, averaged per side for room EQ. Creating them and
// editing their members stays in the web UI and the CLI; the tools read them and their averages, and rename them.

type groupRename struct {
	Name string `json:"name" jsonschema:"The group's name, from odx_measure_groups_list."`
	To   string `json:"to" jsonschema:"Its new name (1-64 characters, no '/'); refused when another group has it."`
}

type groupAverage struct {
	Name         string   `json:"name" jsonschema:"The group's name, from odx_measure_groups_list."`
	Method       string   `json:"method,omitempty" jsonschema:"How the positions combine: power (default; the mean of their power) or db (the mean of their dB levels)."`
	Normalize    string   `json:"normalize,omitempty" jsonschema:"band (default): level-match the positions over the reference band first; none: average as measured."`
	RefLowHz     *float64 `json:"refLowHz,omitempty" jsonschema:"Bottom of the level-matching band, Hz (default 300)."`
	RefHighHz    *float64 `json:"refHighHz,omitempty" jsonschema:"Top of that band, Hz (default 600)."`
	CentreWeight *float64 `json:"centreWeight,omitempty" jsonschema:"Weight of each side's first (centre) position against 1 for the others (default 1)."`
	Lo           *float64 `json:"lo,omitempty" jsonschema:"Lowest frequency, Hz (default 20)."`
	Hi           *float64 `json:"hi,omitempty" jsonschema:"Highest frequency, Hz (default 20000)."`
	Smooth       *float64 `json:"smooth,omitempty" jsonschema:"Smoothing of each position in octaves before averaging (default 1/6)."`
	Points       int      `json:"points,omitempty" jsonschema:"Thin each side's curves (hz, db, min, max, std) to this many points; 0 returns all (48 per octave)."`
}

func groupTools() []toolDef {
	return []toolDef{
		def("odx_measure_groups_list", "List measurement groups",
			"The measurement groups: name, the left and right measurement ids (the positions around the seat), and "+
				"missing (members whose measurement has been deleted). Use a group with odx_measure_group_average or "+
				"odx_roomeq_preview's group. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/measure-groups", nil)
			}),
		def("odx_measure_group_rename", "Rename measurement group",
			"Renames a measurement group; its members and creation time stay. Destructive in that the old name "+
				"stops existing (anything using it, e.g. odx_roomeq_preview's group, must use the new one).",
			destroy, nil, func(ctx context.Context, g *gateway, in groupRename) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/measure-groups/"+esc(in.Name)+"/rename", map[string]string{"to": in.To})
			}),
		def("odx_measure_group_average", "Average a measurement group",
			"Each side's spatial average of a group's positions: per frequency hz, the average db, the lowest (min) and "+
				"highest (max) position and their standard deviation (std, how much the positions disagree), with each "+
				"member's level offset. A large std marks a peak or dip that belongs to one seat, not the room. Read-only.",
			readOnly, props(map[string][]func(*jsonschema.Schema){
				"method": {enum("power", "db")}, "normalize": {enum("band", "none")},
				"refLowHz": {above(0)}, "refHighHz": {above(0)},
				"centreWeight": {above(0), atMost(average.MaxCentreWeight)},
				"lo":           {above(0)}, "hi": {above(0), atMost(average.MaxHz)}, "points": {dflt(96)},
			}),
			func(ctx context.Context, g *gateway, in groupAverage) (*mcp.CallToolResult, error) {
				v, err := g.json(ctx, http.MethodGet, "/api/measure-groups/"+esc(in.Name)+"/average"+query(
					"method", in.Method, "normalize", in.Normalize, "refLo", in.RefLowHz, "refHi", in.RefHighHz,
					"centreWeight", in.CentreWeight, "lo", in.Lo, "hi", in.Hi, "smooth", in.Smooth), nil)
				if err != nil {
					return nil, err
				}
				m, err := object(v)
				if err != nil {
					return nil, err
				}
				sides, _ := m["sides"].([]any)
				for _, s := range sides {
					if side, ok := s.(map[string]any); ok {
						thin(side, in.Points, "hz", "db", "min", "max", "std")
					}
				}
				return jsonResult(round(m, sigDigits))
			}),
	}
}
