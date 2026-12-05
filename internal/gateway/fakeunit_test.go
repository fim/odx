package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fim/odx/internal/fir/firtest"
	"github.com/fim/odx/internal/jrpc/jrpctest"
)

// fakeUnit is a stateful stand-in for the unit's :9001 service, seeded from fixtures/main-9001.json. Like the real
// unit, it answers writes and then pushes MixerBase.clientSync for the changed elements.
type fakeUnit struct {
	t   *testing.T
	srv *jrpctest.Server

	mu       sync.Mutex
	order    []string
	elements map[string]map[string]any
	files    []string
	current  string
	delays   []int
	peq      []any
	// perVariantPEQ models the real unit: each profile file (a profile, or its bypass version) keeps its own bands,
	// and selecting it brings them. Off (the default), one band list serves every profile.
	perVariantPEQ bool
	peqBy         map[string][]any

	failPEQWrite     bool // updateFilters answers an error and changes nothing
	failPEQReadBack  bool // the first getFilters after an updateFilters answers an error
	failPEQRead      bool // every getFilters answers an error while set
	peqReadBackArmed bool

	pushDelay     time.Duration // delay before pushes, to model the unit's ~0.3-0.8 s push latency
	getStateDelay time.Duration // getState snapshots at call time, then waits before replying (stale reply)
	// unmuteOnSource models the real unit after some source switches: it pushes Master Mute 0 to clients while the
	// ALSA control keeps holding 1 (API-MAP §3.4).
	unmuteOnSource time.Duration

	imported      []string      // profile documents received by importProfileData
	importDelay   time.Duration // the real unit took >5 s for an import while busy
	importRefusal string        // when set, importProfileData answers res:false with this message
	silentVolume  bool          // volume writes send no clientSync push (seen live after setup mode)
	silentSwitch  bool          // switch writes send no clientSync push (seen live for Master Mute)
	// staleControl models the unit on 2026-11-09: a Control write changes Mode (pushed) but the Control element
	// keeps reporting the previous source, on reads and pushes alike.
	staleControl bool
	// setupIgnored models a setup write the unit accepts and does nothing with: Mode never reaches calibration.
	setupIgnored bool
	// profileDoc, when set, is the profile every export (getDiagnosticData) returns, under the asked name; nil serves
	// the factory all-pass profile.
	profileDoc map[string]any
	exports    int // getDiagnosticData calls
	// profileDocs replaces the factory profile the export serves, per profile name.
	profileDocs map[string]map[string]any
	// dropVolumeAfterSwitch models the unit dropping volume writes sent right after a profile switch: that many
	// writes after each switch are acknowledged and change nothing.
	dropVolumeAfterSwitch int
	dropVolume            int
	failSwitch            int           // the next failSwitch profile switches are refused
	masterWrites          []float64     // every Master value written, in order
	volumeDelay           time.Duration // each volume write takes this long to answer
	// onMasterWrite, when set, is called with each Master write as it arrives, before the unit takes it and
	// answers: what a test does there happens while that write is in flight.
	onMasterWrite func(db float64)

	pushes sync.WaitGroup // in-flight push goroutines; drained before the server closes
	// pushMu orders goPush against the drain: a request the server is still handling as the test ends (the gateway's
	// last write, sent just before it stopped) must not Add to pushes while the cleanup Waits on them.
	pushMu  sync.Mutex
	drained bool
	// lastPush closes once the latest push has been answered: pushes go out one after the other, as the unit's do on
	// its one connection (each in a goroutine of its own, a loaded run delivered an earlier write's pushes after a
	// later write's).
	lastPush chan struct{}
	// pushCtx ends at the drain: a push the gateway will no longer answer is not waited for.
	pushCtx    context.Context
	pushCancel context.CancelFunc
}

