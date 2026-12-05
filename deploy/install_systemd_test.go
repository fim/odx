package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The installer on Linux: a systemd user service where macOS has a launchd agent, with the same serve-flags file, the
// same guards and the same warnings. These tests run the Linux half of install.sh wherever they are run (it is told
// its system with ODX_INSTALL_OS), with go, systemctl and loginctl replaced by stand-ins. No test here has met a real
// systemd.

// execStart reads a unit's ExecStart as systemd splits it (systemd.service(5), "Command lines"): words apart at
// spaces, a word in double quotes whole, \" and \\ inside the quotes, then %% for a percent sign and $$ for a dollar.
// A word the installer left unquoted, or a lone % or $, fails the test: systemd would read those its own way.
func execStart(t *testing.T, unit string) []string {
	t.Helper()
	var line string
	for _, l := range strings.Split(readFile(t, unit), "\n") {
		if rest, ok := strings.CutPrefix(l, "ExecStart="); ok {
			if line != "" {
				t.Fatalf("%s has two ExecStart lines", unit)
			}
			line = rest
		}
	}
	if line == "" {
		t.Fatalf("%s has no ExecStart", unit)
	}
	var args []string
	for i := 0; i < len(line); {
		if line[i] == ' ' {
			i++
			continue
		}
		if line[i] != '"' {
			t.Fatalf("ExecStart has an unquoted word at %d: %s", i, line)
		}
		var b strings.Builder
		i++
		for ; i < len(line) && line[i] != '"'; i++ {
			switch c := line[i]; c {
			case '\\':
				i++
				if i >= len(line) || (line[i] != '\\' && line[i] != '"') {
					t.Fatalf("ExecStart has an escape systemd would read its own way: %s", line)
				}
				b.WriteByte(line[i])
			case '%', '$':
				i++
				if i >= len(line) || line[i] != c {
					t.Fatalf("ExecStart has a lone %c, which systemd would expand: %s", c, line)
				}
				b.WriteByte(c)
			default:
				b.WriteByte(c)
			}
		}
		if i >= len(line) {
			t.Fatalf("ExecStart has an open quote: %s", line)
		}
		i++
		args = append(args, b.String())
	}
	return args
}

func linuxInstall(t *testing.T, home, url string, extra ...string) (code int, out, calls string) {
	t.Helper()
	code, out, calls, _ = installOn(t, "Linux", home, url, ":", extra...)
	return code, out, calls
}

// The unit template starts the gateway with the listen address alone, keeps it running and starts it with the
// user's session. Writes and network players are the owner's lines in serve-flags, never the template's.
func TestTheUnitTemplate(t *testing.T) {
	tpl := readFile(t, "odx.service")
	for _, want := range []string{"\nExecStart=__EXEC__\n", "\nRestart=always\n", "\nRestartSec=5\n", "[Install]\nWantedBy=default.target\n"} {
		if !strings.Contains(tpl, want) {
			t.Errorf("odx.service lacks %q", want)
		}
	}
	var settings []string // the unit without its comments, which do speak of serve-flags' arguments
	for _, l := range strings.Split(tpl, "\n") {
		if !strings.HasPrefix(l, "#") {
			settings = append(settings, l)
		}
	}
	for _, never := range []string{"--writes", "--frontends", "User=", "/home/"} {
		if strings.Contains(strings.Join(settings, "\n"), never) {
			t.Errorf("odx.service holds %q", never)
		}
	}
}

// A first install on a clean HOME: the unit runs `odx serve --listen :7341` and nothing more, systemd is told to
// load, enable and restart it, and nothing of macOS's is made.
func TestALinuxFirstInstall(t *testing.T) {
	home := t.TempDir()
	code, out, calls := linuxInstall(t, home, newFakeGateway(t).srv.URL)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	bin := filepath.Join(home, ".local", "bin", "odx")
	unit := filepath.Join(home, ".config", "systemd", "user", "odx.service")
	if args := execStart(t, unit); !slices.Equal(args, []string{bin, "serve", "--listen", ":7341"}) {
		t.Fatalf("ExecStart %q", args)
	}
	if got, want := lines(calls), []string{"systemctl --user daemon-reload", "systemctl --user enable odx.service", "systemctl --user restart odx.service"}; !slices.Equal(got, want) {
		t.Fatalf("systemctl calls %q, want %q", got, want)
	}
	if b := readFile(t, bin); b != "built\n" {
		t.Fatalf("the installed binary: %q", b)
	}
	if entries, err := os.ReadDir(filepath.Join(home, ".local", "bin")); err != nil || len(entries) != 1 {
		t.Fatalf("~/.local/bin holds %v (%v), want the odx binary alone", entries, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "odx", "serve-flags")); !os.IsNotExist(err) {
		t.Fatalf("a first install made serve-flags (%v)", err)
	}
	if _, err := os.Stat(filepath.Join(home, "Library")); !os.IsNotExist(err) {
		t.Fatalf("the Linux install made ~/Library (%v)", err)
	}
	// It is read-only, which is said; and it runs only while its user is logged in until lingering is on, which is
	// said too, with the command.
	for _, want := range []string{"read-only", "--writes", filepath.Join(home, ".config", "odx", "serve-flags"), "journalctl --user -u odx", "loginctl enable-linger"} {
		if !strings.Contains(out, want) {
			t.Errorf("the output does not say %q:\n%s", want, out)
		}
	}
	for _, wrong := range []string{"macOS", "System Settings", "launchctl", "Library/"} {
		if strings.Contains(out, wrong) {
			t.Errorf("the output speaks of %s:\n%s", wrong, out)
		}
	}
}

