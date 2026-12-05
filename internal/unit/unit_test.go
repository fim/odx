package unit_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/fir/firtest"
	"github.com/fim/odx/internal/unit"
)

// fixture returns the result of the first recorded call to method in fixtures/<file>.
func fixture(t *testing.T, file, method string, nth int) json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", file))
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
	seen := 0
	for _, c := range fx.Calls {
		if c.Method == method {
			if seen == nth {
				return c.Response.Result
			}
			seen++
		}
	}
	t.Fatalf("no call %d to %s in %s", nth, method, file)
	return nil
}

func recordedState(t *testing.T) []unit.Element {
	t.Helper()
	els, err := unit.ParseState(fixture(t, "main-9001.json", "Mixer.getState", 0))
	if err != nil {
		t.Fatal(err)
	}
	return els
}

func find(t *testing.T, els []unit.Element, name string) unit.Element {
	t.Helper()
	for _, e := range els {
		if e.Name == name {
			return e
		}
	}
	t.Fatalf("element %q not found", name)
	return unit.Element{}
}

func TestParseStateRecorded(t *testing.T) {
	els := recordedState(t)
	if len(els) != 53 {
		t.Fatalf("got %d elements, want 53", len(els))
	}
	m := find(t, els, "Master")
	if !m.HasPlaybackVolume || m.IsEnum || len(m.Channels) != 1 || *m.Channels[0].DB != -32.5 {
		t.Fatalf("Master = %+v", m)
	}
	if m.MinDB != -127.5 || m.MaxDB != 0 {
		t.Fatalf("Master range = %v..%v", m.MinDB, m.MaxDB)
	}
	mute := find(t, els, "Master Mute")
	if !mute.HasPlaybackSwitch || *mute.Channels[0].Switch != 0 {
		t.Fatalf("Master Mute = %+v", mute)
	}
	mode := find(t, els, "Mode")
	if !mode.IsEnum || mode.Enum.Selected != 0 || mode.Enum.Items[2] != "Audio Streaming" || len(mode.Enum.Items) != 5 {
		t.Fatalf("Mode = %+v", mode.Enum)
	}
	ctl := find(t, els, "Control")
	if ctl.Enum.Items[10] != "EXIT SPEAKER CALIBRATION" || ctl.Enum.Selected != 10 {
		t.Fatalf("Control = %+v", ctl.Enum)
	}
}

func TestParsePushedElementCompactForm(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "write-volume.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Pushes []struct {
			Push struct {
				Method string `json:"method"`
				Params struct {
					Args []json.RawMessage `json:"args"`
				} `json:"params"`
			} `json:"push"`
		} `json:"pushes"`
	}
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	e, err := unit.ParseElement(fx.Pushes[0].Push.Params.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if e.Name != "Master" || *e.Channels[0].DB != -32 {
		t.Fatalf("pushed Master = %+v", e)
	}
}

func TestStateFromRecordedMixer(t *testing.T) {
	var s unit.State
	for _, e := range recordedState(t) {
		s.Apply(e)
	}
	if s.VolumeDB != -32.5 || s.Muted {
		t.Fatalf("volume %v muted %v", s.VolumeDB, s.Muted)
	}
	if s.Source != unit.Optical1 {
		t.Fatalf("source = %q, want optical1", s.Source)
	}
	if s.Trims[0].DB != 0 || s.Trims[7].Muted || s.Trims[3].Inverted {
		t.Fatalf("trims = %+v", s.Trims)
	}
}

func TestApplyReportsChange(t *testing.T) {
	var s unit.State
	els := recordedState(t)
	for _, e := range els {
		s.Apply(e)
	}
	m := find(t, els, "Master")
	if s.Apply(m) {
		t.Fatal("re-applying identical Master reported a change")
	}
	db := -20.0
	m.Channels = []unit.Channel{{Channel: 0, DB: &db}}
	if !s.Apply(m) || s.VolumeDB != -20 {
		t.Fatalf("volume change not applied: %v", s.VolumeDB)
	}
}

func TestCurrentSourceMapping(t *testing.T) {
	cases := []struct {
		mode, digital, analogue int
		want                    unit.Source
	}{
		{0, 0, 0, unit.Optical1}, {0, 1, 0, unit.Optical2}, {0, 2, 0, unit.Coax}, {0, 3, 0, unit.AES},
		{1, 0, 0, unit.RCA}, {1, 0, 1, unit.XLR}, {1, 0, 3, unit.Phono},
		{2, 0, 0, unit.Streaming}, {3, 0, 0, unit.USB}, {4, 0, 0, unit.Setup},
	}
	for _, c := range cases {
		if got := unit.SourceFrom(c.mode, c.digital, c.analogue); got != c.want {
			t.Errorf("SourceFrom(%d,%d,%d) = %q, want %q", c.mode, c.digital, c.analogue, got, c.want)
		}
	}
}