func newFakeUnit(t *testing.T, without ...string) *fakeUnit {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "main-9001.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Calls []struct {
			Method   string `json:"method"`
			Response struct {
				Result json.RawMessage `json:"result"`
			} `json:"response"`
		} `json:"calls"`
	}
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	f := &fakeUnit{t: t, elements: map[string]map[string]any{}, current: "tweeter_protected_allpass.wav", delays: make([]int, 8), peq: []any{}}
	for _, c := range fx.Calls {
		switch c.Method {
		case "Mixer.getState":
			var s string
			var els []map[string]any
			if err := json.Unmarshal(c.Response.Result, &s); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(s), &els); err != nil {
				t.Fatal(err)
			}
			for _, e := range els {
				name := e["name"].(string)
				f.order = append(f.order, name)
				f.elements[name] = e
			}
		case "FilterManager.getFilterFileList":
			if err := json.Unmarshal(c.Response.Result, &f.files); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.files = append(f.files, "listening room.wav", "listening room_bypass.wav")

	methods := map[string]jrpctest.Method{
		"Mixer.getState":                              f.getState,
		"Mixer.getElementState":                       f.getElementState,
		"Mixer.setPlaybackChVolDBJSON":                f.setVolume,
		"Mixer.setPlaybackSwitchJSON":                 f.setSwitch,
		"Mixer.setSwitchJSON":                         f.setEnum,
		"FilterManager.getFilterFileList":             f.fileList,
		"FilterManager.getCurrentFilter":              f.currentFilter,
		"FilterManager.switchToFilter":                f.switchToFilter,
		"FilterManager.getCurrentProfileFirDelays":    f.getDelays,
		"FilterManager.setCurrentProfileChannelDelay": f.setDelay,
		"FilterManager.renameFilter":                  f.renameFilter,
		"FilterManager.duplicateFilter":               f.duplicateFilter,
		"FilterManager.deleteFilter":                  f.deleteFilter,
		"FilterManager.getDiagnosticData":             f.diagnostic,
		"FilterManager.getMeasuredData":               nothing,
		"FilterManager.getVerificationDataSize":       nothing,
		"FilterManager.getVerificationData":           nothing,
		"FilterManager.importProfileData":             f.importProfile,
		"ParaEQServer.getFilters":                     f.getPEQ,
		"ParaEQServer.updateFilters":                  f.setPEQ,
	}
	for _, m := range without {
		delete(methods, m)
	}
	f.srv = jrpctest.New(t, methods)
	f.pushCtx, f.pushCancel = context.WithCancel(context.Background())
	t.Cleanup(func() { // runs before the server's cleanup, so no push outlives the test
		f.pushMu.Lock()
		f.drained = true
		f.pushMu.Unlock()
		f.pushCancel()
		f.pushes.Wait()
	})
	return f
}

// goPush runs fn in its own goroutine, counted in pushes; once the test has ended it is dropped.
func (f *fakeUnit) goPush(fn func()) {
	f.pushMu.Lock()
	defer f.pushMu.Unlock()
	if f.drained {
		return
	}
	f.pushes.Add(1)
	go func() {
		defer f.pushes.Done()
		fn()
	}()
}

func nothing([]json.RawMessage) (any, error) { return nil, nil } // a profile without measurements

func (f *fakeUnit) URL() string { return f.srv.URL }

// push sends a server push pushDelay from now, after every push before it has been answered (the gateway applies
// a push before it answers it).
func (f *fakeUnit) push(method string, args ...any) {
	at := time.Now().Add(f.pushDelay)
	f.pushMu.Lock()
	defer f.pushMu.Unlock()
	if f.drained {
		return
	}
	prev, done := f.lastPush, make(chan struct{})
	f.lastPush = done
	f.pushes.Add(1)
	go func() {
		defer f.pushes.Done()
		defer close(done)
		if prev != nil {
			<-prev
		}
		time.Sleep(time.Until(at))
		ctx, cancel := context.WithTimeout(f.pushCtx, 5*time.Second) // the client may be gone
		defer cancel()
		_, _ = f.srv.Push(ctx, method, args...)
	}()
}

// settle waits until every push sent so far has been answered, so applied: the state the gateway shows is then the
// unit's word, with no report of an earlier change still on its way.
func (f *fakeUnit) settle() {
	f.pushMu.Lock()
	last := f.lastPush
	f.pushMu.Unlock()
	if last != nil {
		<-last
	}
}

