package mcpserver

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/fim/odx/docs"
	"github.com/fim/odx/internal/writes"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The guide (docs/MCP.md) is served to assistants as odx://docs/mcp, so it must name every tool the server can
// register and no tool it cannot: a model plans from it.
func TestGuideNamesEveryToolAndNoOther(t *testing.T) {
	var tools []string
	for _, d := range registry() {
		tools = append(tools, d.name)
	}
	named := regexp.MustCompile(`\bodx_[a-z0-9_]+\b`).FindAllString(docs.MCP, -1)
	slices.Sort(named)
	named = slices.Compact(named)
	for _, name := range tools {
		if !slices.Contains(named, name) {
			t.Errorf("docs/MCP.md does not name the tool %s", name)
		}
	}
	for _, name := range named {
		if !slices.Contains(tools, name) {
			t.Errorf("docs/MCP.md names %s, which is not a tool", name)
		}
	}
}

// The guide's table of write classes must agree with toolClasses: each tool of a class is named on its class's row.
func TestGuideClassTableMatchesToolClasses(t *testing.T) {
	rows := map[writes.Class]string{}
	for _, line := range strings.Split(docs.MCP, "\n") {
		for _, c := range writes.Classes {
			if strings.HasPrefix(line, "| `"+string(c)+"` |") {
				rows[c] = line
			}
		}
	}
	for _, c := range writes.Classes {
		if rows[c] == "" {
			t.Fatalf("docs/MCP.md has no table row for the class %s", c)
		}
	}
	for name, set := range toolClasses {
		for _, c := range writes.Classes {
			listed := strings.Contains(rows[c], "`"+name+"`")
			if set.Has(c) && !listed {
				t.Errorf("docs/MCP.md: %s needs the class %s but is not on its row", name, c)
			}
			if !set.Has(c) && listed {
				t.Errorf("docs/MCP.md: %s is on the row of %s, which it does not need", name, c)
			}
		}
	}
}

// What a client is shown (the server's instructions, every tool's title, description and parameter descriptions,
// the resources and the prompts) is read by strangers and their assistants: no number that is only one install's
// default, no vendor service odx does not use, nothing about a person or a home network.
func TestWhatClientsAreShownIsForStrangers(t *testing.T) {
	s := New(nil, "http://gateway.invalid", Full, WithWrites(writes.All()))
	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Run(ctx, st) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "guide-test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	shown := map[string]string{"instructions": instructions, "docs/MCP.md": docs.MCP}
	tl, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tl.Tools {
		schema, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		shown["tool "+tool.Name] = tool.Title + "\n" + tool.Description + "\n" + string(schema)
	}
	rl, err := cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rl.Resources {
		shown["resource "+r.URI] = r.Title + "\n" + r.Description
	}
	tpl, err := cs.ListResourceTemplates(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range tpl.ResourceTemplates {
		shown["resource template "+r.URITemplate] = r.Title + "\n" + r.Description
	}
	pl, err := cs.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pl.Prompts {
		shown["prompt "+p.Name] = p.Title + "\n" + p.Description
	}
	banned := []*regexp.Regexp{
		// The ceilings are whatever the gateway was started with; a number in a description goes stale (the volume
		// ceiling's default was -10 once) and a model would trust it over the state.
		regexp.MustCompile(`(?i)ceiling.{0,60}default [-−]\d+`),
		regexp.MustCompile(`(?i)\bcloud\b`),
		regexp.MustCompile(`192\.168\.|[/]Users[/]|(?i)\bowner's\b`),
	}
	for where, text := range shown {
		for _, re := range banned {
			if m := re.FindString(text); m != "" {
				t.Errorf("%s: %q does not belong in what a client is shown", where, m)
			}
		}
	}
}
