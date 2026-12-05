package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/secret"
	"github.com/fim/odx/internal/sweep"
	"github.com/fim/odx/internal/wavio"
)

const stateJSON = `{"connected":true,"maxVolumeDb":-10,"sources":["streaming","rca","optical2","xlr","usb","coax","phono","optical1","aes"],
"profile":"tweeter_protected_allpass","bypassed":false,
"profiles":[{"name":"headphones","hasBypass":false,"builtIn":true},{"name":"listening room","hasBypass":true,"builtIn":false},{"name":"tweeter_protected_allpass","hasBypass":false,"builtIn":true}],
"delays":[0,48,0,0,0,0,0,0],"peq":[{"Fc":120,"dB":-3,"Q":2}],"volumeDb":-32.5,"muted":false,"source":"optical1",
"trims":[{"db":0,"muted":false,"inverted":false},{"db":-1.5,"muted":true,"inverted":false},{"db":0,"muted":false,"inverted":true},{"db":0,"muted":false,"inverted":false},{"db":0,"muted":false,"inverted":false},{"db":0,"muted":false,"inverted":false},{"db":0,"muted":false,"inverted":false},{"db":0,"muted":false,"inverted":false}]}`

type recorded struct{ method, path, body, contentType, query string }

func fakeGateway(t *testing.T, reply map[string]string) (*httptest.Server, *[]recorded) {
	t.Helper()
	var got []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, recorded{r.Method, r.URL.Path, string(b), r.Header.Get("Content-Type"), r.URL.RawQuery})
		key := r.Method + " " + r.URL.Path
		if body, ok := reply[key]; ok {
			code := 200
			if strings.HasPrefix(body, "!") {
				code, body = 422, body[1:]
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			io.WriteString(w, body)
			return
		}
		if key == "GET /api/state" {
			io.WriteString(w, stateJSON)
			return
		}
		w.WriteHeader(200)
		io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func runCLI(t *testing.T, gw string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(append([]string{"--gateway", gw}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

func TestStatusHuman(t *testing.T) {
	gw, _ := fakeGateway(t, nil)
	code, out, errs := runCLI(t, gw.URL, "status")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	for _, want := range []string{"-32.5 dB", "optical1", "tweeter_protected_allpass", "connected"} {
		if !strings.Contains(out, want) {
			t.Errorf("status output lacks %q:\n%s", want, out)
		}
	}
}

func TestStatusJSON(t *testing.T) {
	gw, _ := fakeGateway(t, nil)
	_, out, _ := runCLI(t, gw.URL, "--json", "status")
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil || m["volumeDb"] != -32.5 {
		t.Fatalf("json output = %q (%v)", out, err)
	}
}

func TestVolumeForms(t *testing.T) {
	cases := map[string]string{
		"-30":   `{"db":-30}`,
		"-30dB": `{"db":-30}`,
		"+2":    `{"delta":2}`,
		"up":    `{"delta":1}`,
		"down":  `{"delta":-1}`,
	}
	for arg, want := range cases {
		gw, got := fakeGateway(t, map[string]string{"POST /api/volume": `{"volumeDb":-30}`})
		if code, _, errs := runCLI(t, gw.URL, "vol", arg); code != 0 {
			t.Fatalf("vol %s: exit %d %s", arg, code, errs)
		}
		if len(*got) != 1 || (*got)[0].body != want {
			t.Errorf("vol %s sent %+v, want %s", arg, *got, want)
		}
	}
	gw, got := fakeGateway(t, map[string]string{"POST /api/volume": `{"volumeDb":-27}`})
	runCLI(t, gw.URL, "vol", "up", "3")
	if (*got)[0].body != `{"delta":3}` {
		t.Errorf("vol up 3 sent %s", (*got)[0].body)
	}
	gw, _ = fakeGateway(t, nil)
	if _, out, _ := runCLI(t, gw.URL, "vol"); !strings.Contains(out, "-32.5") {
		t.Errorf("vol with no args printed %q", out)
	}
	gw, _ = fakeGateway(t, nil)
	if code, _, _ := runCLI(t, gw.URL, "vol", "loud"); code == 0 {
		t.Error("vol loud accepted")
	}
}

func TestGatewayErrorIsShownAndExitsNonZero(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"POST /api/volume": `!{"error":"unit: volume above the configured ceiling: -5.0 dB > -10.0 dB"}`})
	code, _, errs := runCLI(t, gw.URL, "vol", "-5")
	if code == 0 || !strings.Contains(errs, "ceiling") {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
}

func TestMuteSourceProfile(t *testing.T) {
	gw, got := fakeGateway(t, nil)
	steps := [][]string{
		{"mute"}, {"mute", "on"}, {"mute", "off"},
		{"source", "aes"},
		{"profile", "use", "listening room"}, {"profile", "use", "listening room", "--bypass"},
		{"profile", "rename", "listening room", "lounge"}, {"profile", "dup", "lounge"}, {"profile", "rm", "lounge"},
		{"trim", "2", "-1.5"}, {"trim", "2", "mute"}, {"trim", "3", "invert"},
		{"delay", "1", "96"},
		{"stream", "pause"},
	}
	for _, s := range steps {
		if code, _, errs := runCLI(t, gw.URL, s...); code != 0 {
			t.Fatalf("%v: exit %d %s", s, code, errs)
		}
	}
	want := []string{
		`POST /api/mute {"toggle":true}`, `POST /api/mute {"muted":true}`, `POST /api/mute {"muted":false}`,
		`POST /api/source {"source":"aes"}`,
		`POST /api/profile {"bypass":false,"name":"listening room"}`, `POST /api/profile {"bypass":true,"name":"listening room"}`,
		`POST /api/profile/rename {"from":"listening room","to":"lounge"}`, `POST /api/profile/duplicate {"name":"lounge"}`,
		`POST /api/profile/delete {"name":"lounge"}`,
		`POST /api/trim {"channel":2,"db":-1.5}`, `POST /api/trim {"channel":2,"muted":true}`, `POST /api/trim {"channel":3,"inverted":true}`,
		`POST /api/delay {"channel":1,"samples":96}`,
		`POST /api/stream/pause {}`,
	}
	var sent []string
	for _, r := range *got {
		sent = append(sent, r.method+" "+r.path+" "+r.body)
	}
	if strings.Join(sent, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sent:\n%s\nwant:\n%s", strings.Join(sent, "\n"), strings.Join(want, "\n"))
	}
}

func TestListings(t *testing.T) {
	gw, _ := fakeGateway(t, nil)
	_, out, _ := runCLI(t, gw.URL, "profile")
	if !strings.Contains(out, "* tweeter_protected_allpass") || !strings.Contains(out, "listening room") {
		t.Errorf("profile list:\n%s", out)
	}
	_, out, _ = runCLI(t, gw.URL, "source")
	if !strings.Contains(out, "* optical1") || !strings.Contains(out, "aes") {
		t.Errorf("source list:\n%s", out)
	}
	_, out, _ = runCLI(t, gw.URL, "trim")
	if !strings.Contains(out, "-1.5 dB") || !strings.Contains(out, "muted") || !strings.Contains(out, "inverted") {
		t.Errorf("trim list:\n%s", out)
	}
	_, out, _ = runCLI(t, gw.URL, "delay")
	if !strings.Contains(out, "48") || !strings.Contains(out, "1.000 ms") {
		t.Errorf("delay list:\n%s", out)
	}
	_, out, _ = runCLI(t, gw.URL, "peq")
	if !strings.Contains(out, "120") {
		t.Errorf("peq list:\n%s", out)
	}
}

func TestPEQEdits(t *testing.T) {
	gw, got := fakeGateway(t, nil)
	runCLI(t, gw.URL, "peq", "add", "1000", "2", "1.4", "L")
	runCLI(t, gw.URL, "peq", "rm", "1")
	runCLI(t, gw.URL, "peq", "clear")
	var puts []string
	for _, r := range *got {
		if r.method == "PUT" {
			puts = append(puts, r.body)
		}
	}
	want := []string{
		`{"bands":[{"Fc":120,"dB":-3,"Q":2},{"Fc":1000,"dB":2,"Q":1.4,"channel":"L"}]}`,
		`{"bands":[]}`,
		`{"bands":[]}`,
	}
	if strings.Join(puts, "\n") != strings.Join(want, "\n") {
		t.Fatalf("puts:\n%s", strings.Join(puts, "\n"))
	}
}

func TestUsage(t *testing.T) {
	gw, _ := fakeGateway(t, nil)
	if code, _, errs := runCLI(t, gw.URL, "frobnicate"); code != 2 || !strings.Contains(errs, "usage") {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
}

func TestServeRejectsUnsafeCeiling(t *testing.T) {
	for _, v := range []string{"nan", "NaN", "3", "-200"} {
		var out, errb bytes.Buffer
		if code := run(append([]string{"serve", "--max-volume", v}, offline...), &out, &errb); code != 2 {
			t.Errorf("--max-volume %s: exit %d, stderr %q", v, code, errb.String())
		}
	}
}

func TestEveryWriteIsJSON(t *testing.T) {
	gw, got := fakeGateway(t, nil)
	for _, args := range [][]string{{"stream", "play"}, {"mute"}, {"vol", "up"}} {
		runCLI(t, gw.URL, args...)
	}
	for _, r := range *got {
		if r.method != "GET" && r.contentType != "application/json" {
			t.Errorf("%s %s sent Content-Type %q; the gateway refuses non-JSON writes", r.method, r.path, r.contentType)
		}
	}
}

func TestStreamEmptyStateIsReadable(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"GET /api/stream": `{"status":"","title":"","artist":""}`})
	_, out, _ := runCLI(t, gw.URL, "stream")
	if strings.TrimSpace(out) != "nothing playing" {
		t.Fatalf("stream output %q", out)
	}
}

func TestPEQImportSendsTheREWFile(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/left.txt"
	text := "Filter  1: ON  PK  Fc 41.5 Hz  Gain -9.2 dB  Q 5\n"
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	gw, got := fakeGateway(t, map[string]string{"POST /api/peq/import": `{"imported":1,"bands":[]}`})
	if code, out, errs := runCLI(t, gw.URL, "peq", "import", path, "L"); code != 0 || !strings.Contains(out, "1 band") {
		t.Fatalf("exit %d out %q err %q", code, out, errs)
	}
	last := (*got)[len(*got)-1]
	var body map[string]any
	_ = json.Unmarshal([]byte(last.body), &body)
	if last.path != "/api/peq/import" || body["text"] != text || body["channel"] != "L" || body["append"] != false {
		t.Fatalf("sent %s %s", last.path, last.body)
	}
	runCLI(t, gw.URL, "peq", "import", path, "--append")
	last = (*got)[len(*got)-1]
	_ = json.Unmarshal([]byte(last.body), &body)
	if body["channel"] != "" || body["append"] != true {
		t.Fatalf("append sent %s", last.body)
	}
	if code, _, _ := runCLI(t, gw.URL, "peq", "import", dir+"/missing.txt"); code == 0 {
		t.Fatal("missing file accepted")
	}
}

func TestProfileExportWritesAFile(t *testing.T) {
	dir := t.TempDir()
	gw, got := fakeGateway(t, map[string]string{"GET /api/profile/export": `{"profileName":"listening room","exportType":"deqx-profile"}`})
	path := dir + "/out.json"
	if code, out, errs := runCLI(t, gw.URL, "profile", "export", "listening room", path); code != 0 || !strings.Contains(out, path) {
		t.Fatalf("exit %d out %q err %q", code, out, errs)
	}
	b, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), `"exportType": "deqx-profile"`) {
		t.Fatalf("file = %q (%v)", b, err)
	}
	if last := (*got)[len(*got)-1]; last.path != "/api/profile/export" {
		t.Fatalf("request %+v", last)
	}
}