func (f *fakeUnit) pushElement(name string) {
	f.mu.Lock()
	b, _ := json.Marshal(f.elements[name])
	f.mu.Unlock()
	f.push("MixerBase.clientSync", string(b))
}

func (f *fakeUnit) getState([]json.RawMessage) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	els := make([]any, 0, len(f.order))
	for _, n := range f.order {
		els = append(els, f.elements[n])
	}
	b, _ := json.Marshal(els)
	if f.getStateDelay > 0 {
		f.mu.Unlock()
		time.Sleep(f.getStateDelay)
		f.mu.Lock()
	}
	return string(b), nil
}

func (f *fakeUnit) getElementState(args []json.RawMessage) (any, error) {
	var name string
	_ = json.Unmarshal(args[0], &name)
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := json.Marshal(f.elements[name])
	return string(b), nil
}

func (f *fakeUnit) setVolume(args []json.RawMessage) (any, error) {
	f.mu.Lock()
	delay := f.volumeDelay
	f.mu.Unlock()
	time.Sleep(delay)
	var name string
	var ch int
	var db float64
	_ = json.Unmarshal(args[0], &name)
	_ = json.Unmarshal(args[1], &ch)
	_ = json.Unmarshal(args[2], &db)
	f.mu.Lock()
	arrived := f.onMasterWrite
	f.mu.Unlock()
	if arrived != nil && name == "Master" {
		arrived(db)
	}
	f.mu.Lock()
	e := f.elements[name]
	if e == nil {
		f.mu.Unlock()
		return nil, fmt.Errorf("no element %s", name)
	}
	if f.dropVolume > 0 {
		f.dropVolume--
		f.mu.Unlock()
		return fmt.Sprintf(`{"name":%q,"channel":%d,"val":%v}`, name, ch, db), nil
	}
	if name == "Master" {
		f.masterWrites = append(f.masterWrites, db)
	}
	vols := e["playbackVolumes"].([]any)
	v := vols[ch].(map[string]any)
	v["dB"] = db
	v["level"] = math.Round(255 + db*2)
	silent := f.silentVolume
	f.mu.Unlock()
	if !silent {
		f.pushElement(name)
	}
	return fmt.Sprintf(`{"name":%q,"channel":%d,"val":%v}`, name, ch, db), nil
}

func (f *fakeUnit) setSwitch(args []json.RawMessage) (any, error) {
	var name string
	var val int
	_ = json.Unmarshal(args[0], &name)
	_ = json.Unmarshal(args[1], &val)
	f.mu.Lock()
	e := f.elements[name]
	e["playbackVolumes"].([]any)[0].(map[string]any)["switch"] = val
	b, _ := json.Marshal(e)
	silent := f.silentSwitch
	f.mu.Unlock()
	if !silent {
		f.pushElement(name)
	}
	return string(b), nil
}

// controlEffects maps a Control index to the Mode / Digital / Analogue selections the unit would end up in.
var controlEffects = map[int][3]int{
	0: {2, -1, -1}, 1: {1, -1, 0}, 2: {0, 1, -1}, 3: {1, -1, 1}, 4: {3, -1, -1}, 5: {0, 2, -1}, 6: {1, -1, 3}, 7: {0, 0, -1}, 8: {0, 3, -1},
	9: {4, -1, -1}, 10: {0, 0, -1}, // setup mode on, off
}

