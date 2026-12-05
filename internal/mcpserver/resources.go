package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/fim/odx/docs"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// addResources offers the state, the measurement list and the docs as resources, and the large downloads the tools
// link to (an impulse WAV, a profile export) as resource templates. All are reads.
func addResources(s *mcp.Server, g *gateway) {
	jsonRes := func(path string, sig int) mcp.ResourceHandler {
		return func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			v, err := g.json(ctx, http.MethodGet, path, nil)
			if err != nil {
				return nil, err
			}
			if sig > 0 {
				v = round(v, sig)
			}
			b, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "application/json", Text: string(b)}}}, nil
		}
	}
	text := func(body string) mcp.ResourceHandler {
		return func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "text/markdown", Text: body}}}, nil
		}
	}
	s.AddResource(&mcp.Resource{URI: "odx://state", Name: "state", Title: "Unit state", MIMEType: "application/json",
		Description: "The gateway's snapshot of the unit: volume, mute, source, profile, trims, delays, PEQ."}, jsonRes("/api/state", 0))
	s.AddResource(&mcp.Resource{URI: "odx://measurements", Name: "measurements", Title: "Stored measurements", MIMEType: "application/json",
		Description: "Measurement state and the stored sweeps, without impulse data."}, jsonRes("/api/measure", 6))
	s.AddResource(&mcp.Resource{URI: "odx://docs/mcp", Name: "mcp-guide", Title: "odx MCP guide", MIMEType: "text/markdown",
		Description: "How the tools fit together, with the safety rules."}, text(docs.MCP))
	s.AddResource(&mcp.Resource{URI: "odx://docs/design", Name: "design", Title: "odx design notes", MIMEType: "text/markdown",
		Description: "The gateway's design, HTTP API and safety rules (docs/DESIGN.md)."}, text(docs.Design))

	s.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: "odx://measurements/{id}/impulse.wav", Name: "impulse-wav",
		Title: "Impulse response WAV", MIMEType: "audio/wav", Description: "A stored measurement's impulse response as a mono float32 WAV."},
		func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			id, ok := between(req.Params.URI, "odx://measurements/", "/impulse.wav")
			if !ok {
				return nil, mcp.ResourceNotFoundError(req.Params.URI)
			}
			b, _, err := g.raw(ctx, http.MethodGet, "/api/measure/"+esc(id)+"/wav", nil)
			if err != nil {
				return nil, err
			}
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "audio/wav", Blob: b}}}, nil
		})
	s.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: "odx://profiles/{name}/export.json", Name: "profile-export",
		Title: "Profile export", MIMEType: "application/json", Description: "A profile as an importable .deqx-profile.json document (read from the unit; can be megabytes)."},
		func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			name, ok := between(req.Params.URI, "odx://profiles/", "/export.json")
			if !ok {
				return nil, mcp.ResourceNotFoundError(req.Params.URI)
			}
			b, err := g.profileExport(ctx, name)
			if err != nil {
				return nil, err
			}
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "application/json", Text: string(b)}}}, nil
		})
}

// between returns the unescaped path segment of uri between prefix and suffix.
func between(uri, prefix, suffix string) (string, bool) {
	if !strings.HasPrefix(uri, prefix) || !strings.HasSuffix(uri, suffix) || len(uri) <= len(prefix)+len(suffix) {
		return "", false
	}
	v, err := url.PathUnescape(uri[len(prefix) : len(uri)-len(suffix)])
	if err != nil || v == "" || strings.Contains(v, "/") {
		return "", false
	}
	return v, true
}

// addPrompts offers two guided workflows. In read mode they stop at the previews.
func addPrompts(s *mcp.Server, mode Mode) {
	finish := "Then summarise what you would change and why. Do not write anything to the unit."
	if mode == Full {
		finish = "Then summarise what you would change and why, and ask the user before calling any tool that writes to the unit."
	}
	s.AddPrompt(&mcp.Prompt{Name: "room-eq-review", Title: "Review room EQ",
		Description: "Analyse in-room sweeps at the listening position and review the proposed bass cuts.",
		Arguments: []*mcp.PromptArgument{
			{Name: "left", Description: "Id of the left side's in-room measurement (optional; the newest is used if left out)."},
			{Name: "right", Description: "Id of the right side's in-room measurement (optional)."},
		}},
		func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			args := req.Params.Arguments
			text := "Review the room EQ for the DEQX system.\n" +
				"1. Call odx_state and odx_measure_list. Pick the in-room sweeps (whole side, channel -1/-2, taken at the seat)" + named(args) + ".\n" +
				"2. For each, read odx_analysis_response with fullRecord true and smooth 0.167, and odx_analysis_decay with fraction 3, to find modes below 300 Hz and long decays.\n" +
				"3. Call odx_roomeq_preview and compare its cuts with what you found; check the after curves against the target.\n" +
				"4. Check one cut with odx_analysis_waterfall (preset room) through eq unit or a saved set if useful.\n" + finish
			return &mcp.GetPromptResult{Description: "Room EQ review", Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: text}}}}, nil
		})
	s.AddPrompt(&mcp.Prompt{Name: "speaker-correction-review", Title: "Review speaker correction",
		Description: "Check near-field speaker measurements and preview an FIR correction.",
		Arguments: []*mcp.PromptArgument{
			{Name: "left", Description: "Id of the left speaker's measurement (optional)."},
			{Name: "right", Description: "Id of the right speaker's measurement (optional)."},
		}},
		func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			args := req.Params.Arguments
			text := "Review a speaker correction for the DEQX system.\n" +
				"1. Call odx_measure_list and pick the speaker measurements" + named(args) + "; note each one's gateMs, reflectionMs and micPeakDbfs (too quiet below about -40 dBFS).\n" +
				"2. Read odx_analysis_detail for each (magnitude, phase, group delay) at its suggested gate.\n" +
				"3. Call odx_correct_preview with the defaults and judge the corrected curves, the boost used and aheadLossDb; try linearPhase or a different smoothing if the result looks over-fitted.\n" + finish
			return &mcp.GetPromptResult{Description: "Speaker correction review", Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: text}}}}, nil
		})
}

func named(args map[string]string) string {
	var parts []string
	if v := args["left"]; v != "" {
		parts = append(parts, "left = "+v)
	}
	if v := args["right"]; v != "" {
		parts = append(parts, "right = "+v)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