func TestProfileImportSendsTheDocument(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/in.deqx-profile.json"
	_ = os.WriteFile(path, []byte(`{"profileName":"from rew","fir":{"wav":"UklGRg=="}}`), 0o644)
	gw, got := fakeGateway(t, nil)
	if code, _, errs := runCLI(t, gw.URL, "profile", "import", path, "--name", "lounge"); code != 0 {
		t.Fatalf("exit %d %s", code, errs)
	}
	last := (*got)[len(*got)-1]
	var body map[string]any
	_ = json.Unmarshal([]byte(last.body), &body)
	if last.path != "/api/profile/import" || body["name"] != "lounge" || body["profile"].(map[string]any)["profileName"] != "from rew" {
		t.Fatalf("sent %s %s", last.path, last.body)
	}
	for _, k := range []string{"allowFullRangeHigh", "fullRangeOnHighOutputs", "tweeterProtectHz"} {
		if _, ok := body[k]; ok {
			t.Fatalf("a plain import sent %s: %s", k, last.body)
		}
	}
	if code, _, errs := runCLI(t, gw.URL, "profile", "import", path, "--full-range-on-high-outputs"); code != 0 {
		t.Fatalf("exit %d %s", code, errs)
	}
	body = nil
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	if body["fullRangeOnHighOutputs"] != true {
		t.Fatalf("sent %v", body)
	}
	if code, _, errs := runCLI(t, gw.URL, "profile", "import", path, "--tweeter-protect-hz", "2000"); code != 0 {
		t.Fatalf("exit %d %s", code, errs)
	}
	body = nil
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	if body["tweeterProtectHz"] != 2000.0 {
		t.Fatalf("sent %v", body)
	}
	n := len(*got)
	if code, _, errs := runCLI(t, gw.URL, "profile", "import", path, "--allow-full-range-high"); code == 0 || !strings.Contains(errs, "--full-range-on-high-outputs") || len(*got) != n {
		t.Fatalf("the old flag: exit %d %q, %d requests", code, errs, len(*got)-n)
	}
}