func (f *fakeUnit) setEnum(args []json.RawMessage) (any, error) {
	var name string
	var idx int
	_ = json.Unmarshal(args[0], &name)
	_ = json.Unmarshal(args[1], &idx)
	if name != "Control" {
		return nil, fmt.Errorf("fake only supports Control, got %s", name)
	}
	eff := controlEffects[idx]
	f.mu.Lock()
	setSel := func(el string, v int) {
		if v >= 0 {
			f.elements[el]["enums"].([]any)[0].(map[string]any)["index"] = fmt.Sprint(v)
		}
	}
	if !f.staleControl {
		setSel("Control", idx)
	}
	if idx == 9 && f.setupIgnored {
		f.mu.Unlock()
		f.pushElement("Control")
		return nil, nil
	}
	if idx == 9 { // entering setup mode drops Master to -98 dB, without a push (as the real unit does)
		f.elements["Master"]["playbackVolumes"].([]any)[0].(map[string]any)["dB"] = -98.0
	}
	setSel("Mode", eff[0])
	setSel("Digital Input", eff[1])
	setSel("Analogue Input Selection", eff[2])
	f.mu.Unlock()
	for _, el := range []string{"Control", "Digital Input", "Analogue Input Selection", "Mode"} {
		f.pushElement(el)
	}
	if f.unmuteOnSource > 0 {
		b, _ := json.Marshal(map[string]any{"name": "Master Mute", "hasPlaybackSwitch": 1, "playbackVolumes": []any{map[string]any{"channel": 0, "switch": 0}}})
		f.goPush(func() {
			time.Sleep(f.unmuteOnSource)
			f.push("MixerBase.clientSync", string(b)) // the stored element still says 1
		})
	}
	return nil, nil
}

func (f *fakeUnit) fileList([]json.RawMessage) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.files...), nil
}

func (f *fakeUnit) currentFilter([]json.RawMessage) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current, nil
}

func (f *fakeUnit) switchToFilter(args []json.RawMessage) (any, error) {
	var file string
	_ = json.Unmarshal(args[0], &file)
	f.mu.Lock()
	if f.failSwitch > 0 { // the unit refuses this switch and changes nothing
		f.failSwitch--
		f.mu.Unlock()
		return map[string]any{"res": false, "msg": "busy"}, nil
	}
	found := false
	for _, x := range f.files {
		found = found || x == file
	}
	if found {
		if f.perVariantPEQ && file != f.current {
			if f.peqBy == nil {
				f.peqBy = map[string][]any{}
			}
			f.peqBy[f.current] = f.peq
			f.peq = f.peqBy[file]
			if f.peq == nil {
				f.peq = []any{}
			}
		}
		f.current = file
		f.dropVolume = f.dropVolumeAfterSwitch
	}
	f.mu.Unlock()
	if !found {
		return map[string]any{"res": false, "msg": "no such filter " + file}, nil
	}
	f.push("FilterManager.refreshProfile", file)
	return map[string]any{"res": true}, nil
}

func (f *fakeUnit) getDelays([]json.RawMessage) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := strings.TrimSuffix(strings.TrimSuffix(f.current, ".wav"), "_bypass")
	return map[string]any{"res": true, "msg": "ok", "profileName": name, "delayMap": append([]int(nil), f.delays...)}, nil
}

func (f *fakeUnit) setDelay(args []json.RawMessage) (any, error) {
	var ch, samples int
	_ = json.Unmarshal(args[0], &ch)
	_ = json.Unmarshal(args[1], &samples)
	f.mu.Lock()
	f.delays[ch] = samples
	f.mu.Unlock()
	return map[string]any{"res": true}, nil
}

func (f *fakeUnit) getPEQ([]json.RawMessage) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peqReadBackArmed {
		f.peqReadBackArmed = false
		return nil, &jrpctest.Error{Code: -1, Message: "read-back failed"}
	}
	if f.failPEQRead {
		return nil, &jrpctest.Error{Code: -1, Message: "read failed"}
	}
	return map[string]any{"id": "peq.global", "filters": f.peq}, nil
}

func (f *fakeUnit) setPEQ(args []json.RawMessage) (any, error) {
	var bands []any
	_ = json.Unmarshal(args[1], &bands)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPEQWrite {
		return nil, &jrpctest.Error{Code: -1, Message: "write refused"}
	}
	f.peq = bands
	f.peqReadBackArmed = f.failPEQReadBack
	return true, nil
}

// calls returns the recorded calls to method, each rendered as its JSON args.
func (f *fakeUnit) calls(method string) []string {
	var out []string
	for _, c := range f.srv.Calls() {
		if c.Method != method {
			continue
		}
		parts := make([]string, len(c.Args))
		for i, a := range c.Args {
			parts[i] = string(a)
		}
		out = append(out, "["+strings.Join(parts, ",")+"]")
	}
	return out
}

