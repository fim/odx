package deploy

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The gateway is read-only unless serve --writes says otherwise (docs/DESIGN.md, "Write classes"). The installed
// agent never grants writes by itself: that is the owner's line in serve-flags.

func TestThePlistGrantsNoWrites(t *testing.T) {
	args := programArguments(t, writePlist(t), "io.odx.gateway")
	for _, a := range args {
		if strings.TrimLeft(strings.SplitN(a, "=", 2)[0], "-") == "writes" {
			t.Fatalf("the template passes %s: %q", a, args)
		}
	}
}

// writePlist puts the template where programArguments expects an installed plist (HOME/Library/LaunchAgents), with
// the log path filled in.
func writePlist(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	tpl := readFile(t, "io.odx.gateway.plist")
	tpl = strings.ReplaceAll(tpl, "__LOG__", filepath.Join(home, "Library", "Logs", "odx.log"))
	path := filepath.Join(home, "Library", "LaunchAgents", "io.odx.gateway.plist")
	write(t, path, tpl)
	return path
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// odxHome is a HOME with odx installed before: its agent, and serve-flags as given (none when empty).
func odxHome(t *testing.T, flags string) string {
	t.Helper()
	home := t.TempDir()
	write(t, filepath.Join(home, "Library", "LaunchAgents", "io.odx.gateway.plist"), readFile(t, "io.odx.gateway.plist"))
	if flags != "" {
		write(t, filepath.Join(home, "Library", "Application Support", "odx", "serve-flags"), flags)
	}
	return home
}

func TestInstallWarnsThatAGatewayWithoutWritesBecomesReadOnly(t *testing.T) {
	for _, flags := range []string{"--music-dir\n/Volumes/Music\n", "", "# --writes\n--writesx\nall\n", "--writes=\n"} {
		home := odxHome(t, flags)
		code, out, _, _ := installIn(t, home, newFakeGateway(t).srv.URL, ":")
		if code != 0 {
			t.Fatalf("serve-flags %q: exit %d\n%s", flags, code, out)
		}
		for _, want := range []string{"WARNING", "read-only", "--writes", filepath.Join(home, "Library", "Application Support", "odx", "serve-flags")} {
			if !strings.Contains(out, want) {
				t.Errorf("serve-flags %q: the output does not say %q:\n%s", flags, want, out)
			}
		}
	}
}

func TestInstallSaysNothingAboutWritesWhenServeFlagsSetThem(t *testing.T) {
	for _, flags := range []string{"--writes\nall\n", "--writes=level,tone\n", "-writes\nnone\n"} {
		home := odxHome(t, flags)
		code, out, _, _ := installIn(t, home, newFakeGateway(t).srv.URL, ":")
		if code != 0 {
			t.Fatalf("serve-flags %q: exit %d\n%s", flags, code, out)
		}
		if strings.Contains(out, "read-only") {
			t.Errorf("serve-flags %q: warned anyway:\n%s", flags, out)
		}
		args := programArguments(t, filepath.Join(home, "Library", "LaunchAgents", "io.odx.gateway.plist"), "io.odx.gateway")
		if !slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "writes") }) {
			t.Errorf("serve-flags %q: not passed on: %q", flags, args)
		}
	}
}

// A first install (no agent before) is read-only from the start: it is said, but it is not a change to warn about.
func TestAFirstInstallSaysItIsReadOnly(t *testing.T) {
	home := t.TempDir()
	code, out, _, _ := installIn(t, home, newFakeGateway(t).srv.URL, ":")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "read-only") || !strings.Contains(out, "--writes") || strings.Contains(out, "WARNING: the gateway is now read-only") {
		t.Errorf("first install output:\n%s", out)
	}
}