func TestStatusBeforeTheUnitHasBeenReadShowsNoLevel(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"GET /api/state": `{"connected":false,"error":"connecting","volumeDb":0,"source":"","profile":""}`})
	_, out, _ := runCLI(t, gw.URL, "status")
	if strings.Contains(out, "0.0 dB") || !strings.Contains(out, "volume   –") {
		t.Fatalf("status before sync:\n%s", out)
	}
}

func TestDiag(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{
		"GET /api/diag":       `[{"id":"system","label":"System state"},{"id":"crash","label":"classServer crash log"}]`,
		"GET /api/diag/crash": `boom at 11:59`,
	})
	_, out, _ := runCLI(t, gw.URL, "diag")
	if !strings.Contains(out, "crash") || !strings.Contains(out, "classServer crash log") {
		t.Fatalf("list:\n%s", out)
	}
	_, out, _ = runCLI(t, gw.URL, "diag", "crash")
	if strings.TrimSpace(out) != "boom at 11:59" {
		t.Fatalf("log: %q", out)
	}
	if last := (*got)[len(*got)-1]; last.path != "/api/diag/crash" {
		t.Fatalf("path %s", last.path)
	}
}

func TestMetersOnce(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/levels" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: levels\ndata: {\"in\":[-20,-120],\"out\":[-6,-6,-120,-120,-120,-120,-120,-120]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	code, out, errs := runCLI(t, srv.URL, "meters", "--once")
	if code != 0 {
		t.Fatalf("exit %d %s", code, errs)
	}
	for _, want := range []string{"in L", "-20.0", "sub L", "-6.0", "high R"} {
		if !strings.Contains(out, want) {
			t.Errorf("meters output lacks %q:\n%s", want, out)
		}
	}
}

func TestMetersOnceGivesUpWhenNoFrameArrives(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	old := metersOnceTimeout
	metersOnceTimeout = 200 * time.Millisecond
	defer func() { metersOnceTimeout = old }()
	code, _, errs := runCLI(t, srv.URL, "meters", "--once")
	if code == 0 || !strings.Contains(errs, "no level frames") {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
}

func TestProfileMeasurementsCLI(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"GET /api/profile/measurements": `{"measured":null,"verification":null}`})
	_, out, _ := runCLI(t, gw.URL, "profile", "measurements", "headphones")
	if !strings.Contains(out, "no measurements") {
		t.Fatalf("output %q", out)
	}
	dir := t.TempDir()
	gw2, _ := fakeGateway(t, map[string]string{"GET /api/profile/measurements": `{"measured":{"h":[1]},"verification":null}`})
	if code, out, errs := runCLI(t, gw2.URL, "profile", "measurements", "lounge", dir+"/m.json"); code != 0 || !strings.Contains(out, "m.json") {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	if b, _ := os.ReadFile(dir + "/m.json"); !strings.Contains(string(b), `"h"`) {
		t.Fatalf("file %s", b)
	}
}

func TestSetupCLI(t *testing.T) {
	gw, got := fakeGateway(t, nil)
	runCLI(t, gw.URL, "setup", "on")
	runCLI(t, gw.URL, "setup", "off")
	if (*got)[0].body != `{"on":true}` || (*got)[1].body != `{"on":false}` || (*got)[0].path != "/api/setup" {
		t.Fatalf("sent %+v", *got)
	}
	if code, _, _ := runCLI(t, gw.URL, "setup", "maybe"); code != 2 {
		t.Fatal("bad argument accepted")
	}
}

