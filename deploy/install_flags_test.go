package deploy

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// programArguments reads a plist's ProgramArguments (and checks its label) with plutil.
func programArguments(t *testing.T, path, label string) []string {
	t.Helper()
	needsMac(t)
	out, err := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-", path).Output()
	if err != nil {
		t.Fatalf("plutil %s: %v", path, err)
	}
	var p struct {
		Label             string
		ProgramArguments  []string
		StandardOutPath   string
		StandardErrorPath string
	}
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatal(err)
	}
	if p.Label != label {
		t.Fatalf("label %q, want %q", p.Label, label)
	}
	home := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	if want := filepath.Join(home, "Library", "Logs", "odx.log"); p.StandardOutPath != want || p.StandardErrorPath != want {
		t.Fatalf("log %q %q, want %q", p.StandardOutPath, p.StandardErrorPath, want)
	}
	return p.ProgramArguments
}

func lines(s string) []string { return strings.Split(strings.TrimSpace(s), "\n") }

func mustOutput(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// The installed agent runs `odx serve --listen :7341` and nothing more: no network player is advertised on the LAN
// (serve --frontends defaults to off), no ceiling is raised and no host is named. Each of those is the owner's line
// in serve-flags.
func TestThePlistPassesOnlyTheListenAddress(t *testing.T) {
	args := programArguments(t, writePlist(t), "io.odx.gateway")
	if want := []string{"__BIN__", "serve", "--listen", ":7341"}; !slices.Equal(args, want) {
		t.Fatalf("the template's ProgramArguments are %q, want %q", args, want)
	}
}

// A first install on a clean HOME installs the agent with the template's arguments alone, boots out only its own
// label, and makes no serve-flags.
func TestAFirstInstallAdvertisesNoPlayer(t *testing.T) {
	home := t.TempDir()
	code, out, calls, _ := installIn(t, home, newFakeGateway(t).srv.URL, ":")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	bin := filepath.Join(home, ".local", "bin", "odx")
	plist := filepath.Join(home, "Library", "LaunchAgents", "io.odx.gateway.plist")
	if args := programArguments(t, plist, "io.odx.gateway"); !slices.Equal(args, []string{bin, "serve", "--listen", ":7341"}) {
		t.Fatalf("ProgramArguments %q", args)
	}
	uid := strings.TrimSpace(mustOutput(t, "id", "-u"))
	if got, want := lines(calls), []string{"bootout gui/" + uid + "/io.odx.gateway", "bootstrap gui/" + uid + " " + plist}; !slices.Equal(got, want) {
		t.Fatalf("launchctl calls %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(home, "Library", "Application Support", "odx", "serve-flags")); !os.IsNotExist(err) {
		t.Fatalf("a first install made serve-flags (%v)", err)
	}
	if entries, err := os.ReadDir(filepath.Join(home, ".local", "bin")); err != nil || len(entries) != 1 {
		t.Fatalf("~/.local/bin holds %v (%v), want the odx binary alone", entries, err)
	}
}

// serve-flags is the owner's: arguments with spaces and XML's special characters reach the plist whole, after the
// template's, and comments and blank lines are skipped. That is how the front ends are opted into.
func TestInstallAppendsServeFlags(t *testing.T) {
	home := t.TempDir()
	flags := filepath.Join(home, "Library", "Application Support", "odx", "serve-flags")
	content := "# mine\n\n--frontends\nairplay,spotify\n--music-dir\n" + home + "/My Music & <more>\n"
	write(t, flags, content)
	code, out, _, _ := installIn(t, home, newFakeGateway(t).srv.URL, ":")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	bin := filepath.Join(home, ".local", "bin", "odx")
	want := []string{bin, "serve", "--listen", ":7341", "--frontends", "airplay,spotify", "--music-dir", home + "/My Music & <more>"}
	if args := programArguments(t, filepath.Join(home, "Library", "LaunchAgents", "io.odx.gateway.plist"), "io.odx.gateway"); !slices.Equal(args, want) {
		t.Fatalf("ProgramArguments %q, want %q", args, want)
	}
	if b := readFile(t, flags); b != content {
		t.Fatalf("the install changed serve-flags: %q", b)
	}
}