// renameFilter renames the files and then reports error -2, as the real unit does (API-MAP §4).
func (f *fakeUnit) renameFilter(args []json.RawMessage) (any, error) {
	var from, to string
	_ = json.Unmarshal(args[0], &from)
	_ = json.Unmarshal(args[1], &to)
	f.mu.Lock()
	for i, x := range f.files {
		if strings.HasPrefix(x, from+".") || strings.HasPrefix(x, from+"_bypass.") {
			f.files[i] = to + strings.TrimPrefix(x, from)
		}
	}
	f.mu.Unlock()
	return nil, &jrpctest.Error{Code: -2, Message: "error"}
}

// duplicateFilter copies a profile's files to "<name>-copy", the name the real unit picks (API-MAP: headphones →
// headphones-copy).
func (f *fakeUnit) duplicateFilter(args []json.RawMessage) (any, error) {
	var name string
	_ = json.Unmarshal(args[0], &name)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range append([]string(nil), f.files...) {
		if x == name+".wav" || x == name+"_bypass.wav" {
			f.files = append(f.files, name+"-copy"+strings.TrimPrefix(x, name))
		}
	}
	return map[string]any{"res": true, "msg": "ok"}, nil
}

// deleteFilter removes a profile's files.
func (f *fakeUnit) deleteFilter(args []json.RawMessage) (any, error) {
	var name string
	_ = json.Unmarshal(args[0], &name)
	f.mu.Lock()
	defer f.mu.Unlock()
	var keep []string
	for _, x := range f.files {
		if x != name+".wav" && x != name+"_bypass.wav" {
			keep = append(keep, x)
		}
	}
	f.files = keep
	return map[string]any{"res": true, "msg": "ok"}, nil
}

// diagnostic serves the live-exported factory profile under any name.
func (f *fakeUnit) diagnostic(args []json.RawMessage) (any, error) {
	var name string
	_ = json.Unmarshal(args[0], &name)
	f.mu.Lock()
	f.exports++
	doc, perName := f.profileDocs[name]
	if !perName {
		doc = f.profileDoc
	}
	f.mu.Unlock()
	if doc != nil {
		p := map[string]any{}
		for k, v := range doc {
			p[k] = v
		}
		p["profileName"] = name
		out, _ := json.Marshal(p)
		return string(out), nil
	}
	b := firtest.Profile()
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	p["profileName"] = name
	out, _ := json.Marshal(p)
	return string(out), nil
}

// importProfile behaves like the unit (API-MAP §4.3): it writes the profile and a generated bypass.
func (f *fakeUnit) importProfile(args []json.RawMessage) (any, error) {
	time.Sleep(f.importDelay)
	var text string
	_ = json.Unmarshal(args[0], &text)
	var p struct {
		ProfileName string `json:"profileName"`
	}
	if err := json.Unmarshal([]byte(text), &p); err != nil {
		return map[string]any{"res": false, "msg": "bad json"}, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.importRefusal != "" {
		return map[string]any{"res": false, "msg": f.importRefusal}, nil
	}
	for _, x := range f.files {
		if x == p.ProfileName+".wav" {
			return map[string]any{"duplicate": true}, nil
		}
	}
	f.imported = append(f.imported, text)
	f.files = append(f.files, p.ProfileName+".wav", p.ProfileName+"_bypass.wav")
	return map[string]any{"res": true, "msg": "Imported profile: " + p.ProfileName, "profileName": p.ProfileName}, nil
}

// writes is every Master value written so far, in order.
func (f *fakeUnit) writes() []float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]float64(nil), f.masterWrites...)
}

// masterDB is the unit's Master as it holds it.
func (f *fakeUnit) masterDB() float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.elements["Master"]["playbackVolumes"].([]any)[0].(map[string]any)["dB"].(float64)
}

// externalVolume sets Master as something other than the gateway would (Volumio applying its own volume), and
// pushes it.
func (f *fakeUnit) externalVolume(db float64) {
	f.mu.Lock()
	v := f.elements["Master"]["playbackVolumes"].([]any)[0].(map[string]any)
	v["dB"] = db
	v["level"] = math.Round(255 + db*2)
	f.mu.Unlock()
	f.pushElement("Master")
}
