package main

import (
	"strings"
	"testing"
)

func TestUndoCLI(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"POST /api/undo": `{"profile":"listening room","bypassed":false,"peq":[]}`})
	if code, out, errs := runCLI(t, gw.URL, "undo"); code != 0 || !strings.Contains(out, "listening room") {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	if (*got)[0].path != "/api/undo" || (*got)[0].body != `{}` {
		t.Fatalf("sent %+v", *got)
	}
	if code, _, _ := runCLI(t, gw.URL, "undo", "twice"); code != 2 {
		t.Fatal("an argument was accepted")
	}
	// Back to an EQ that was off: say so, not "0 bands".
	off, _ := fakeGateway(t, map[string]string{"POST /api/undo": `{"profile":"lounge","bypassed":true,"peq":[],"peqOff":true}`})
	if code, out, errs := runCLI(t, off.URL, "undo"); code != 0 || !strings.Contains(out, "lounge (bypassed) with its EQ off") {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
}