// serve-flags is the owner's, in the XDG configuration directory: every argument reaches the service whole, whatever
// systemd would otherwise make of its characters, after the template's; comments and blank lines are skipped.
func TestALinuxInstallAppendsServeFlags(t *testing.T) {
	for name, config := range map[string]string{"the default": "", "XDG_CONFIG_HOME": "xdg config"} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			dir, env := filepath.Join(home, ".config"), []string{}
			if config != "" {
				dir = filepath.Join(home, config)
				env = append(env, "XDG_CONFIG_HOME="+dir)
			}
			flags := filepath.Join(dir, "odx", "serve-flags")
			tricky := []string{home + "/My Music & <more>", `a "quoted" word`, `back\slash`, "100% $HOME ${x} 'single'", "--compare-store="}
			content := "# mine\n\n--frontends\nairplay,spotify\n--music-dir\n" + strings.Join(tricky, "\n") + "\n--writes\nlevel,tone"
			write(t, flags, content) // no newline at the end: the last line counts too
			code, out, _ := linuxInstall(t, home, newFakeGateway(t).srv.URL, env...)
			if code != 0 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			want := append([]string{filepath.Join(home, ".local", "bin", "odx"), "serve", "--listen", ":7341", "--frontends", "airplay,spotify", "--music-dir"}, tricky...)
			want = append(want, "--writes", "level,tone")
			if args := execStart(t, filepath.Join(dir, "systemd", "user", "odx.service")); !slices.Equal(args, want) {
				t.Fatalf("ExecStart\n%q, want\n%q", args, want)
			}
			if b := readFile(t, flags); b != content {
				t.Fatalf("the install changed serve-flags: %q", b)
			}
			if strings.Contains(out, "read-only") {
				t.Errorf("serve-flags allows writes, and the install warned anyway:\n%s", out)
			}
		})
	}
}

// A gateway that ran before and has no --writes becomes read-only: a warning. With lingering on, nothing is said
// about it.
func TestALinuxReinstallWarnsAboutWritesAndKnowsLingering(t *testing.T) {
	home := t.TempDir()
	write(t, filepath.Join(home, ".config", "systemd", "user", "odx.service"), readFile(t, "odx.service"))
	write(t, filepath.Join(home, ".config", "odx", "serve-flags"), "# --writes\n--writesx\nall\n")
	code, out, _ := linuxInstall(t, home, newFakeGateway(t).srv.URL, "ODX_TEST_LINGER=yes")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, want := range []string{"WARNING", "is now read-only", "--writes", filepath.Join(home, ".config", "odx", "serve-flags")} {
		if !strings.Contains(out, want) {
			t.Errorf("the output does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "enable-linger") {
		t.Errorf("lingering is on, and the install asks for it:\n%s", out)
	}
}

// The guards are the same ones: a comparison started while the build ran is not restarted under, the installed
// binary stays the one that is running, and systemd is not touched.
func TestALinuxInstallChecksAgainAfterTheBuild(t *testing.T) {
	f := newFakeGateway(t)
	flag := filepath.Join(t.TempDir(), "started")
	inner := f.srv.Config.Handler
	f.srv.Config.Handler = startsAComparisonOnce(flag, inner)
	home := t.TempDir()
	code, out, calls, _ := installOn(t, "Linux", home, f.srv.URL, "touch "+flag)
	if code != 3 || !strings.Contains(out, "comparison cmp-9") {
		t.Fatalf("exit %d, want 3 for the comparison started during the build:\n%s", code, out)
	}
	if calls != "" {
		t.Fatalf("the gateway was restarted under it: %s", calls)
	}
	if left, _ := filepath.Glob(filepath.Join(home, ".local", "bin", "odx*")); len(left) != 0 {
		t.Fatalf("a refused install left %v", left)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "systemd", "user", "odx.service")); !os.IsNotExist(err) {
		t.Fatalf("a refused install wrote the unit (%v)", err)
	}
}

// The after-install check warns when the new gateway has not reached the unit, pointing at the service's journal, and
// is quiet when it has. "no route to host" on Linux is the network's, not a permission to grant.
func TestTheLinuxAfterInstallCheck(t *testing.T) {
	f := newFakeGateway(t)
	f.set("/api/state", `{"connected":false,"error":"jrpc: dial ws://unit.local:9001: dial tcp4 192.0.2.11:9001: connect: no route to host"}`)
	code, out, _ := linuxInstall(t, t.TempDir(), f.srv.URL, "ODX_INSTALL_CHECK_WAIT=0")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "has not reached the unit") || !strings.Contains(out, "journalctl --user -u odx") || strings.Contains(out, "Local Network") || strings.Contains(out, "macOS") {
		t.Errorf("not connected:\n%s", out)
	}
	// A name or a note holding the words cannot pass for the field: quotes inside a JSON string are escaped.
	f.set("/api/state", `{"connected":false,"error":"it said \"connected\":true"}`)
	if _, out, _ := linuxInstall(t, t.TempDir(), f.srv.URL, "ODX_INSTALL_CHECK_WAIT=0"); !strings.Contains(out, "has not reached the unit") {
		t.Errorf("a string that reads like the field passed for it:\n%s", out)
	}
	f.set("/api/state", `{"connected":true,"volumeDb":-30}`)
	code, out, _ = linuxInstall(t, t.TempDir(), f.srv.URL, "ODX_INSTALL_CHECK_WAIT=0")
	if code != 0 || strings.Contains(out, "has not reached") {
		t.Fatalf("connected: exit %d\n%s", code, out)
	}
}