func TestMeasureCLI(t *testing.T) {
	status := `{"setup":true,"connected":true,"running":false,"stage":"","maxSweepDb":-20,"measurements":[{"id":"20261108-100000-ch2","name":"left","channel":2,"levelDb":-32,"at":"2026-11-08T10:00:00Z","fs":48000,"micPeakDbfs":-8.4,"analysis":{"peakIndex":144,"peakMs":3,"polarity":-1,"reflectionMs":3.25,"gateMs":3.15,"noiseDb":-37}}]}`
	sweep := `{"id":"20261108-100500-chL","name":"room left","channel":-1,"levelDb":-32,"filter":"flat","at":"2026-11-08T10:05:00Z","fs":48000,"micPeakDbfs":-11.2,"analysis":{"peakIndex":143,"peakMs":2.98,"polarity":-1,"reflectionMs":0,"gateMs":0,"noiseDb":-28},"gateMs":5,"response":[{"hz":20,"db":1.5}]}`
	gw, got := fakeGateway(t, map[string]string{
		"GET /api/measure":                         status,
		"POST /api/measure/sweep":                  sweep,
		"GET /api/measure/20261108-100000-ch2":     `{"id":"20261108-100000-ch2","name":"left","channel":2,"levelDb":-32,"at":"2026-11-08T10:00:00Z","fs":48000,"micPeakDbfs":-8.4,"analysis":{"peakIndex":144,"peakMs":3,"polarity":-1,"reflectionMs":3.25,"gateMs":3.15,"noiseDb":-37},"gateMs":4,"response":[{"hz":300,"db":-1.2},{"hz":1000,"db":0.4}],"h":[0,0,-0.5]}`,
		"GET /api/measure/20261108-100000-ch2/wav": "RIFF....WAVEfmt ",
		"DELETE /api/measure/20261108-100000-ch2":  `{"deleted":"20261108-100000-ch2"}`,
		"POST /api/measure/stop":                   `{"stopped":true}`,
	})

	code, out, errs := runCLI(t, gw.URL, "measure")
	if code != 0 || !strings.Contains(out, "setup mode: on") || !strings.Contains(out, "20261108-100000-ch2") || !strings.Contains(out, "left") || !strings.Contains(out, "3.25 ms") {
		t.Fatalf("list: %d %q %q", code, out, errs)
	}

	code, out, errs = runCLI(t, gw.URL, "measure", "sweep", "L", "--level", "-32", "--name", "room left", "--on", "2")
	if code != 0 || !strings.Contains(out, "-11.2 dBFS") {
		t.Fatalf("sweep: %d %q %q", code, out, errs)
	}
	last := (*got)[len(*got)-1]
	if last.method != "POST" || last.path != "/api/measure/sweep" || last.contentType != "application/json" {
		t.Fatalf("sweep request %+v", last)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte(last.body), &body)
	if body["channel"] != -1.0 || body["levelDb"] != -32.0 || body["name"] != "room left" || body["filter"] != "flat" {
		t.Fatalf("sweep body %v", body)
	}
	if chs, _ := body["filterChannels"].([]any); len(chs) != 1 || chs[0] != 2.0 {
		t.Fatalf("filterChannels %v", body["filterChannels"])
	}

	if code, _, errs := runCLI(t, gw.URL, "measure", "sweep", "2"); code != 2 || !strings.Contains(errs, "--level") {
		t.Fatalf("sweep without a level must be a usage error: %d %q", code, errs)
	}
	code, _, _ = runCLI(t, gw.URL, "measure", "sweep", "2", "--level", "-32", "--on", "3")
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	if code != 0 || body["filter"] != "flat" {
		t.Fatalf("--on alone must write the flat filter: %d %v", code, body)
	}
	if code, _, errs := runCLI(t, gw.URL, "measure", "sweep", "7", "--level", "-32"); code != 2 || !strings.Contains(errs, "tweeter") {
		t.Fatalf("tweeter output must be refused by the CLI itself: %d %q", code, errs)
	}

	code, out, errs = runCLI(t, gw.URL, "measure", "show", "20261108-100000-ch2", "--gate", "4")
	if code != 0 || !strings.Contains(out, "1000 Hz") || !strings.Contains(out, "+0.4") {
		t.Fatalf("show: %d %q %q", code, out, errs)
	}
	if last := (*got)[len(*got)-1]; last.path != "/api/measure/20261108-100000-ch2" {
		t.Fatalf("show request %+v", last)
	}

	dir := t.TempDir()
	code, _, errs = runCLI(t, gw.URL, "measure", "export", "20261108-100000-ch2", dir+"/left.wav")
	if code != 0 {
		t.Fatalf("export: %d %q", code, errs)
	}
	if b, err := os.ReadFile(dir + "/left.wav"); err != nil || !strings.HasPrefix(string(b), "RIFF") {
		t.Fatalf("exported file: %v %q", err, b)
	}

	if code, out, _ := runCLI(t, gw.URL, "measure", "rm", "20261108-100000-ch2"); code != 0 || !strings.Contains(out, "deleted") {
		t.Fatalf("rm: %d %q", code, out)
	}
	if code, out, _ := runCLI(t, gw.URL, "measure", "stop"); code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("stop: %d %q", code, out)
	}
}

