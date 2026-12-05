package mcpserver

import "testing"

// Every write tool has a class, or "" when it writes only the gateway's own files; the table names only real tools.
func TestEveryWriteToolHasAClass(t *testing.T) {
	names := map[string]bool{}
	for _, td := range registry() {
		names[td.name] = true
		_, listed := toolClasses[td.name]
		switch {
		case td.read && listed:
			t.Errorf("%s reads only, yet has a class", td.name)
		case !td.read && !listed:
			t.Errorf("%s: a write tool without an entry in toolClasses", td.name)
		}
	}
	for name := range toolClasses {
		if !names[name] {
			t.Errorf("toolClasses names %s, which is not a tool", name)
		}
	}
}
