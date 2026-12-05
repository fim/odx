// Package mcpserver exposes the odx gateway to AI clients over the Model Context Protocol (spec revision
// 2025-11-25 and the SDK's newer 2026-07-28; github.com/modelcontextprotocol/go-sdk). Every tool is a thin wrapper
// over one gateway HTTP endpoint, called in-process when mounted on the gateway (/mcp) or over the network by the
// stdio proxy (`odx mcp`), so the gateway's safety checks apply unchanged. See docs/MCP.md.
package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/fim/odx/internal/origin"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Mode is how much of the gateway MCP clients get.
type Mode string

const (
	Off  Mode = "off"  // no MCP endpoint
	Read Mode = "read" // read-only tools: state, measurements, analysis, previews, logs
	Full Mode = "full" // everything the HTTP API offers
)

// ParseMode reads a --mcp flag value.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(strings.ToLower(strings.TrimSpace(s))); m {
	case Off, Read, Full:
		return m, nil
	}
	return "", fmt.Errorf("--mcp must be off, read or full, not %q", s)
}

// Version is reported to clients as the server version.
var Version = "dev"

const instructions = "This server controls a DEQX PRE-8 preamplifier/DSP processor and its Volumio streamer through " +
	"the odx gateway. Start with odx_state (volume, mute, source, profile, EQ). Volumes are Master attenuation in dB " +
	"(0 dB is full scale; typical listening is -40..-20); the gateway refuses anything above the ceiling in " +
	"state.maxVolumeDb. Outputs are numbered 0-7; 6 and 7 are tweeter outputs and are never swept. Measuring needs " +
	"setup mode (odx_setup_mode), which takes over the unit's outputs: always leave setup mode when done. Analysis " +
	"and preview tools never change the unit. Tools that write to the unit say so in their description; prefer a " +
	"preview before an apply or install, and ask the user before anything destructive. Which write tools are offered " +
	"depends on how the gateway was started (state.writes lists the classes of writes it allows; a read-only gateway " +
	"offers none): when a tool you need is not listed, say so instead of working around it. Results with long curves are " +
	"thinned and rounded to 4 significant digits; ask for more points when you need them. The guide is the resource " +
	"odx://docs/mcp."

// New builds the MCP server over a gateway reached through client at base (e.g. http://127.0.0.1:7341, or any base
// for an InProcess client). Mode Read registers only the read-only tools; opts say which
// classes of writes a Full server may offer (WithWrites).
func New(client *http.Client, base string, mode Mode, opts ...Option) *mcp.Server {
	var o options
	for _, f := range opts {
		f(&o)
	}
	g := &gateway{http: client, base: strings.TrimRight(base, "/")}
	s := mcp.NewServer(&mcp.Implementation{Name: "odx", Title: "odx (DEQX PRE-8 control)", Version: Version}, &mcp.ServerOptions{
		Instructions: instructions,
		Capabilities: &mcp.ServerCapabilities{}, // no logging capability: the server sends no log messages
	})
	for _, t := range registry() {
		if !t.offered(mode, o.writes) {
			continue
		}
		t.add(s, g)
	}
	addResources(s, g)
	addPrompts(s, mode)
	return s
}

// Handler serves MCP's Streamable HTTP transport for the gateway, with its tools calling api (the gateway's own
// HTTP API handler) in-process. It is stateless: every request stands alone, so a restarted gateway needs no
// session recovery and nothing is kept per client. Mode Off returns nil.
//
// Browser requests must pass policy, the same origin rule as the API's write guard. That satisfies the transport
// spec's DNS-rebinding rule (2025-11-25, basic/transports, "Security Warning": validate Origin, answer 403 when it is
// present and invalid, optionally with a JSON-RPC error without an id). The SDK's own check, on by default, also
// refuses a non-loopback Host arriving on a loopback address. opts are New's.
func Handler(api http.Handler, mode Mode, policy *origin.Policy, opts ...Option) http.Handler {
	if mode == Off {
		return nil
	}
	srv := New(InProcess(api), "http://odx.internal", mode, opts...)
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// Imports carry base64 WAVs and profile documents; the gateway's own limits (64 MB) still apply after this.
		MaxRequestBodyBytes: 96 << 20,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !policy.Allowed(r) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "error": map[string]any{
				"code": -32600, "message": "MCP requests from another origin are not allowed",
			}})
			return
		}
		h.ServeHTTP(w, r)
	})
}

// toolDef is one tool: its metadata and how to register it.
type toolDef struct {
	name string
	read bool
	add  func(s *mcp.Server, g *gateway)
}

// hint is a tool's behaviour, for its MCP annotations.
type hint int

const (
	readOnly    hint = iota // reads only (the unit, the gateway's files or nothing)
	write                   // changes something, additively or reversibly by setting it back
	writeIdem               // a write that repeating with the same arguments does not change further
	destroy                 // overwrites or removes something that cannot simply be set back (EQ, profiles, data)
	destroyIdem             // destroy, idempotent
)