func TestCorrectCLI(t *testing.T) {
	preview := `{"sides":[{"measurement":"a","output":2,"lowHz":312.5,"levelDb":-27.3,"measured":[{"hz":500,"db":-1.5},{"hz":1000,"db":2}],"corrected":[{"hz":500,"db":0},{"hz":1000,"db":0.2}],"gain":[{"hz":500,"db":1.5},{"hz":1000,"db":-1.8}]}]}`
	gw, got := fakeGateway(t, map[string]string{"POST /api/correct/preview": preview, "POST /api/correct/install": `{"profile":"ours"}`})
	code, out, errs := runCLI(t, gw.URL, "correct", "--left", "a", "--gate", "3.2", "--boost", "3", "--cut", "20", "--max", "20000")
	if code != 0 || !strings.Contains(out, "312") || !strings.Contains(out, "1000 Hz") || !strings.Contains(out, "+1.5") {
		t.Fatalf("preview: %d %q %q", code, out, errs)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	params, _ := body["params"].(map[string]any)
	if body["left"] != "a" || params["gateMs"] != 3.2 || params["boostDb"] != 3.0 || params["cutDb"] != 20.0 || params["maxHz"] != 20000.0 || params["smoothOctaves"] != 0.0 || params["linearPhase"] != false {
		t.Fatalf("preview body %v", body)
	}
	// --smooth sets the smoothing in octaves (0, the default, is the design's 1/12); --linear-phase leaves the phase.
	if code, _, errs := runCLI(t, gw.URL, "correct", "--left", "a", "--smooth", "0.333", "--linear-phase"); code != 0 {
		t.Fatalf("--smooth: %d %q", code, errs)
	}
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	if params, _ := body["params"].(map[string]any); params["smoothOctaves"] != 0.333 || params["linearPhase"] != true {
		t.Fatalf("--smooth body %v", body)
	}
	// "1/3" is accepted as well as 0.333; widths outside 1/48..1 octave are refused before the gateway sees them.
	if code, _, errs := runCLI(t, gw.URL, "correct", "--left", "a", "--smooth", "1/3"); code != 0 {
		t.Fatalf("--smooth 1/3: %d %q", code, errs)
	}
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	if params, _ := body["params"].(map[string]any); params["smoothOctaves"] != 1.0/3 {
		t.Fatalf("--smooth 1/3 body %v", body)
	}
	sent := len(*got)
	for _, bad := range []string{"-1", "0.01", "2", "1/0", "1/100", "a/3", "third"} {
		if code, _, errs := runCLI(t, gw.URL, "correct", "--left", "a", "--smooth", bad); code != 2 || !strings.Contains(errs, "--smooth") {
			t.Errorf("--smooth %s must be a usage error: %d %q", bad, code, errs)
		}
	}
	if len(*got) != sent {
		t.Fatal("a refused --smooth still reached the gateway")
	}
	code, out, errs = runCLI(t, gw.URL, "correct", "--left", "a", "--right", "b", "--outputs", "2,3", "--install", "ours")
	if code != 0 || !strings.Contains(out, "installed") {
		t.Fatalf("install: %d %q %q", code, out, errs)
	}
	last := (*got)[len(*got)-1]
	_ = json.Unmarshal([]byte(last.body), &body)
	outs, _ := body["outputs"].(map[string]any)
	if last.path != "/api/correct/install" || body["name"] != "ours" || body["right"] != "b" || outs["left"] != 2.0 || outs["right"] != 3.0 {
		t.Fatalf("install body %+v %v", last, body)
	}
	if code, _, errs := runCLI(t, gw.URL, "correct"); code != 2 || !strings.Contains(errs, "--left") {
		t.Fatalf("no measurement must be a usage error: %d %q", code, errs)
	}
}

// odx correct --room designs the in-room correction (engine "room"): its own settings under "room", the speaker
// correction's refused with it, and a summary of what it stacks on, the phase correction and the nulls left alone.
func TestCorrectRoomCLI(t *testing.T) {
	preview := `{"sides":[{"measurement":"seat","output":2,"lowHz":20,"levelDb":-30.1,"engine":"room",
		"measured":[{"hz":40,"db":9},{"hz":100,"db":-1}],"corrected":[{"hz":40,"db":4.2},{"hz":100,"db":0.5}],"gain":[{"hz":40,"db":-4.8},{"hz":100,"db":1.5}],"target":[{"hz":40,"db":4},{"hz":100,"db":0}],
		"notes":["Stacked on profile \"listening room\"'s filter on output 2, which the seat was measured through: the filter installed does both."],
		"room":{"base":"listening room","positions":["seat","seat2"],"highHz":500,"extensionHz":25,"notFilled":[{"hz":123,"db":-12.2,"target":2}],
			"phase":{"strength":0.8,"maxStrength":0.8,"advanceMs":4.2,"excessBeforeMs":1.9,"excessAfterMs":1.0,"preRing":{"preEnergyDb":-40,"pass":true,"limitDb":-25},"filterPreRing":{"preEnergyDb":-28,"pass":true}}}}]}`
	gw, got := fakeGateway(t, map[string]string{"POST /api/correct/preview": preview, "POST /api/correct/install": `{"profile":"room"}`})
	code, out, errs := runCLI(t, gw.URL, "correct", "--room", "--left", "seat", "--more-left", "seat2", "--room-high", "400", "--boost", "2", "--target", "harman2013", "--phase", "--phase-low", "120")
	if code != 0 {
		t.Fatalf("preview: %d %q %q", code, out, errs)
	}
	for _, want := range []string{"listening room", "40 Hz", "-4.8", "+4.0", "123 Hz", "strength 0.80", "1.90", "1.00", "the filter alone -28.0 dB"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	var body map[string]any
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	room, _ := body["room"].(map[string]any)
	if body["engine"] != "room" || body["params"] != nil || room == nil || room["highHz"] != 400.0 || room["boostDb"] != 2.0 || room["cutDb"] != nil {
		t.Fatalf("preview body %v", body)
	}
	if pos := room["positions"].(map[string]any)["left"].([]any); len(pos) != 1 || pos[0] != "seat2" {
		t.Fatalf("positions %v", room["positions"])
	}
	if tg := room["target"].(map[string]any); tg["id"] != "harman2013" {
		t.Fatalf("target %v", room["target"])
	}
	if ph := room["phase"].(map[string]any); ph["on"] != true || ph["lowHz"] != 120.0 || ph["highHz"] != nil {
		t.Fatalf("phase %v", room["phase"])
	}
	// --base none for sweeps whose context does not say; install as any correction installs.
	if code, _, errs := runCLI(t, gw.URL, "correct", "--room", "--left", "seat", "--base", "none", "--install", "room"); code != 0 {
		t.Fatalf("install: %d %q", code, errs)
	}
	last := (*got)[len(*got)-1]
	_ = json.Unmarshal([]byte(last.body), &body)
	if last.path != "/api/correct/install" || body["name"] != "room" || body["room"].(map[string]any)["base"] != "none" {
		t.Fatalf("install body %v", body)
	}
	sent := len(*got)
	for _, bad := range [][]string{
		{"correct", "--room", "--left", "seat", "--gate", "3"},
		{"correct", "--room", "--left", "seat", "--smooth", "1/3"},
		{"correct", "--left", "seat", "--phase"},
		{"correct", "--left", "seat", "--target", "flat"},
		{"correct", "--room", "--right", "seat", "--more-left", "x"},
		{"correct", "--room", "--left", "seat", "--phase-low", "120"},
		{"correct", "--room", "--left", "seat", "--phase-high", "800"},
	} {
		if code, _, _ := runCLI(t, gw.URL, bad...); code != 2 {
			t.Errorf("%v: exit %d, want a usage error", bad, code)
		}
	}
	if len(*got) != sent {
		t.Fatal("a refused command still reached the gateway")
	}
}

func TestRoomEQCLI(t *testing.T) {
	preview := `{"sides":[{"channel":"L","measurement":"rl","levelDb":-28.4,"bands":[{"Fc":38,"dB":-5.5,"Q":4.3,"channel":"L"},{"Fc":91,"dB":-5.5,"Q":7.5,"channel":"L"}],"before":[{"hz":38,"db":10.1,"target":4}],"after":[{"hz":38,"db":4.6,"target":4}]}]}`
	gw, got := fakeGateway(t, map[string]string{"POST /api/roomeq/preview": preview, "POST /api/roomeq/apply": preview})
	code, out, errs := runCLI(t, gw.URL, "roomeq", "--left", "rl", "--room-gain", "4", "--max-cut", "8")
	if code != 0 || !strings.Contains(out, "38 Hz") || !strings.Contains(out, "-5.5") || !strings.Contains(out, "Q 4.3") {
		t.Fatalf("preview: %d %q %q", code, out, errs)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	if body["left"] != "rl" || body["roomGainDb"] != 4.0 || body["maxCutDb"] != 8.0 || body["right"] != nil {
		t.Fatalf("preview body %v", body)
	}
	code, out, errs = runCLI(t, gw.URL, "roomeq", "--left", "rl", "--right", "rr", "--apply")
	if code != 0 || !strings.Contains(out, "applied") {
		t.Fatalf("apply: %d %q %q", code, out, errs)
	}
	if last := (*got)[len(*got)-1]; last.path != "/api/roomeq/apply" || !strings.Contains(last.body, `"right":"rr"`) {
		t.Fatalf("apply request %+v", last)
	}
	if code, _, errs := runCLI(t, gw.URL, "roomeq"); code != 2 || !strings.Contains(errs, "--left") {
		t.Fatalf("no sweep must be a usage error: %d %q", code, errs)
	}
}

func TestImportCLI(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{
		"POST /api/import/fir":         `{"profile":"ours"}`,
		"POST /api/import/measurement": `{"id":"20261108-200000-ch2","name":"rew left","channel":2,"fs":48000,"micPeakDbfs":-30.1,"analysis":{"peakMs":3,"polarity":-1,"reflectionMs":3.25,"gateMs":3.15,"noiseDb":-40},"gateMs":3.15,"response":[]}`,
	})
	dir := t.TempDir()
	wav := dir + "/f.wav"
	if err := os.WriteFile(wav, []byte("RIFF....WAVEfmt "), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCLI(t, gw.URL, "import", "fir", wav, "--name", "ours", "--outputs", "2,3")
	if code != 0 || !strings.Contains(out, "installed") {
		t.Fatalf("import fir: %d %q %q", code, out, errs)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	outs, _ := body["outputs"].(map[string]any)
	if body["name"] != "ours" || outs["left"] != 2.0 || outs["right"] != 3.0 || body["wav"] != base64.StdEncoding.EncodeToString([]byte("RIFF....WAVEfmt ")) {
		t.Fatalf("fir body %v", body)
	}
	code, _, errs = runCLI(t, gw.URL, "import", "fir", wav, "--name", "ways", "--channels", "0:2,1:3,2:6", "--tweeter-protect-hz", "1500")
	if code != 0 {
		t.Fatalf("channel map: %d %q", code, errs)
	}
	body = nil // Unmarshal merges into an existing map; start clean
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	chs, _ := body["channels"].(map[string]any)
	if chs["0"] != 2.0 || chs["2"] != 6.0 || body["tweeterProtectHz"] != 1500.0 || body["outputs"] != nil || body["allowFullRangeHigh"] != nil || body["fullRangeOnHighOutputs"] != nil {
		t.Fatalf("mapped body %v", body)
	}
	code, _, errs = runCLI(t, gw.URL, "import", "fir", wav, "--name", "wired", "--outputs", "6,7", "--full-range-on-high-outputs")
	body = nil
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	if code != 0 || body["fullRangeOnHighOutputs"] != true {
		t.Fatalf("full range on 6/7: %d %q %v", code, errs, body)
	}
	n := len(*got)
	if code, _, errs = runCLI(t, gw.URL, "import", "fir", wav, "--name", "old", "--allow-full-range-high"); code == 0 || !strings.Contains(errs, "--full-range-on-high-outputs") || len(*got) != n {
		t.Fatalf("the old flag: exit %d %q, %d requests", code, errs, len(*got)-n)
	}
	code, out, errs = runCLI(t, gw.URL, "import", "measurement", wav, "--name", "rew left", "--channel", "2")
	if code != 0 || !strings.Contains(out, "20261108-200000-ch2") || !strings.Contains(out, "3.25 ms") {
		t.Fatalf("import measurement: %d %q %q", code, out, errs)
	}
	body = nil
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	if body["channel"] != 2.0 || body["name"] != "rew left" {
		t.Fatalf("measurement body %v", body)
	}
	if code, _, errs := runCLI(t, gw.URL, "import", "measurement", wav, "--name", "x"); code != 2 || !strings.Contains(errs, "--channel") {
		t.Fatalf("missing channel must be a usage error: %d %q", code, errs)
	}
	if code, _, _ := runCLI(t, gw.URL, "import", "fir", dir+"/missing.wav", "--name", "x"); code != 1 {
		t.Fatalf("missing file: %d", code)
	}
	if code, _, errs := runCLI(t, gw.URL, "import", "measurement", wav, "--name", "x", "--channel", "2", "--outputs", "2,3"); code != 2 || !strings.Contains(errs, "--outputs") {
		t.Fatalf("a fir flag on a measurement import must be refused: %d %q", code, errs)
	}
	if code, _, _ := runCLI(t, gw.URL, "import", "bogus", wav, "--name", "x"); code != 2 {
		t.Fatalf("unknown kind: %d", code)
	}
	code, _, errs = runCLI(t, gw.URL, "import", "fir", wav, "--name", "spaced", "--channels", "0: 2, 1: 3")
	if code != 0 {
		t.Fatalf("spaced channel map: %d %q", code, errs)
	}
}

func TestPEQSetsCLI(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{
		"GET /api/peq/sets": `{"sets":[{"name":"flat","bands":[]},{"name":"late night","bands":[{"Fc":120,"dB":-3,"Q":2}]}],"off":false}`,
	})
	code, out, errs := runCLI(t, gw.URL, "peq", "sets")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	// The set matching the unit's current bands (stateJSON has one 120 Hz band) is marked active.
	if !strings.Contains(out, "* late night") || !strings.Contains(out, "  flat") || strings.Contains(out, "* flat") {
		t.Fatalf("sets output:\n%s", out)
	}
	for _, args := range [][]string{
		{"peq", "save", "late", "night"},
		{"peq", "use", "late night"},
		{"peq", "forget", "flat"},
		{"peq", "off"},
		{"peq", "on"},
	} {
		if code, _, errs := runCLI(t, gw.URL, args...); code != 0 {
			t.Fatalf("%v: exit %d %s", args, code, errs)
		}
	}
	var sent []string
	for _, r := range *got {
		if r.method != "GET" {
			sent = append(sent, r.method+" "+r.path+" "+r.body)
			if r.contentType != "application/json" {
				t.Errorf("%s %s is not JSON", r.method, r.path)
			}
		}
	}
	want := []string{
		"PUT /api/peq/sets/late night {}",
		"POST /api/peq/sets/late night/apply {}",
		"DELETE /api/peq/sets/flat {}",
		"POST /api/peq/off {}",
		"POST /api/peq/on {}",
	}
	if strings.Join(sent, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sent:\n%s", strings.Join(sent, "\n"))
	}
	if code, _, _ := runCLI(t, gw.URL, "peq", "save"); code != 2 {
		t.Fatalf("save without a name: exit %d", code)
	}
}

func TestPEQSetsShowsOff(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"GET /api/peq/sets": `{"sets":[],"off":true}`})
	_, out, _ := runCLI(t, gw.URL, "peq", "sets")
	if !strings.Contains(out, "EQ is off") || !strings.Contains(out, "no EQ sets") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestPEQSetsShowsWhyTheListIsUnavailable(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"GET /api/peq/sets": `!{"error":"EQ sets file /x/eq-sets.json could not be read (bad json); fix or remove it"}`})
	code, out, errs := runCLI(t, gw.URL, "peq", "sets")
	if code != 1 || !strings.Contains(errs, "/x/eq-sets.json could not be read") || strings.Contains(out, "no EQ sets") {
		t.Fatalf("exit %d out %q err %q", code, out, errs)
	}
}