// systemd that cannot be reached (no user session bus) ends the install with what to do, the unit left in place.
func TestALinuxInstallSaysWhenSystemdRefuses(t *testing.T) {
	home := t.TempDir()
	code, out, _ := linuxInstall(t, home, newFakeGateway(t).srv.URL, "ODX_TEST_SYSTEMCTL_FAILS=1")
	if code != 1 || !strings.Contains(out, "systemctl --user") || !strings.Contains(out, filepath.Join(home, ".config", "systemd", "user", "odx.service")) {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

// A system the installer has no service for is told so before anything is built.
func TestTheInstallerRefusesASystemItHasNoServiceFor(t *testing.T) {
	home := t.TempDir()
	code, out, calls, _ := installOn(t, "FreeBSD", home, newFakeGateway(t).srv.URL, "touch "+filepath.Join(home, "built"))
	if code != 2 || !strings.Contains(out, "FreeBSD") || !strings.Contains(out, "odx serve") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(home, "built")); err == nil || calls != "" {
		t.Fatalf("it built or restarted something (%q)", calls)
	}
}

// toolsWithout is a directory holding the programs the installer runs, linked from where this machine has them,
// except the one named: a PATH for a machine that lacks it.
func toolsWithout(t *testing.T, missing string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"sh", "dirname", "uname", "mktemp", "cat", "rm", "sed", "grep", "mkdir", "mv", "cp", "id", "sleep", "hostname", "cut", "tail", "curl"} {
		if name == missing {
			continue
		}
		path, err := exec.LookPath(name)
		if err != nil {
			continue // not every system has every one (hostname), and the installer allows for those
		}
		if err := os.Symlink(path, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, missing)); err == nil {
		t.Fatalf("%s is in the directory that was to lack it", missing)
	}
	return dir
}

// curl is how the installer asks the running gateway whether a restart would cut something off. A machine without
// it (a minimal Linux image) is told that curl is missing, and nothing is built or installed: not that a gateway
// "holds its port but did not answer", which is how the shell's "command not found" used to be read.
func TestTheInstallerSaysWhenCurlIsMissing(t *testing.T) {
	tools := toolsWithout(t, "curl")
	home := t.TempDir()
	// Nothing listens at the address: a first install.
	code, out, calls := linuxInstall(t, home, "http://127.0.0.1:1", "ODX_TEST_PATH="+tools)
	if code != 2 || !strings.Contains(out, "curl") || !strings.Contains(out, "not installed") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, wrong := range []string{"holds its port", "ODX_FORCE_INSTALL=1.", "exit 127"} {
		if strings.Contains(out, wrong) {
			t.Errorf("the refusal says %q:\n%s", wrong, out)
		}
	}
	if calls != "" {
		t.Fatalf("systemctl was run: %s", calls)
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "bin", "odx")); !os.IsNotExist(err) {
		t.Fatalf("a binary was installed (%v)", err)
	}
	// --check alone says the same.
	code, out = check(t, "http://127.0.0.1:1", "PATH="+tools, "ODX_INSTALL_OS=Linux")
	if code != 2 || !strings.Contains(out, "curl") || strings.Contains(out, "can be restarted") {
		t.Fatalf("--check: exit %d\n%s", code, out)
	}
	// With the checks skipped and no check after the install, curl is not used and not asked for.
	code, out, calls = linuxInstall(t, home, "http://127.0.0.1:1", "ODX_TEST_PATH="+tools, "ODX_FORCE_INSTALL=1")
	if code != 0 || !strings.Contains(calls, "restart odx.service") {
		t.Fatalf("forced: exit %d\n%s\n%s", code, out, calls)
	}
}
