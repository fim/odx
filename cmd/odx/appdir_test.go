package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Where odx keeps what it stores. On macOS that is ~/Library/Application Support/odx (what os.UserConfigDir names
// there), and stays so. On Linux the measurements, EQ sets, comparisons and certificates are data, which the XDG Base
// Directory Specification puts under $XDG_DATA_HOME, or ~/.local/share without one; a relative $XDG_DATA_HOME is
// invalid there and ignored.
func TestAppDirIsTheSystemsOwnPlaceForData(t *testing.T) {
	home := func() (string, error) { return "/home/alex", nil }
	mac := func() (string, error) { return "/Users/alex/Library/Application Support", nil }
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	for _, c := range []struct {
		name, goos string
		env        map[string]string
		config     func() (string, error)
		home       func() (string, error)
		want       string
	}{
		{"macOS", "darwin", nil, mac, home, "/Users/alex/Library/Application Support/odx"},
		{"macOS takes no notice of XDG", "darwin", map[string]string{"XDG_DATA_HOME": "/data"}, mac, home, "/Users/alex/Library/Application Support/odx"},
		{"Linux", "linux", nil, mac, home, "/home/alex/.local/share/odx"},
		{"Linux with XDG_DATA_HOME", "linux", map[string]string{"XDG_DATA_HOME": "/srv/data"}, mac, home, "/srv/data/odx"},
		{"Linux with a relative XDG_DATA_HOME", "linux", map[string]string{"XDG_DATA_HOME": "data"}, mac, home, "/home/alex/.local/share/odx"},
		{"Linux takes no notice of XDG_CONFIG_HOME", "linux", map[string]string{"XDG_CONFIG_HOME": "/etc/alex"}, mac, home, "/home/alex/.local/share/odx"},
		{"Linux without a home", "linux", nil, mac, func() (string, error) { return "", errors.New("no home") }, "odx-data"},
		{"macOS without a home", "darwin", nil, func() (string, error) { return "", errors.New("no home") }, home, "odx-data"},
	} {
		if got := appDirFor(c.goos, env(c.env), c.config, c.home); got != filepath.FromSlash(c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// On Linux the comparison store is plain JSON, kept from other users by its mode and its directory's. The other
// stores make that directory first, open to all to read: the gateway closes it when it starts. macOS, where the
// store is sealed and the directory is the system's to keep, is left as it is.
func TestTheAppDirIsTheUsersAloneOnLinux(t *testing.T) {
	mode := func(dir string) os.FileMode {
		st, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		return st.Mode().Perm()
	}
	// One that is there already, as an earlier start left it.
	dir := filepath.Join(t.TempDir(), "odx")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := closeAppDir("linux", dir); err != nil || mode(dir) != 0o700 {
		t.Fatalf("an open directory: %v, mode %o", err, mode(dir))
	}
	// One that is not there yet is made closed, and its parents as anyone's.
	fresh := filepath.Join(t.TempDir(), "share", "odx")
	if err := closeAppDir("linux", fresh); err != nil || mode(fresh) != 0o700 {
		t.Fatalf("a new directory: %v", err)
	}
	// macOS: nothing is made and nothing changed.
	mac := filepath.Join(t.TempDir(), "odx")
	if err := os.MkdirAll(mac, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(mac, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := closeAppDir("darwin", mac); err != nil || mode(mac) != 0o755 {
		t.Fatalf("macOS: %v, mode %o", err, mode(mac))
	}
	missing := filepath.Join(t.TempDir(), "odx")
	if err := closeAppDir("darwin", missing); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("macOS made the directory (%v)", err)
	}
	// A directory that cannot be closed is said, not passed over.
	if err := closeAppDir("linux", filepath.Join(string(filepath.Separator), "proc", "odx-no-such", "odx")); err == nil && os.Getuid() != 0 {
		t.Fatal("a directory that cannot be made was not reported")
	}
}
