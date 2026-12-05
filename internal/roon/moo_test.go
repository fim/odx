package roon

import (
	"strings"
	"testing"
)

func TestAMessageIsFramedAsMooJSWritesIt(t *testing.T) {
	got := string(encode("REQUEST", "com.roonlabs.registry:1/info", 0, "", nil))
	if got != "MOO/1 REQUEST com.roonlabs.registry:1/info\nRequest-Id: 0\n\n" {
		t.Fatalf("no body: %q", got)
	}
	got = string(encode("COMPLETE", "Success", 7, "application/json", []byte(`{"a":1}`)))
	if got != "MOO/1 COMPLETE Success\nRequest-Id: 7\nContent-Length: 7\nContent-Type: application/json\n\n{\"a\":1}" {
		t.Fatalf("json body: %q", got)
	}
}

func TestParseReadsRequestsResponsesAndBinaryBodies(t *testing.T) {
	m, err := parse([]byte("MOO/1 REQUEST com.roonlabs.ping:1/ping\nRequest-Id: 12\nLogging: quiet\n\n"))
	if err != nil || m.verb != "REQUEST" || m.service != "com.roonlabs.ping:1" || m.name != "ping" || m.id != 12 || m.body != nil {
		t.Fatalf("request: %+v %v", m, err)
	}
	img := []byte{0xff, 0xd8, 0xff, 0x00, '\n', '\n'}
	raw := append([]byte("MOO/1 COMPLETE Success\nRequest-Id: 3\nContent-Type: image/jpeg\nContent-Length: 6\n\n"), img...)
	m, err = parse(raw)
	if err != nil || m.verb != "COMPLETE" || m.name != "Success" || m.id != 3 || m.contentType != "image/jpeg" || string(m.body) != string(img) {
		t.Fatalf("binary: %+v %v", m, err)
	}
}

func TestParseRefusesWhatMooJSRefuses(t *testing.T) {
	for _, bad := range []string{
		"",
		"HTTP/1.1 200 OK\nRequest-Id: 1\n\n",
		"MOO/1 COMPLETE Success\n\n", // no Request-Id
		"MOO/1 COMPLETE Success\nRequest-Id: 1\nContent-Length: 4\n\nabcd",        // length without type
		"MOO/1 COMPLETE Success\nRequest-Id: 1\nContent-Type: text/plain\n\nabcd", // type without length
		"MOO/1 COMPLETE Success\nRequest-Id: 1\n\nextra",                          // data without length
		"MOO/1 COMPLETE Success\nRequest-Id: 1\nContent-Length: 9\nContent-Type: application/json\n\n{}",
		"MOO/1 REQUEST noslash\nRequest-Id: 1\n\n",
		"MOO/1 COMPLETE Success\nRequest-Id: 1",
		"MOO/1 COMPLETE Success\nRequest-Id: x\n\n",
	} {
		if m, err := parse([]byte(bad)); err == nil {
			t.Errorf("%q parsed: %+v", bad, m)
		}
	}
}

func TestATextFrameParsesTheSame(t *testing.T) {
	m, err := parse([]byte(strings.ReplaceAll("MOO/1 CONTINUE Changed|Request-Id: 2|Content-Length: 2|Content-Type: application/json||{}", "|", "\n")))
	if err != nil || m.name != "Changed" || string(m.body) != "{}" {
		t.Fatalf("%+v %v", m, err)
	}
}
