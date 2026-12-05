package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// THIRD_PARTY_NOTICES must name every module go.mod requires, at the version required: the binary carries their
// code, and their licences ask for the notice to travel with it. A dependency added or bumped without the notices
// fails here.
func TestThirdPartyNoticesCoverGoMod(t *testing.T) {
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	notices, err := os.ReadFile("../../THIRD_PARTY_NOTICES")
	if err != nil {
		t.Fatal(err)
	}
	reqs := regexp.MustCompile(`(?m)^\s*(?:require\s+)?([a-z0-9][\w./-]*\.[\w./-]+)\s+(v[\w.+-]+)`).FindAllStringSubmatch(string(mod), -1)
	if len(reqs) == 0 {
		t.Fatal("no requirement read from go.mod")
	}
	for _, r := range reqs {
		if want := r[1] + " " + r[2]; !strings.Contains(string(notices), want) {
			t.Errorf("THIRD_PARTY_NOTICES does not name %s", want)
		}
	}
	for _, font := range []string{"Inter", "JetBrains Mono"} {
		if !strings.Contains(string(notices), font) {
			t.Errorf("THIRD_PARTY_NOTICES does not name the bundled font %s", font)
		}
	}
}
