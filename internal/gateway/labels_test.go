package gateway_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/unit"
)

// fakeStatusHTTP stands in for the unit's :4321 HTTP server: it answers GET /sourceButtonNames from body (or with
// status when that is set) and records every request, so a test can check that nothing but GET is ever sent.
type fakeStatusHTTP struct {
	srv    *httptest.Server
	mu     sync.Mutex
	body   string
	status int
	reqs   []string
}

func newFakeStatusHTTP(t *testing.T, body string) *fakeStatusHTTP {
	f := &fakeStatusHTTP{body: body}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reqs = append(f.reqs, r.Method+" "+r.URL.RequestURI())
		if r.URL.Path != "/sourceButtonNames" {
			http.NotFound(w, r)
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		io.WriteString(w, f.body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeStatusHTTP) set(body string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body, f.status = body, status
}

func (f *fakeStatusHTTP) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

const renamedNames = `{"aes":"AES-3","stream":"stream","coax":"coax","phono":"phono","opt1":"minidisc","rca":"RCA","opt2":"opt 2","xlr":"XLR","usb":"USB"}`

func startLabels(t *testing.T, st *fakeStatusHTTP, logger *slog.Logger) *harness {
	t.Helper()
	return startWith(t, newFakeUnit(t), gateway.Config{
		DiagURL: st.srv.URL, LabelPoll: 30 * time.Millisecond, Logger: logger,
		PrefsPath: filepath.Join(t.TempDir(), "prefs.json"),
	})
}

func labelOf(s gateway.Snapshot, src unit.Source) unit.SourceLabel { return s.SourceLabels[src] }

func TestInputNamesComeFromTheUnitWithGETOnly(t *testing.T) {
	st := newFakeStatusHTTP(t, renamedNames)
	h := startLabels(t, st, nil)
	s := h.waitFor(func(s gateway.Snapshot) bool { return labelOf(s, unit.Optical1).Label == "minidisc" })
	if l := labelOf(s, unit.Optical1); l.Origin != unit.LabelUnit || l.Unit != "minidisc" {
		t.Fatalf("optical1 %+v", l)
	}
	if l := labelOf(s, unit.Optical2); l.Label != "Optical 2" || l.Origin != unit.LabelDefault {
		t.Fatalf("optical2 %+v (the unit's stock name stays our default)", l)
	}
	// The unit renames an input: the next poll picks it up.
	st.set(strings.Replace(renamedNames, `"coax":"coax"`, `"coax":"TV"`, 1), 0)
	h.waitFor(func(s gateway.Snapshot) bool { return labelOf(s, unit.Coax).Label == "TV" })
	for _, r := range st.requests() {
		if r != "GET /sourceButtonNames" {
			t.Fatalf("the gateway sent %q to the unit's HTTP server, which only ever takes GET of known paths", r)
		}
	}
}

func TestInputNamesBeforeTheUnitAnswersAreTheDefaults(t *testing.T) {
	h := start(t) // no :4321 configured
	s := h.gw.Snapshot()
	for _, src := range unit.Sources {
		if l := labelOf(s, src); l.Label != unit.DefaultLabels[src] || l.Origin != unit.LabelDefault {
			t.Fatalf("%s: %+v", src, l)
		}
	}
}

func TestFailingNamePollsKeepTheLastNamesAndLogOnce(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	logger := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}), nil))
	st := newFakeStatusHTTP(t, renamedNames)
	h := startLabels(t, st, logger)
	h.waitFor(func(s gateway.Snapshot) bool { return labelOf(s, unit.Optical1).Label == "minidisc" })
	st.set("", http.StatusInternalServerError)
	n := len(st.requests())
	for deadline := time.Now().Add(3 * time.Second); len(st.requests()) < n+5; {
		if time.Now().After(deadline) {
			t.Fatal("polling stopped")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if l := labelOf(h.gw.Snapshot(), unit.Optical1); l.Label != "minidisc" {
		t.Fatalf("a failed poll dropped the unit's names: %+v", l)
	}
	st.set(renamedNames, 0)
	n = len(st.requests())
	for deadline := time.Now().Add(3 * time.Second); len(st.requests()) < n+2; {
		if time.Now().After(deadline) {
			t.Fatal("polling stopped")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	log := buf.String()
	mu.Unlock()
	if c := strings.Count(log, "input names"); c != 2 { // one when it starts failing, one when it recovers
		t.Fatalf("%d log lines about input names, want 2 (fail once, recover once):\n%s", c, log)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestLocalInputNamesOverrideTheUnitsAndClearBackToIt(t *testing.T) {
	st := newFakeStatusHTTP(t, renamedNames)
	h := startLabels(t, st, nil)
	h.waitFor(func(s gateway.Snapshot) bool { return labelOf(s, unit.Optical1).Label == "minidisc" })
	code, out := h.do("PUT", "/api/prefs/source-label", `{"source":"opt1","label":"MiniDisc Pro"}`)
	if code != 200 {
		t.Fatalf("rename: %d %v", code, out)
	}
	if l := out["sourceLabels"].(map[string]any)["optical1"].(map[string]any); l["label"] != "MiniDisc Pro" || l["origin"] != "local" || l["unit"] != "minidisc" {
		t.Fatalf("reply %v", l)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return labelOf(s, unit.Optical1).Origin == unit.LabelLocal })
	if got := getPrefs(t, h)["sourceLabels"].(map[string]any)["optical1"]; got != "MiniDisc Pro" {
		t.Fatalf("stored %v", got)
	}
	// The source is selectable by its name, case-insensitively.
	code, out = h.do("POST", "/api/source", `{"source":"minidisc pro"}`)
	if code != 200 || out["source"] != "optical1" || out["label"] != "MiniDisc Pro" {
		t.Fatalf("select by name: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == unit.Optical1 })
	// A name another input answers to is refused.
	for _, body := range []string{`{"source":"coax","label":"minidisc pro"}`, `{"source":"coax","label":"usb"}`, `{"source":"setup","label":"x"}`, `{"source":"hdmi","label":"x"}`} {
		if code, out := h.do("PUT", "/api/prefs/source-label", body); code != 400 {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
	// Clearing falls back to the unit's name, then (the unit's name being stock) to the default.
	if code, out := h.do("PUT", "/api/prefs/source-label", `{"source":"optical1","label":null}`); code != 200 {
		t.Fatalf("reset: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool {
		l := labelOf(s, unit.Optical1)
		return l.Label == "minidisc" && l.Origin == unit.LabelUnit
	})
	if code, _ := h.do("PUT", "/api/prefs/source-label", `{"source":"coax","label":"TV"}`); code != 200 {
		t.Fatal("rename coax")
	}
	if code, _ := h.do("PUT", "/api/prefs/source-label", `{"source":"coax","label":""}`); code != 200 {
		t.Fatal("reset coax")
	}
	h.waitFor(func(s gateway.Snapshot) bool {
		l := labelOf(s, unit.Coax)
		return l.Label == "Coax" && l.Origin == unit.LabelDefault
	})
}

func TestSelectingAnAmbiguousNameIsRefused(t *testing.T) {
	st := newFakeStatusHTTP(t, `{"opt1":"TV","opt2":"tv"}`)
	h := startLabels(t, st, nil)
	h.waitFor(func(s gateway.Snapshot) bool { return labelOf(s, unit.Optical2).Label == "tv" })
	code, out := h.do("POST", "/api/source", `{"source":"TV"}`)
	if code != 400 || !strings.Contains(out["error"].(string), "ambiguous") {
		t.Fatalf("%d %v", code, out)
	}
	if calls := h.unit.calls("Mixer.setSwitchJSON"); len(calls) != 0 {
		t.Fatalf("an ambiguous name reached the unit: %v", calls)
	}
}
