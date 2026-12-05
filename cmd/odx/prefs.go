package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/fim/odx/internal/prefs"
	"github.com/fim/odx/internal/unit"
)

// Favourites, notes and input names, kept by the gateway (GET /api/prefs; docs/DESIGN.md).

// defaultPrefsPath sits beside eq-sets.json, never inside the measurements directory.
func defaultPrefsPath() string {
	return filepath.Join(filepath.Dir(defaultDataDir()), "prefs.json")
}

// kindWord is how the CLI names a kind.
func kindWord(k prefs.Kind) string {
	if k == prefs.EQSet {
		return "eq"
	}
	return string(k)
}

func (c *cli) prefsData() (*prefs.Data, json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.request("GET", "/api/prefs", nil, &raw); err != nil {
		return nil, nil, err
	}
	var d prefs.Data
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, nil, err
	}
	return &d, raw, nil
}

// fav [ls] | fav add|rm profile|eq NAME
func (c *cli) fav(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		if len(args) > 1 {
			return errUsage
		}
		d, raw, err := c.prefsData()
		if err != nil {
			return err
		}
		if c.json {
			c.printRaw(raw)
			return nil
		}
		tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		n := 0
		for _, k := range prefs.FavouriteKinds {
			for _, name := range d.Favourites[k] {
				fmt.Fprintf(tw, "%s\t%s\n", kindWord(k), name)
				n++
			}
		}
		if n == 0 {
			fmt.Fprintln(tw, "no favourites (odx fav add profile|eq NAME)")
		}
		return tw.Flush()
	}
	if len(args) < 3 || (args[0] != "add" && args[0] != "rm") {
		return fmt.Errorf("%w: fav add|rm profile|eq NAME", errUsage)
	}
	k, err := prefs.ParseKind(args[1])
	if err != nil || !slices.Contains(prefs.FavouriteKinds, k) {
		return fmt.Errorf("%w: only profiles and EQ sets (eq) can be favourites", errUsage)
	}
	name := strings.Join(args[2:], " ")
	return c.request("PUT", "/api/prefs/favourite", map[string]any{"kind": k, "name": name, "on": args[0] == "add"}, nil)
}

// note ls [KIND NAME] | note add KIND NAME TEXT… [--author A] | note edit ID TEXT… | note rm ID | note orphans …
func (c *cli) note(args []string) error {
	if len(args) == 0 {
		args = []string{"ls"}
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "ls", "list":
		if len(rest) != 0 && len(rest) != 2 {
			return fmt.Errorf("%w: note ls [KIND NAME]", errUsage)
		}
		var only *prefs.Ref
		if len(rest) == 2 {
			k, err := prefs.ParseKind(rest[0])
			if err != nil {
				return fmt.Errorf("%w: %v", errUsage, err)
			}
			only = &prefs.Ref{Kind: k, Name: rest[1]}
		}
		return c.noteList(only)
	case "add":
		author := os.Getenv("ODX_AUTHOR")
		var words []string
		for i := 0; i < len(rest); i++ {
			if rest[i] == "--author" && i+1 < len(rest) {
				author = rest[i+1]
				i++
				continue
			}
			words = append(words, rest[i])
		}
		if len(words) < 3 {
			return fmt.Errorf("%w: note add KIND NAME TEXT (quote a NAME with spaces)", errUsage)
		}
		k, err := prefs.ParseKind(words[0])
		if err != nil {
			return fmt.Errorf("%w: %v", errUsage, err)
		}
		body := map[string]any{"kind": k, "name": words[1], "text": strings.Join(words[2:], " ")}
		if author != "" {
			body["author"] = author
		}
		var n struct{ ID string }
		if err := c.request("POST", "/api/prefs/notes", body, &n); err != nil {
			return err
		}
		fmt.Fprintln(c.out, "noted:", n.ID)
		return nil
	case "edit":
		if len(rest) < 2 {
			return fmt.Errorf("%w: note edit ID TEXT", errUsage)
		}
		return c.request("PUT", "/api/prefs/notes/"+url.PathEscape(rest[0]), map[string]string{"text": strings.Join(rest[1:], " ")}, nil)
	case "rm", "delete":
		if len(rest) != 1 {
			return fmt.Errorf("%w: note rm ID", errUsage)
		}
		return c.request("DELETE", "/api/prefs/notes/"+url.PathEscape(rest[0]), nil, nil)
	case "orphans":
		return c.orphans(rest)
	}
	return errUsage
}