func TestEQSetsFileSitsBesideTheMeasurementsDir(t *testing.T) {
	if got, want := defaultEQSetsPath(), filepath.Join(filepath.Dir(defaultDataDir()), "eq-sets.json"); got != want {
		t.Fatalf("defaultEQSetsPath = %q, want %q", got, want)
	}
	if strings.HasPrefix(defaultEQSetsPath(), defaultDataDir()+string(filepath.Separator)) {
		t.Fatal("the sets file must not be inside the measurements dir: its loader reads every .json there")
	}
}

func TestSweepCLIWritesTheFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sweep.wav")
	code, out, errs := runCLI(t, "http://127.0.0.1:1", "sweep", path, "--fs", "44100", "--from", "10", "--to", "20000", "--seconds", "3", "--level", "-12", "--ch", "L", "--marker")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	f, err := wavio.Decode(mustRead(t, path))
	if err != nil {
		t.Fatal(err)
	}
	p := sweep.Defaults()
	p.FS, p.From, p.Seconds, p.LevelDB, p.Marker = 44100, 10, 3, -12, true
	if f.Rate != 44100 || len(f.Channels) != 2 || f.Frames() != len(p.Stimulus()) {
		t.Fatalf("%d Hz, %d channels, %d frames", f.Rate, len(f.Channels), f.Frames())
	}
	for _, v := range f.Channels[1] {
		if v != 0 {
			t.Fatal("--ch L must leave the right channel silent")
		}
	}
	// It says how to analyse a recording of it.
	for _, want := range []string{"--from 10", "--to 20000", "--seconds 3", "--level -12", "--marker", "measure recording"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if code, _, errs := runCLI(t, "http://127.0.0.1:1", "sweep", path, "--fs", "22050"); code != 2 || !strings.Contains(errs, "22050") {
		t.Fatalf("bad rate: %d %q", code, errs)
	}
	if code, _, _ := runCLI(t, "http://127.0.0.1:1", "sweep"); code != 2 {
		t.Fatalf("no file: %d", code)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMeasureRecordingCLI(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{
		"POST /api/measure/recording": `{"id":"20261110-200000-chL","name":"seat L","channel":-1,"origin":"recording","method":"farina","fs":48000,"micPeakDbfs":-14.2,
"analysis":{"peakMs":3,"polarity":1,"reflectionMs":4.5,"gateMs":4.4,"noiseDb":-62},"gateMs":4.4,"response":[],
"recording":{"sampleRate":48000,"bits":24,"sweepAt":1.2,"cal":"7012345-90","splOffsetDb":107.3,"distortionWindowMs":100,"sweep":{"fs":48000,"from":20,"to":20000,"seconds":5}}}`,
		"GET /api/measure/20261110-200000-chL/distortion": `{"id":"20261110-200000-chL","orders":[2,3],"points":[{"hz":100,"h":[-40,-50],"thdPct":1},{"hz":1000,"h":[-60,-70],"thdPct":0.1},{"hz":5000,"h":[-54,null],"thdPct":0.2}]}`,
	})
	dir := t.TempDir()
	wav := filepath.Join(dir, "rec.wav")
	if err := os.WriteFile(wav, []byte("RIFF....WAVEfmt "), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCLI(t, gw.URL, "measure", "recording", wav, "--name", "seat L", "--channel", "L", "--cal", "7012345-90", "--seconds", "5", "--marker", "--file-channel", "1")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	for _, want := range []string{"20261110-200000-chL", "4.50 ms", "7012345-90", "THD", "1.00 %"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// The recording is posted, then the distortion read from its one endpoint.
	n := len(*got)
	if (*got)[n-1].method != "GET" || (*got)[n-1].path != "/api/measure/20261110-200000-chL/distortion" {
		t.Fatalf("last request %v", (*got)[n-1])
	}
	var body map[string]any
	_ = json.Unmarshal([]byte((*got)[n-2].body), &body)
	sw, _ := body["sweep"].(map[string]any)
	if body["channel"] != -1.0 || body["name"] != "seat L" || body["cal"] != "7012345-90" || body["fileChannel"] != 1.0 ||
		sw["seconds"] != 5.0 || sw["marker"] != true || sw["from"] != 20.0 || body["wav"] != base64.StdEncoding.EncodeToString([]byte("RIFF....WAVEfmt ")) {
		t.Fatalf("body %v", body)
	}
	if code, _, errs := runCLI(t, gw.URL, "measure", "recording", wav, "--name", "x"); code != 2 || !strings.Contains(errs, "--channel") {
		t.Fatalf("missing channel: %d %q", code, errs)
	}
	if code, _, _ := runCLI(t, gw.URL, "measure", "recording"); code != 2 {
		t.Fatalf("no file: %d", code)
	}
}

func TestMicCalCLI(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{
		"GET /api/mic/cal":  `{"cals":[{"id":"7012345-0","name":"7012345.txt","angle":0,"serial":"7012345","sensFactorDb":-1.378,"points":613,"lowHz":10,"highHz":20000}]}`,
		"POST /api/mic/cal": `{"id":"7012345-90","name":"7012345_90deg.txt","angle":90,"serial":"7012345","points":613,"lowHz":10,"highHz":20000}`,
	})
	code, out, errs := runCLI(t, gw.URL, "mic", "cal")
	if code != 0 || !strings.Contains(out, "7012345-0") || !strings.Contains(out, "-1.378") || !strings.Contains(out, "0°") {
		t.Fatalf("list: %d %q %q", code, out, errs)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "7012345_90deg.txt")
	if err := os.WriteFile(path, []byte("\"Sens Factor =-1.378dB, SERNO: 7012345\"\n20 0\n20000 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runCLI(t, gw.URL, "mic", "cal", "add", path, "--angle", "90")
	if code != 0 || !strings.Contains(out, "7012345-90") {
		t.Fatalf("add: %d %q %q", code, out, errs)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	if body["fileName"] != "7012345_90deg.txt" || body["angle"] != 90.0 || !strings.Contains(body["text"].(string), "SERNO") {
		t.Fatalf("body %v", body)
	}
	if code, _, _ := runCLI(t, gw.URL, "mic", "cal", "rm", "7012345-90"); code != 0 || (*got)[len(*got)-1].method != "DELETE" || (*got)[len(*got)-1].path != "/api/mic/cal/7012345-90" {
		t.Fatalf("rm: %d %v", code, (*got)[len(*got)-1])
	}
	if code, _, _ := runCLI(t, gw.URL, "mic", "cal", "add", path, "--angle", "45"); code != 2 {
		t.Fatalf("angle 45: %d", code)
	}
}

func TestMicCalDirSitsBesideTheMeasurementsDir(t *testing.T) {
	if got, want := calDirFor("/srv/odx/measurements"), "/srv/odx/mic-cal"; got != want {
		t.Fatalf("calDirFor = %q, want %q", got, want)
	}
}

func TestSweepCLIPrintsTheRateWhenItMatters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.wav")
	code, out, errs := runCLI(t, "http://127.0.0.1:1", "sweep", path, "--fs", "96000", "--to", "40000", "--seconds", "1")
	if code != 0 || !strings.Contains(out, "--fs 96000") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
}

func TestServeRefusesStoresInsideTheDataDir(t *testing.T) {
	data := filepath.Join(t.TempDir(), "measurements")
	for _, args := range [][]string{
		{"--data-dir", data, "--mic-cal", filepath.Join(data, "cal")},
		{"--data-dir", data, "--mic-cal", data},
		{"--data-dir", data, "--mic-cal", filepath.Join(data, "x", "..", "cal")},
		{"--data-dir", data + "/", "--eq-sets", filepath.Join(data, "eq.json")},
		{"--data-dir", data, "--compare-store", filepath.Join(data, "compare-store.bin")},
	} {
		var errb bytes.Buffer
		if code := serve(append(args, "--listen", "127.0.0.1:0", "--mcp", "off"), &errb); code != 2 || !strings.Contains(errb.String(), "must not be inside --data-dir") {
			t.Fatalf("%v: exit %d, %q", args, code, errb.String())
		}
	}
	if !insideDir("/a/b", "/a/b") || !insideDir("/a/b/", "/a/b/c/../d") || insideDir("/a/b", "/a/bc") || insideDir("/a/b", "/a/mic-cal") || insideDir("", "/a") {
		t.Fatal("insideDir")
	}
}

func TestComparisonStoreDefaultsBesideTheOtherStoresWithAKeychainKeyOnMacOS(t *testing.T) {
	if got, want := defaultCompareStorePath(), filepath.Join(filepath.Dir(defaultDataDir()), "compare-store.bin"); got != want {
		t.Fatalf("defaultCompareStorePath = %q, want %q", got, want)
	}
	key, err := compareKey("keychain", "darwin")
	kc, ok := key.(*secret.Keychain)
	if err != nil || !ok || kc.Service != "odx" || kc.Account != "compare-key" || kc.Label != "odx comparisons key" {
		t.Fatalf("keychain: %#v %v", key, err)
	}
	if key, err := compareKey("plain", "linux"); err != nil || key != nil {
		t.Fatalf("plain on linux: %v %v", key, err)
	}
	if _, err := compareKey("plain", "darwin"); err == nil || !strings.Contains(err.Error(), "keychain") {
		t.Fatalf("plain on macOS: %v", err)
	}
	if _, err := compareKey("keychain", "linux"); err == nil || !strings.Contains(err.Error(), "plain") {
		t.Fatalf("keychain off macOS: %v", err)
	}
	if _, err := compareKey("memory", "darwin"); err == nil {
		t.Fatal("an unknown kind")
	}
	if defaultCompareKey("darwin") != "keychain" || defaultCompareKey("linux") != "plain" {
		t.Fatal("defaultCompareKey")
	}
}

func TestServeRefusesAPlainComparisonStoreOnMacOS(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	var errb bytes.Buffer
	if code := serve([]string{"--compare-key", "plain", "--listen", "127.0.0.1:0", "--mcp", "off"}, &errb); code != 2 || !strings.Contains(errb.String(), "--compare-key") {
		t.Fatalf("exit %d, %q", code, errb.String())
	}
}
