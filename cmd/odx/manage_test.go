package main

import (
	"strings"
	"testing"
)

func TestMeasureRenameArchiveAndGroupRenameCLI(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{
		"PATCH /api/measure/m1":                `{"id":"m1","name":"seat left (micstand)"}`,
		"POST /api/measure-groups/seat/rename": `{"name":"seat 9 Nov","left":["a"],"right":[],"missing":[]}`,
	})
	for _, c := range []struct {
		args       []string
		out        string
		method     string
		path, body string
	}{
		{[]string{"measure", "rename", "m1", "seat", "left", "(micstand)"}, "renamed m1: seat left (micstand)", "PATCH", "/api/measure/m1", `{"name":"seat left (micstand)"}`},
		{[]string{"measure", "archive", "m1"}, "archived m1", "PATCH", "/api/measure/m1", `{"archived":true}`},
		{[]string{"measure", "unarchive", "m1"}, "restored m1", "PATCH", "/api/measure/m1", `{"archived":false}`},
		{[]string{"measure", "group", "rename", "seat", "seat 9 Nov"}, "renamed group seat to seat 9 Nov", "POST", "/api/measure-groups/seat/rename", `{"to":"seat 9 Nov"}`},
	} {
		code, out, errs := runCLI(t, gw.URL, c.args...)
		if code != 0 || !strings.Contains(out, c.out) {
			t.Fatalf("%v: %d %q %q", c.args, code, out, errs)
		}
		last := (*got)[len(*got)-1]
		if last.method != c.method || last.path != c.path || strings.TrimSpace(last.body) != c.body {
			t.Fatalf("%v: request %+v", c.args, last)
		}
	}
	for _, args := range [][]string{
		{"measure", "rename", "m1"},
		{"measure", "archive"},
		{"measure", "group", "rename", "seat"},
	} {
		if code, _, _ := runCLI(t, gw.URL, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2 (usage)", args, code)
		}
	}
}