func (c *cli) noteList(only *prefs.Ref) error {
	d, raw, err := c.prefsData()
	if err != nil {
		return err
	}
	if c.json {
		c.printRaw(raw)
		return nil
	}
	n := 0
	for _, k := range prefs.Kinds {
		names := make([]string, 0, len(d.Notes[k]))
		for name := range d.Notes[k] {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if only != nil && (only.Kind != k || only.Name != name) {
				continue
			}
			fmt.Fprintf(c.out, "%s %s\n", kindWord(k), name)
			printNotes(c, d.Notes[k][name])
			n++
		}
	}
	if n == 0 {
		fmt.Fprintln(c.out, "no notes (odx note add KIND NAME TEXT)")
	}
	return nil
}

func printNotes(c *cli, notes []prefs.Note) {
	for _, nt := range notes {
		extra := ""
		if nt.Author != "" {
			extra += "  (" + nt.Author + ")"
		}
		if nt.Edited != nil {
			extra += "  (edited)"
		}
		fmt.Fprintf(c.out, "  %s  %s%s  [%s]\n", nt.At.Local().Format("2006-01-02 15:04"), strings.ReplaceAll(nt.Text, "\n", "\n    "), extra, nt.ID)
	}
}

// note orphans [clear [ID] | restore ID [NAME]]
func (c *cli) orphans(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		d, raw, err := c.prefsData()
		if err != nil {
			return err
		}
		if c.json {
			c.printRaw(raw)
			return nil
		}
		if len(d.Orphans) == 0 {
			fmt.Fprintln(c.out, "no orphaned notes")
		}
		for _, o := range d.Orphans {
			fav := ""
			if o.Favourite {
				fav = ", was a favourite"
			}
			fmt.Fprintf(c.out, "%s  %s %s  (%s, %s%s)\n", o.ID, kindWord(o.Kind), o.Name, o.Reason, o.Removed.Local().Format(time.DateTime), fav)
			printNotes(c, o.Notes)
		}
		return nil
	}
	switch args[0] {
	case "clear":
		switch len(args) {
		case 1:
			return c.request("DELETE", "/api/prefs/orphans", nil, nil)
		case 2:
			return c.request("DELETE", "/api/prefs/orphans/"+url.PathEscape(args[1]), nil, nil)
		}
	case "restore":
		if len(args) >= 2 {
			body := map[string]string{}
			if len(args) > 2 {
				body["name"] = strings.Join(args[2:], " ")
			}
			return c.request("POST", "/api/prefs/orphans/"+url.PathEscape(args[1])+"/restore", body, nil)
		}
	}
	return fmt.Errorf("%w: note orphans [clear [ID] | restore ID [NAME]]", errUsage)
}

// sourceRename sets or clears an input's local name: source rename SOURCE LABEL | SOURCE --reset.
func (c *cli) sourceRename(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("%w: source rename SOURCE NAME | source rename SOURCE --reset", errUsage)
	}
	body := map[string]any{"source": args[0], "label": nil}
	if !(len(args) == 2 && args[1] == "--reset") {
		body["label"] = strings.Join(args[1:], " ")
	}
	return c.request("PUT", "/api/prefs/source-label", body, nil)
}

// shownSource is how status names the input: its name and, when that is not our default, the canonical one too.
func shownSource(src unit.Source, labels map[unit.Source]unit.SourceLabel) string {
	l, ok := labels[src]
	if !ok || l.Origin == unit.LabelDefault || l.Label == "" {
		return string(src)
	}
	return fmt.Sprintf("%s (%s)", l.Label, src)
}