// After leaving setup the firmware can keep Mode at 4 ("Speaker Calibration") while playing the source Control last
// selected (seen 2026-10-20 and 2026-11-08). Control is then the truth.
func TestSourceFollowsControlWhenModeIsStuckInCalibration(t *testing.T) {
	enum := func(name string, sel int) unit.Element {
		return unit.Element{Name: name, IsEnum: true, Enum: unit.Enum{Selected: sel}}
	}
	cases := []struct {
		name          string
		mode, control int
		want          unit.Source
	}{
		{"source picked after setup", 4, 7, unit.Optical1},
		{"streaming picked after setup", 4, 0, unit.Streaming},
		{"setup entered", 4, 9, unit.Setup},
		{"exit sent but mode not cleared", 4, 10, unit.Setup},
		{"normal mode ignores control", 0, 9, unit.Optical1},
	}
	for _, c := range cases {
		var s unit.State
		s.Apply(enum("Control", c.control))
		s.Apply(enum("Mode", c.mode))
		if s.Source != c.want {
			t.Errorf("%s: Mode %d Control %d gave %q, want %q", c.name, c.mode, c.control, s.Source, c.want)
		}
	}
}

func TestParseSourceAcceptsAliases(t *testing.T) {
	for in, want := range map[string]unit.Source{
		"optical1": unit.Optical1, "opt1": unit.Optical1, "Optical 1": unit.Optical1, "aes": unit.AES, "AES-3": unit.AES,
		"stream": unit.Streaming, "streaming": unit.Streaming, "usb": unit.USB, "xlr": unit.XLR, "coax": unit.Coax,
	} {
		got, err := unit.ParseSource(in)
		if err != nil || got != want {
			t.Errorf("ParseSource(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"setup", "calibration", "hdmi", ""} {
		if _, err := unit.ParseSource(bad); err == nil {
			t.Errorf("ParseSource(%q) accepted", bad)
		}
	}
}

func TestQuantizeDB(t *testing.T) {
	for in, want := range map[float64]float64{-32.3: -32.5, -32.26: -32.5, -32.24: -32, 0.4: 0, -200: -127.5, 3: 0} {
		if got := unit.QuantizeDB(in, -127.5, 0); got != want {
			t.Errorf("QuantizeDB(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestParseProfiles(t *testing.T) {
	var files []string
	if err := json.Unmarshal(fixture(t, "main-9001.json", "FilterManager.getFilterFileList", 0), &files); err != nil {
		t.Fatal(err)
	}
	files = append(files, "listening room.wav", "listening room_bypass.wav")
	ps := unit.ParseProfiles(files)
	var names []string
	for _, p := range ps {
		names = append(names, p.Name)
	}
	if !reflect.DeepEqual(names, []string{"headphones", "listening room", "tweeter_protected_allpass"}) {
		t.Fatalf("profiles = %v", names)
	}
	if !ps[1].HasBypass || ps[0].HasBypass || !ps[0].BuiltIn || ps[1].BuiltIn {
		t.Fatalf("flags = %+v", ps)
	}
}

func TestParseCurrentFilter(t *testing.T) {
	for in, want := range map[string]struct {
		name   string
		bypass bool
	}{
		"tweeter_protected_allpass.wav": {"tweeter_protected_allpass", false},
		"listening room_bypass.wav":     {"listening room", true},
	} {
		n, b := unit.ParseCurrentFilter(in)
		if n != want.name || b != want.bypass {
			t.Errorf("ParseCurrentFilter(%q) = %q,%v", in, n, b)
		}
	}
}

func TestValidProfileName(t *testing.T) {
	for _, ok := range []string{"listening room", "a-b_c 2", "ab"} {
		if err := unit.ValidProfileName(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"a", "x/y", "foo_bypass", "fir", "headphones", "tweeter_protected_allpass", "é"} {
		if err := unit.ValidProfileName(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// fakeCaller records calls and answers from a table.
type fakeCaller struct {
	calls   []string
	answers map[string]any
}

func (f *fakeCaller) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	if args == nil {
		args = []any{}
	}
	a, _ := json.Marshal(args)
	f.calls = append(f.calls, method+string(a))
	if v, ok := f.answers[method]; ok {
		if err, ok := v.(error); ok {
			return nil, err
		}
		b, _ := json.Marshal(v)
		return b, nil
	}
	return json.RawMessage(`null`), nil
}

func TestSetVolumeQuantizesAndEnforcesCeiling(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{"Mixer.setPlaybackChVolDBJSON": `{"name":"Master","channel":0,"val":-32}`}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	got, err := c.SetVolume(context.Background(), -32.2)
	if err != nil || got != -32 {
		t.Fatalf("SetVolume = %v, %v", got, err)
	}
	if f.calls[0] != `Mixer.setPlaybackChVolDBJSON["Master",0,-32]` {
		t.Fatalf("call = %s", f.calls[0])
	}
	if _, err := c.SetVolume(context.Background(), -5); !errors.Is(err, unit.ErrAboveCeiling) {
		t.Fatalf("above ceiling: err = %v", err)
	}
	if len(f.calls) != 1 {
		t.Fatal("a refused volume was sent")
	}
}

func TestSetMuteAndSource(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	ctx := context.Background()
	if err := c.SetMute(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	if err := c.SetSource(ctx, unit.Optical1); err != nil {
		t.Fatal(err)
	}
	if err := c.SetSource(ctx, unit.Setup); err == nil {
		t.Fatal("setup source accepted")
	}
	want := []string{`Mixer.getElementState["Master Mute"]`, `Mixer.setPlaybackSwitchJSON["Master Mute",1]`, `Mixer.setSwitchJSON["Control",7]`}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls = %v", f.calls)
	}
}

func TestTrimsAndDelays(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{
		"FilterManager.setCurrentProfileChannelDelay": map[string]any{"res": true},
		"FilterManager.getCurrentProfileFirDelays":    map[string]any{"res": true, "msg": "ok", "profileName": "p", "delayMap": []int{0, 1, 2, 3, 4, 5, 6, 7}},
	}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	ctx := context.Background()
	if _, err := c.SetTrim(ctx, 3, 1.3); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetTrim(ctx, 8, 0); err == nil {
		t.Fatal("channel 8 accepted")
	}
	if _, err := c.SetTrim(ctx, 0, 13); err == nil {
		t.Fatal("+13 dB trim accepted")
	}
	if err := c.SetTrimMute(ctx, 2, true); err != nil {
		t.Fatal(err)
	}
	if err := c.SetTrimInvert(ctx, 2, false); err != nil {
		t.Fatal(err)
	}
	if err := c.SetDelay(ctx, 1, 48); err != nil {
		t.Fatal(err)
	}
	if err := c.SetDelay(ctx, 1, 48001); err == nil {
		t.Fatal("delay above 48000 accepted")
	}
	d, err := c.Delays(ctx)
	if err != nil || d[7] != 7 {
		t.Fatalf("delays = %v, %v", d, err)
	}
	want := []string{
		`Mixer.setPlaybackChVolDBJSON["Gain 3",0,1.5]`,
		`Mixer.setPlaybackSwitchJSON["Gain 2 Mute",1]`,
		`Mixer.setPlaybackSwitchJSON["Gain 2 Invert",0]`,
		`FilterManager.setCurrentProfileChannelDelay[1,48]`,
		`FilterManager.getCurrentProfileFirDelays[]`,
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls =\n%s", strings.Join(f.calls, "\n"))
	}
}

func TestProfileOperations(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{
		"FilterManager.switchToFilter":  map[string]any{"res": true},
		"FilterManager.deleteFilter":    map[string]any{"res": false, "msg": "not found"},
		"FilterManager.renameFilter":    map[string]any{"res": true},
		"FilterManager.duplicateFilter": map[string]any{"res": true},
	}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	ctx := context.Background()
	if err := c.SelectProfile(ctx, "listening room", true); err != nil {
		t.Fatal(err)
	}
	if err := c.RenameProfile(ctx, "listening room", "lounge"); err != nil {
		t.Fatal(err)
	}
	if err := c.RenameProfile(ctx, "lounge", "x/y"); err == nil {
		t.Fatal("invalid new name accepted")
	}
	if err := c.DeleteProfile(ctx, "headphones"); err == nil {
		t.Fatal("built-in profile deletion accepted")
	}
	if err := c.DeleteProfile(ctx, "lounge"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("res:false not surfaced: %v", err)
	}
	if err := c.DuplicateProfile(ctx, "lounge"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`FilterManager.switchToFilter["listening room_bypass.wav"]`,
		`FilterManager.renameFilter["listening room","lounge"]`,
		`FilterManager.deleteFilter["lounge"]`,
		`FilterManager.duplicateFilter["lounge"]`,
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls =\n%s", strings.Join(f.calls, "\n"))
	}
}

func TestPEQ(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{
		"ParaEQServer.getFilters": map[string]any{"id": "peq.global", "filters": []map[string]any{{"type": "BPF", "Fc": 100.0, "dB": -3.0, "Q": 2.0, "id": 0, "channel": "L"}}},
	}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	ctx := context.Background()
	bands, err := c.PEQ(ctx)
	if err != nil || len(bands) != 1 || bands[0].Fc != 100 || bands[0].Channel != "L" {
		t.Fatalf("PEQ = %+v, %v", bands, err)
	}
	err = c.SetPEQ(ctx, []unit.Band{{Fc: 1000, DB: 2, Q: 1}, {Fc: 50, DB: -4, Q: 0.7, Channel: "R"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.calls[1]; got != `ParaEQServer.updateFilters["peq.global",[{"type":"BPF","Fc":1000,"dB":2,"Q":1,"id":0},{"type":"BPF","Fc":50,"dB":-4,"Q":0.7,"id":1,"channel":"R"}]]` {
		t.Fatalf("update = %s", got)
	}
	for _, bad := range [][]unit.Band{{{Fc: 5, DB: 0, Q: 1}}, {{Fc: 100, DB: 30, Q: 1}}, {{Fc: 100, DB: 0, Q: 0}}, {{Fc: 100, DB: 0, Q: 1, Channel: "X"}}} {
		if err := c.SetPEQ(ctx, bad); err == nil {
			t.Errorf("invalid band accepted: %+v", bad)
		}
	}
}

// Another client (2026-11-10, live) left bands whose id is a string; values may come as strings too. Reading must
// not fail on either, or every EQ write's read-back fails and the gateway shows no bands.
func TestPEQReadsStringIDsAndNumbers(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{
		"ParaEQServer.getFilters": map[string]any{"id": "peq.global", "filters": []map[string]any{
			{"type": "BPF", "Fc": "72", "dB": "-8", "Q": "6.3", "id": "0", "channel": "L"},
			{"type": "BPF", "Fc": 39.0, "dB": -8.0, "Q": 4.3, "id": "peq-1", "channel": "ST"},
		}},
	}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	bands, err := c.PEQ(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []unit.Band{{Fc: 72, DB: -8, Q: 6.3, Channel: "L"}, {Fc: 39, DB: -8, Q: 4.3}}
	if !reflect.DeepEqual(bands, want) {
		t.Fatalf("PEQ = %+v, want %+v", bands, want)
	}
}

func TestErrorKinds(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{"FilterManager.deleteFilter": map[string]any{"res": false, "msg": "busy"}}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	ctx := context.Background()
	if _, err := c.SetTrim(ctx, 9, 0); !errors.Is(err, unit.ErrInvalid) {
		t.Errorf("bad channel: %v", err)
	}
	if _, err := unit.ParseSource("hdmi"); !errors.Is(err, unit.ErrInvalid) {
		t.Errorf("bad source: %v", err)
	}
	if err := c.DeleteProfile(ctx, "x1"); !errors.Is(err, unit.ErrRefused) {
		t.Errorf("res:false: %v", err)
	}
}

func TestProfileOpsRejectUnsafeNames(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	ctx := context.Background()
	for _, name := range []string{"", "../x", "a/b", "fir", "x_bypass"} {
		if err := c.DeleteProfile(ctx, name); !errors.Is(err, unit.ErrInvalid) {
			t.Errorf("delete %q: %v", name, err)
		}
		if err := c.DuplicateProfile(ctx, name); !errors.Is(err, unit.ErrInvalid) {
			t.Errorf("duplicate %q: %v", name, err)
		}
		if err := c.RenameProfile(ctx, name, "fine name"); !errors.Is(err, unit.ErrInvalid) {
			t.Errorf("rename from %q: %v", name, err)
		}
	}
	for _, name := range []string{"", "../x", "x_bypass"} {
		if err := c.SelectProfile(ctx, name, false); !errors.Is(err, unit.ErrInvalid) {
			t.Errorf("select %q: %v", name, err)
		}
	}
	// Built-ins can still be selected and duplicated.
	if err := c.SelectProfile(ctx, "headphones", false); err != nil {
		t.Error(err)
	}
	if err := c.DuplicateProfile(ctx, "tweeter_protected_allpass"); err != nil {
		t.Error(err)
	}
	if len(f.calls) != 2 {
		t.Fatalf("unsafe names reached the unit: %v", f.calls)
	}
}

func TestNaNCeilingRefusesEverything(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: math.NaN()})
	if _, err := c.SetVolume(context.Background(), -60); !errors.Is(err, unit.ErrAboveCeiling) {
		t.Fatalf("NaN ceiling: %v", err)
	}
	if err := (unit.Limits{MaxVolumeDB: math.NaN()}).Validate(); err == nil {
		t.Fatal("NaN limit validated")
	}
	if err := (unit.Limits{MaxVolumeDB: 1}).Validate(); err == nil {
		t.Fatal("positive limit validated")
	}
	if err := (unit.Limits{MaxVolumeDB: -10}).Validate(); err != nil {
		t.Fatal(err)
	}
}

// After a source switch the unit reports Master Mute 0 while ALSA still holds 1, so writing 1 changes nothing.
// SetMute kicks (0 then 1) only in exactly that case: reported unmuted, stored muted, asked to mute.
func TestSetMuteKicksOnlyAStaleMute(t *testing.T) {
	stored := func(v int) string {
		return fmt.Sprintf(`{"name":"Master Mute","hasPlaybackSwitch":1,"playbackVolumes":[{"channel":0,"switch":%d}]}`, v)
	}
	cases := []struct {
		name     string
		reported bool
		stored   int
		target   bool
		want     []string
	}{
		{"stale: reported unmuted, ALSA muted", false, 1, true, []string{
			`Mixer.getElementState["Master Mute"]`, `Mixer.setPlaybackSwitchJSON["Master Mute",0]`, `Mixer.setPlaybackSwitchJSON["Master Mute",1]`}},
		{"genuinely muted: no blip", true, 1, true, []string{`Mixer.setPlaybackSwitchJSON["Master Mute",1]`}},
		{"ordinary mute", false, 0, true, []string{`Mixer.getElementState["Master Mute"]`, `Mixer.setPlaybackSwitchJSON["Master Mute",1]`}},
		{"unmute never kicks", true, 1, false, []string{`Mixer.setPlaybackSwitchJSON["Master Mute",0]`}},
	}
	for _, tc := range cases {
		f := &fakeCaller{answers: map[string]any{"Mixer.getElementState": stored(tc.stored)}}
		c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
		if err := c.SetMute(context.Background(), tc.target, tc.reported); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(f.calls, tc.want) {
			t.Errorf("%s: calls =\n%s", tc.name, strings.Join(f.calls, "\n"))
		}
	}
}

func TestKickFinishesEvenIfTheRequestIsCancelled(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{
		"Mixer.getElementState": `{"name":"Master Mute","hasPlaybackSwitch":1,"playbackVolumes":[{"channel":0,"switch":1}]}`,
	}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond) // expires inside the 50 ms gap
	defer cancel()
	_ = c.SetMute(ctx, true, false)
	if last := f.calls[len(f.calls)-1]; last != `Mixer.setPlaybackSwitchJSON["Master Mute",1]` {
		t.Fatalf("kick left the unit in the opposite state; calls = %v", f.calls)
	}
}

func TestChannelSwitchesAreSingleWrites(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	_ = c.SetTrimMute(context.Background(), 2, true)
	_ = c.SetTrimInvert(context.Background(), 3, false)
	want := []string{`Mixer.setPlaybackSwitchJSON["Gain 2 Mute",1]`, `Mixer.setPlaybackSwitchJSON["Gain 3 Invert",0]`}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls = %v", f.calls)
	}
}

func factoryProfile(t *testing.T) map[string]any {
	t.Helper()
	b := firtest.Profile()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestExportProfileAppliesTheStockTransform(t *testing.T) {
	diag := factoryProfile(t)
	diag["measuredData"] = map[string]any{"big": true}
	diag["verificationData"] = map[string]any{"activeRoomMeasurementMode": "reference", "referenceVerificationData": "x"}
	raw, _ := json.Marshal(diag)
	f := &fakeCaller{answers: map[string]any{"FilterManager.getDiagnosticData": string(raw)}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	exported, err := c.ExportProfile(context.Background(), "tweeter_protected_allpass")
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]any // compare as the JSON the user downloads
	b, _ := json.Marshal(exported)
	_ = json.Unmarshal(b, &p)
	if p["schemaVersion"] != float64(1) || p["exportType"] != "deqx-profile" || p["measuredData"] != nil || p["verificationData"] != nil {
		t.Fatalf("transform not applied: keys %v", keys(p))
	}
	if p["activeRoomMeasurementMode"] != "reference" || p["referenceVerificationData"] != "x" {
		t.Fatalf("verification fields not lifted: %v", p)
	}
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestImportProfileChecksThenImports(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{"FilterManager.importProfileData": map[string]any{"res": true, "msg": "Imported profile: lounge", "profileName": "lounge"}}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	p := factoryProfile(t)
	if err := c.ImportProfile(context.Background(), p, "lounge", fir.DefaultRules()); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || !strings.HasPrefix(f.calls[0], `FilterManager.importProfileData["`) {
		t.Fatalf("calls = %v", f.calls)
	}
	var sent []string
	_ = json.Unmarshal([]byte(strings.TrimPrefix(f.calls[0], "FilterManager.importProfileData")), &sent)
	var doc map[string]any
	_ = json.Unmarshal([]byte(sent[0]), &doc)
	if doc["profileName"] != "lounge" || doc["schemaVersion"] != float64(1) || doc["exportType"] != "deqx-profile" {
		t.Fatalf("sent profileName=%v schema=%v type=%v", doc["profileName"], doc["schemaVersion"], doc["exportType"])
	}
}

func TestImportProfileRefusesUnsafeOrInvalid(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	ctx := context.Background()

	if err := c.ImportProfile(ctx, factoryProfile(t), "headphones", fir.DefaultRules()); !errors.Is(err, unit.ErrInvalid) {
		t.Errorf("reserved name: %v", err)
	}
	noFir := factoryProfile(t)
	delete(noFir, "fir")
	if err := c.ImportProfile(ctx, noFir, "lounge", fir.DefaultRules()); !errors.Is(err, unit.ErrInvalid) {
		t.Errorf("missing fir.wav: %v", err)
	}
	// Full-range tweeter: channel 7 replaced by channel 0's pass-through.
	p := factoryProfile(t)
	raw, _ := base64.StdEncoding.DecodeString(p["fir"].(map[string]any)["wav"].(string))
	ff, _ := fir.Parse(raw)
	copy(ff.Channels[7], ff.Channels[0])
	p["fir"] = map[string]any{"wav": base64.StdEncoding.EncodeToString(ff.Encode())}
	err := c.ImportProfile(ctx, p, "lounge", fir.DefaultRules())
	if !errors.Is(err, unit.ErrInvalid) || !strings.Contains(err.Error(), "high R") {
		t.Errorf("full-range tweeter: %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("refused imports reached the unit: %v", f.calls)
	}
}

func TestImportProfileSurfacesRefusal(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{"FilterManager.importProfileData": map[string]any{"duplicate": true, "msg": "exists"}}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	if err := c.ImportProfile(context.Background(), factoryProfile(t), "lounge", fir.DefaultRules()); !errors.Is(err, unit.ErrRefused) {
		t.Fatalf("duplicate answer: %v", err)
	}
}

func withFullRangeHigh(t *testing.T, wav string) string {
	t.Helper()
	raw, _ := base64.StdEncoding.DecodeString(wav)
	ff, _ := fir.Parse(raw)
	copy(ff.Channels[6], ff.Channels[0])
	return base64.StdEncoding.EncodeToString(ff.Encode())
}

func TestValidateImportChecksEverythingTheDocumentCarries(t *testing.T) {
	rules := fir.DefaultRules()
	if _, err := unit.ValidateImport(factoryProfile(t), "lounge", rules); err != nil {
		t.Fatalf("factory profile refused: %v", err)
	}
	cases := map[string]func(p map[string]any){
		"bypass": func(p map[string]any) {
			wav := p["fir"].(map[string]any)["wav"].(string)
			p["firBypass"] = map[string]any{"wav": withFullRangeHigh(t, wav)}
		},
		"PEQ band": func(p map[string]any) {
			p["peq"] = map[string]any{"id": "peq.global", "filters": []any{map[string]any{"type": "BPF", "Fc": 100.0, "dB": 40.0, "Q": 1.0}}}
		},
		"PEQ format": func(p map[string]any) { p["peq"] = map[string]any{"something": "else"} },
		"Master": func(p map[string]any) {
			p["mixerAlsa"] = p["mixerAlsa"].(string) + "\n\tcontrol.99 {\n\t\tiface MIXER\n\t\tname 'Master'\n\t\tvalue 255\n\t}\n"
		},
		"Gain 0 Volume": func(p map[string]any) {
			p["mixerAlsa"] = strings.Replace(p["mixerAlsa"].(string), "name 'Gain 0 Volume'\n\t\tvalue 24", "name 'Gain 0 Volume'\n\t\tvalue 60", 1)
		},
		"firDelays": func(p map[string]any) { p["firDelays"] = []any{0.0, 50000.0, 0.0, 0.0, 0.0, 0.0, 0.0, 0.0} },
	}
	for want, mutate := range cases {
		p := factoryProfile(t)
		mutate(p)
		_, err := unit.ValidateImport(p, "lounge", rules)
		if !errors.Is(err, unit.ErrInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", want, err)
		}
	}
	ok := factoryProfile(t)
	ok["peq"] = map[string]any{"id": "peq.global", "filters": []any{map[string]any{"type": "BPF", "Fc": 100.0, "dB": -3.0, "Q": 1.0, "channel": "L"}}}
	if _, err := unit.ValidateImport(ok, "lounge", rules); err != nil {
		t.Errorf("valid PEQ refused: %v", err)
	}
}

func TestMeasurementsNullWhenAbsent(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	m, err := c.Measurements(context.Background(), "headphones")
	if err != nil {
		t.Fatal(err)
	}
	if m.Measured != nil || m.Verification != nil {
		t.Fatalf("got %+v", m)
	}
}

// chunkCaller serves a large verification document in chunks, as the unit does above 1 MB.
type chunkCaller struct {
	doc        string
	calls      []string
	neverEmpty bool
	sizeAsText bool
}

func (c *chunkCaller) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	c.calls = append(c.calls, method)
	switch method {
	case "FilterManager.getMeasuredData":
		return json.RawMessage(`"{\"h\":[1,2,3]}"`), nil
	case "FilterManager.getVerificationDataSize":
		if c.sizeAsText {
			return json.Marshal(fmt.Sprint(len(c.doc))) // the unit wraps many results in strings
		}
		return json.Marshal(len(c.doc))
	case "FilterManager.getVerificationDataChunk":
		off, n := args[1].(int), args[2].(int)
		if off >= len(c.doc) {
			if c.neverEmpty {
				return json.Marshal("x") // a firmware that clamps the offset instead of ending
			}
			return json.Marshal("")
		}
		return json.Marshal(c.doc[off:min(off+n, len(c.doc))])
	case "FilterManager.getVerificationData":
		return nil, errors.New("must not fetch a large document in one call")
	}
	return json.RawMessage(`null`), nil
}

func TestLargeVerificationDataIsFetchedInChunks(t *testing.T) {
	big := `{"impulse":[` + strings.Repeat("0.5,", 400000) + `1]}` // ~1.6 MB
	cc := &chunkCaller{doc: big}
	c := unit.NewClient(cc, unit.Limits{MaxVolumeDB: -10})
	m, err := c.Measurements(context.Background(), "lounge")
	if err != nil {
		t.Fatal(err)
	}
	if string(m.Measured) != `{"h":[1,2,3]}` {
		t.Fatalf("measured = %s", m.Measured)
	}
	if string(m.Verification) != big {
		t.Fatalf("verification reassembled wrong: %d bytes, want %d", len(m.Verification), len(big))
	}
}

func TestSetupModeUsesTheCalibrationControlItems(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	if err := c.SetSetupMode(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if err := c.SetSetupMode(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	want := []string{`Mixer.setSwitchJSON["Control",9]`, `Mixer.setSwitchJSON["Control",10]`}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls = %v", f.calls)
	}
	if err := c.SetSource(context.Background(), unit.Setup); err == nil {
		t.Fatal("setup reachable through SetSource")
	}
}

func TestChunkedReadStopsAtTheReportedSize(t *testing.T) {
	big := `{"impulse":[` + strings.Repeat("0.5,", 400000) + `1]}`
	cc := &chunkCaller{doc: big, neverEmpty: true, sizeAsText: true}
	c := unit.NewClient(cc, unit.Limits{MaxVolumeDB: -10})
	m, err := c.Measurements(context.Background(), "lounge")
	if err != nil {
		t.Fatal(err)
	}
	if string(m.Verification) != big {
		t.Fatalf("reassembled %d bytes, want %d", len(m.Verification), len(big))
	}
	n := 0
	for _, call := range cc.calls {
		if call == "FilterManager.getVerificationDataChunk" {
			n++
		}
	}
	if want := (len(big) + 131071) / 131072; n != want {
		t.Fatalf("%d chunk calls, want %d", n, want)
	}
}

// The PEQ limits are published (GET /api/peq/limits) so the EQ designer can check bands before sending them; the
// published values must be the ones ValidateBands enforces, edges included.
func TestPEQLimitsAreTheOnesValidateBandsEnforces(t *testing.T) {
	l := unit.PEQBandLimits
	if l.FcMinHz != 10 || l.FcMaxHz != 24000 || l.GainMinDB != -24 || l.GainMaxDB != 24 || l.QMin != 0.1 || l.QMax != 30 {
		t.Fatalf("limits %+v", l)
	}
	if !reflect.DeepEqual(l.Channels, []string{"", "L", "R"}) {
		t.Fatalf("channels %v", l.Channels)
	}
	ok := unit.Band{Fc: 1000, DB: 0, Q: 1}
	edges := []unit.Band{
		{Fc: l.FcMinHz, DB: 0, Q: 1}, {Fc: l.FcMaxHz, DB: 0, Q: 1},
		{Fc: 1000, DB: l.GainMinDB, Q: 1}, {Fc: 1000, DB: l.GainMaxDB, Q: 1},
		{Fc: 1000, DB: 0, Q: l.QMin}, {Fc: 1000, DB: 0, Q: l.QMax},
	}
	for _, ch := range l.Channels {
		edges = append(edges, unit.Band{Fc: 1000, DB: 0, Q: 1, Channel: ch})
	}
	if err := unit.ValidateBands(append(edges, ok)); err != nil {
		t.Fatalf("a band on the limits was refused: %v", err)
	}
	for _, b := range []unit.Band{
		{Fc: l.FcMinHz - 0.1, DB: 0, Q: 1}, {Fc: l.FcMaxHz + 0.1, DB: 0, Q: 1},
		{Fc: 1000, DB: l.GainMinDB - 0.1, Q: 1}, {Fc: 1000, DB: l.GainMaxDB + 0.1, Q: 1},
		{Fc: 1000, DB: 0, Q: l.QMin - 0.01}, {Fc: 1000, DB: 0, Q: l.QMax + 0.01},
		{Fc: 1000, DB: 0, Q: 1, Channel: "C"},
	} {
		if err := unit.ValidateBands([]unit.Band{ok, b}); !errors.Is(err, unit.ErrInvalid) {
			t.Errorf("%+v: err %v, want ErrInvalid", b, err)
		}
	}
}

func TestProfilePEQReadsTheDocumentsBands(t *testing.T) {
	doc := map[string]any{"peq": map[string]any{"id": "peq.global", "filters": []any{
		map[string]any{"type": "BPF", "Fc": 40.0, "dB": -6.0, "Q": 4.0, "id": 0, "channel": "L"},
		map[string]any{"type": "BPF", "Fc": 90.0, "dB": -3.0, "Q": 5.0, "id": 1, "channel": "ST"},
	}}}
	got, err := unit.ProfilePEQ(doc)
	want := []unit.Band{{Fc: 40, DB: -6, Q: 4, Channel: "L"}, {Fc: 90, DB: -3, Q: 5}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ProfilePEQ = %+v, %v", got, err)
	}
	if got, err := unit.ProfilePEQ(map[string]any{"peq": map[string]any{}}); err != nil || len(got) != 0 || got == nil {
		t.Fatalf("empty peq = %#v, %v", got, err)
	}
	if _, err := unit.ProfilePEQ(map[string]any{"peq": map[string]any{"filters": []any{map[string]any{"type": "LPF", "Fc": 90.0, "Q": 1.0}}}}); err == nil {
		t.Fatal("a low-pass band accepted")
	}
}

func TestVolumeReadsMasterFromTheMixer(t *testing.T) {
	f := &fakeCaller{answers: map[string]any{"Mixer.getElementState": `{"name":"Master","hasPlaybackVolume":1,"playbackVolumes":[{"channel":0,"dB":-31.5,"level":192}]}`}}
	c := unit.NewClient(f, unit.Limits{MaxVolumeDB: -10})
	got, err := c.Volume(context.Background())
	if err != nil || got != -31.5 {
		t.Fatalf("Volume = %v, %v", got, err)
	}
	if f.calls[0] != `Mixer.getElementState["Master"]` {
		t.Fatalf("call = %s", f.calls[0])
	}
	f.answers["Mixer.getElementState"] = `{"name":"Master","playbackVolumes":[]}`
	if _, err := c.Volume(context.Background()); err == nil {
		t.Fatal("no dB accepted")
	}
	if got := unit.QuantizeVolume(-31.3); got != -31.5 {
		t.Fatalf("QuantizeVolume(-31.3) = %v", got)
	}
	if got := unit.QuantizeVolume(-200); got != -127.5 {
		t.Fatalf("QuantizeVolume(-200) = %v", got)
	}
}

// A source switch the unit acknowledged is the source at once: Mode and Digital Input follow moments later (seen
// live 2026-11-11, when a playback right after another's restore believed the unit was still on streaming). It
// holds until the unit's own report agrees, or until that report moves somewhere else (someone else switched).
func TestAnAcknowledgedSourceCommandIsTheSourceUntilTheUnitCatchesUp(t *testing.T) {
	var s unit.State
	s.Apply(enumEl("Mode", 2)) // streaming
	if s.Source != unit.Streaming {
		t.Fatalf("start %q", s.Source)
	}
	idx, _ := unit.ControlIndex(unit.Optical1)
	s.Command(idx)
	if s.Source != unit.Optical1 {
		t.Fatalf("after the acknowledged switch: %q, want optical1 at once", s.Source)
	}
	s.Apply(enumEl("Mode", 2)) // a late report of the old mode changes nothing
	if s.Source != unit.Optical1 {
		t.Fatalf("a late report of the old mode undid the switch: %q", s.Source)
	}
	s.Apply(enumEl("Digital Input", 0))
	s.Apply(enumEl("Mode", 0)) // the unit catches up
	if s.Source != unit.Optical1 {
		t.Fatalf("caught up: %q", s.Source)
	}
	// Back to back (a playback restoring, the next one switching again): the first switch's late report must not
	// undo the second (seen live 2026-11-11: takes recorded as optical1 while they played through the streamer).
	idx, _ = unit.ControlIndex(unit.Optical1)
	s.Command(idx)
	idx, _ = unit.ControlIndex(unit.Streaming)
	s.Command(idx)
	s.Apply(enumEl("Digital Input", 0))
	s.Apply(enumEl("Mode", 0)) // optical1's report, arriving after the switch to streaming
	if s.Source != unit.Streaming {
		t.Fatalf("a late report of the previous switch undid the latest: %q", s.Source)
	}
	// Once the hold has passed, reports rule: a command the unit never followed gives way.
	old := unit.CommandHold
	unit.CommandHold = 20 * time.Millisecond
	defer func() { unit.CommandHold = old }()
	s.Command(idx)
	time.Sleep(40 * time.Millisecond)
	s.Apply(enumEl("Mode", 1))
	if s.Source != unit.RCA {
		t.Fatalf("after the hold, someone switched to analogue: %q", s.Source)
	}
}

func enumEl(name string, sel int) unit.Element {
	return unit.Element{Name: name, IsEnum: true, Enum: unit.Enum{Selected: sel}}
}

// From review: a report naming a third source (neither the command, nor the source before it, nor the previous
// command) is someone else's choice and ends the hold at once; setup entered elsewhere does too; and once the hold has
// passed, Refresh shows the reports without waiting for another element.
func TestTheSourceHoldGivesWayToOtherChoicesAndExpiresOnRefresh(t *testing.T) {
	old := unit.CommandHold
	defer func() { unit.CommandHold = old }()
	unit.CommandHold = time.Hour

	var s unit.State
	s.Apply(enumEl("Mode", 2)) // streaming
	opt, _ := unit.ControlIndex(unit.Optical1)
	s.Command(opt)
	s.Apply(enumEl("Mode", 1)) // the remote picks analogue
	if s.Source != unit.RCA {
		t.Fatalf("a third source during the hold: %q, want rca at once", s.Source)
	}

	s = unit.State{}
	s.Apply(enumEl("Mode", 2))
	s.Command(opt)
	s.Apply(enumEl("Control", 9)) // the vendor app enters setup
	s.Apply(enumEl("Mode", 4))
	if s.Source != unit.Setup {
		t.Fatalf("setup entered during the hold: %q", s.Source)
	}

	unit.CommandHold = 30 * time.Millisecond
	s = unit.State{}
	s.Apply(enumEl("Mode", 2))
	s.Command(opt)
	s.Apply(enumEl("Mode", 2)) // a stale report: held
	if s.Source != unit.Optical1 {
		t.Fatalf("held: %q", s.Source)
	}
	time.Sleep(50 * time.Millisecond)
	if !s.Refresh() || s.Source != unit.Streaming {
		t.Fatalf("after the hold, Refresh shows the reports: %q", s.Source)
	}
}
