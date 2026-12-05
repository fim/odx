package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestMain points HOME at a temporary directory and clears the ODX_ variables, so that no test reads the environment
// of the machine it runs on, or reaches its real data directory (~/Library/Application Support/odx): the installed
// gateway's files are never a test's.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "odx-cmd-test-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	os.Unsetenv("XDG_CONFIG_HOME")
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "ODX_") {
			os.Unsetenv(k)
		}
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func TestTestsDoNotReachTheRealHome(t *testing.T) {
	cfg, err := os.UserConfigDir()
	if err != nil || !strings.HasPrefix(cfg, os.Getenv("HOME")) || !strings.Contains(cfg, "odx-cmd-test-home-") {
		t.Fatalf("UserConfigDir = %q (%v): not the test's temporary home", cfg, err)
	}
}