func (h hint) annotations(title string) *mcp.ToolAnnotations {
	f, t := false, true
	a := &mcp.ToolAnnotations{Title: title, OpenWorldHint: &f}
	switch h {
	case readOnly:
		a.ReadOnlyHint, a.IdempotentHint = true, true
	case write:
		a.DestructiveHint = &f
	case writeIdem:
		a.DestructiveHint, a.IdempotentHint = &f, true
	case destroy:
		a.DestructiveHint = &t
	case destroyIdem:
		a.DestructiveHint, a.IdempotentHint = &t, true
	}
	return a
}

// schemaTweak adjusts one property of an inferred input schema: ranges, enums, defaults.
type schemaTweak func(props map[string]*jsonschema.Schema)

// def declares a tool whose input is In. Its schema is inferred from In's json and jsonschema tags (fields without
// omitempty are required), then cleaned of the "null" alternatives Go pointers and slices bring and adjusted by
// tweak. run returns the tool's result; an error becomes an error result the model can read.
func def[In any](name, title, desc string, h hint, tweak schemaTweak, run func(ctx context.Context, g *gateway, in In) (*mcp.CallToolResult, error)) toolDef {
	return toolDef{name: name, read: h == readOnly, add: func(s *mcp.Server, g *gateway) {
		schema, err := jsonschema.For[In](nil)
		if err != nil {
			panic(fmt.Sprintf("tool %s: %v", name, err))
		}
		dropNull(schema)
		if schema.Properties == nil {
			schema.Properties = map[string]*jsonschema.Schema{}
		}
		if tweak != nil {
			tweak(schema.Properties)
		}
		mcp.AddTool(s, &mcp.Tool{Name: name, Title: title, Description: desc, InputSchema: schema, Annotations: h.annotations(title)},
			func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
				res, err := run(ctx, g, in)
				if h != readOnly {
					// Whatever it did, and even if it failed half-way, a write may have changed a profile.
					g.invalidateExports()
				}
				return res, nil, err
			})
	}}
}

// dropNull turns the ["null", T] types inferred for Go pointers and slices into plain T: optional inputs are left
// out, not sent as null.
func dropNull(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	if len(s.Types) > 0 {
		types := slices.DeleteFunc(slices.Clone(s.Types), func(t string) bool { return t == "null" })
		if len(types) == 1 {
			s.Type, s.Types = types[0], nil
		} else {
			s.Types = types
		}
	}
	for _, p := range s.Properties {
		dropNull(p)
	}
	dropNull(s.Items)
	if s.AdditionalProperties != nil {
		dropNull(s.AdditionalProperties)
	}
}

// Schema tweak helpers.

func rng(lo, hi float64) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) { s.Minimum, s.Maximum = &lo, &hi }
}

func atLeast(lo float64) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) { s.Minimum = &lo }
}

func atMost(hi float64) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) { s.Maximum = &hi }
}

func above(lo float64) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) { s.ExclusiveMinimum = &lo }
}

func enum(vals ...any) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) { s.Enum = vals }
}

func dflt(v any) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) {
		b, _ := json.Marshal(v)
		s.Default = b
	}
}

// props applies per-property adjustments; a name that is not a property panics, so a typo fails every test.
func props(adj map[string][]func(*jsonschema.Schema)) schemaTweak {
	return func(p map[string]*jsonschema.Schema) {
		for name, fns := range adj {
			s, ok := p[name]
			if !ok {
				panic(fmt.Sprintf("schema has no property %q", name))
			}
			for _, fn := range fns {
				fn(s)
			}
		}
	}
}

// Results.

// jsonResult returns v as compact JSON text.
func jsonResult(v any) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil
}

func textResult(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// call runs one gateway request and returns its JSON answer as the result.
func call(ctx context.Context, g *gateway, method, path string, body any) (*mcp.CallToolResult, error) {
	v, err := g.json(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	return jsonResult(v)
}

// object asserts a decoded JSON object.
func object(v any) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("the gateway answered %s where an object was expected", reflect.TypeOf(v))
	}
	return m, nil
}

// query builds a query string from the set values; zero values are left out.
func query(kv ...any) string {
	q := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		k := kv[i].(string)
		switch v := kv[i+1].(type) {
		case string:
			if v != "" {
				q.Set(k, v)
			}
		case float64:
			if v != 0 {
				q.Set(k, fmt.Sprint(v))
			}
		case int:
			if v != 0 {
				q.Set(k, fmt.Sprint(v))
			}
		case *float64:
			if v != nil {
				q.Set(k, fmt.Sprint(*v))
			}
		}
	}
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}

func esc(s string) string { return url.PathEscape(s) }
