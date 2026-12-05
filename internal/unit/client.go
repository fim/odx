package unit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Caller is the subset of a jrpc connection the client needs.
type Caller interface {
	Call(ctx context.Context, method string, args ...any) (json.RawMessage, error)
}

// Limits are safety limits applied before anything is sent to the unit.
type Limits struct {
	// MaxVolumeDB is the highest Master volume the client will set.
	MaxVolumeDB float64
}

// Validate rejects limits that would disable the ceiling (NaN) or allow gain above 0 dBFS.
func (l Limits) Validate() error {
	if !(l.MaxVolumeDB <= 0) || l.MaxVolumeDB < masterMinDB {
		return invalid("max volume %v dB must be between %v and 0", l.MaxVolumeDB, masterMinDB)
	}
	return nil
}

var (
	// ErrAboveCeiling is returned when a requested volume exceeds Limits.MaxVolumeDB.
	ErrAboveCeiling = errors.New("unit: volume above the configured ceiling")
	// ErrInvalid wraps every request rejected by validation before anything is sent.
	ErrInvalid = errors.New("unit: invalid request")
	// ErrRefused wraps operations the unit answered with res:false.
	ErrRefused = errors.New("unit: refused by the unit")
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, args...)...)
}

const (
	masterMinDB = -127.5
	trimMinDB   = -12.0
	trimMaxDB   = 12.0
	maxDelay    = 48000 // samples at 48 kHz
	peqID       = "peq.global"
)

// Client performs typed operations on the unit. Only the methods below can reach the unit; there is deliberately no
// generic call passthrough (DESIGN.md "Rules").
type Client struct {
	c      Caller
	limits Limits
}

func NewClient(c Caller, limits Limits) *Client { return &Client{c: c, limits: limits} }

// Limits returns the client's safety limits.
func (u *Client) Limits() Limits { return u.limits }

// MixerState reads every mixer element.
func (u *Client) MixerState(ctx context.Context) ([]Element, error) {
	res, err := u.c.Call(ctx, "Mixer.getState")
	if err != nil {
		return nil, err
	}
	return ParseState(res)
}

// QuantizeVolume is the Master volume the unit would set for db: its 0.5 dB steps, within its range.
func QuantizeVolume(db float64) float64 { return QuantizeDB(db, masterMinDB, 0) }

// Volume reads Master volume from the mixer itself (not a push), for checking that a write took.
func (u *Client) Volume(ctx context.Context) (float64, error) {
	raw, err := u.c.Call(ctx, "Mixer.getElementState", "Master")
	if err != nil {
		return 0, err
	}
	e, err := ParseElement(raw)
	if err != nil {
		return 0, err
	}
	db := firstDB(e)
	if db == nil {
		return 0, fmt.Errorf("unit: the mixer's Master element carries no dB value")
	}
	return *db, nil
}

// SetVolume sets Master volume in dB, quantised to 0.5 dB. It returns the value sent.
func (u *Client) SetVolume(ctx context.Context, db float64) (float64, error) {
	q := QuantizeVolume(db)
	if !(q <= u.limits.MaxVolumeDB) { // NaN-safe: a NaN ceiling refuses everything
		return 0, fmt.Errorf("%w: %.1f dB > %.1f dB", ErrAboveCeiling, q, u.limits.MaxVolumeDB)
	}
	if _, err := u.c.Call(ctx, "Mixer.setPlaybackChVolDBJSON", "Master", 0, q); err != nil {
		return 0, err
	}
	return q, nil
}

// SetMute mutes or unmutes Master. reported is the mute state the unit last pushed.
//
// After a source switch the unit pushes Master Mute 0 while ALSA keeps holding 1 (API-MAP §3.4). Writing 1 then
// changes nothing, fires no event, and the unit stays audible. So when the unit reports "unmuted" and we are asked to
// mute, SetMute reads the stored value, and if ALSA already holds 1 it writes 0 and then 1 ("kick"). In every other
// case it writes once: a kick when the unit really is muted would unmute it for 50 ms.
func (u *Client) SetMute(ctx context.Context, muted, reported bool) error {
	if muted && !reported && u.storedSwitch(ctx, "Master Mute") == 1 {
		if _, err := u.c.Call(ctx, "Mixer.setPlaybackSwitchJSON", "Master Mute", 0); err != nil {
			return err
		}
		// The restoring write must happen even if the caller's request is cancelled, or the unit is left unmuted.
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		time.Sleep(kickDelay)
		_, err := u.c.Call(finish, "Mixer.setPlaybackSwitchJSON", "Master Mute", 1)
		return err
	}
	_, err := u.c.Call(ctx, "Mixer.setPlaybackSwitchJSON", "Master Mute", b2i(muted))
	return err
}

// kickDelay separates the two writes of a kick; the stock UI uses the same 50 ms.
const kickDelay = 50 * time.Millisecond

// storedSwitch reads a switch's value from ALSA, or returns -1 when it cannot be read (the caller then falls back to
// a single write, which is right in every case except the stale one).
// StoredVolume reads Master as the unit holds it, not as it last pushed it (pushes go missing, and the streamer
// can change Master without the gateway).
func (u *Client) StoredVolume(ctx context.Context) (float64, error) {
	raw, err := u.c.Call(ctx, "Mixer.getElementState", "Master")
	if err != nil {
		return 0, err
	}
	e, err := ParseElement(raw)
	if err != nil {
		return 0, err
	}
	if db := firstDB(e); db != nil {
		return *db, nil
	}
	return 0, invalid("Master has no dB value")
}

func (u *Client) storedSwitch(ctx context.Context, name string) int {
	raw, err := u.c.Call(ctx, "Mixer.getElementState", name)
	if err != nil {
		return -1
	}
	e, err := ParseElement(raw)
	if err != nil {
		return -1
	}
	if sw := firstSwitch(e); sw != nil {
		return *sw
	}
	return -1
}

func (u *Client) setSwitch(ctx context.Context, name string, on bool) error {
	_, err := u.c.Call(ctx, "Mixer.setPlaybackSwitchJSON", name, b2i(on))
	return err
}

// SetSource selects an input through the Control enum, as the stock UI does.
func (u *Client) SetSource(ctx context.Context, s Source) error {
	idx, ok := ControlIndex(s)
	if !ok {
		return invalid("source %q is not selectable", s)
	}
	_, err := u.c.Call(ctx, "Mixer.setSwitchJSON", "Control", idx)
	return err
}

// SetSetupMode enters (Control 9, "SPEAKER CALIBRATION") or leaves (Control 10, "EXIT SPEAKER CALIBRATION")
// setup mode, as the stock Setup page does. Entering starts the unit's measurement server (wss :9000) for DEQX's
// setup app; it plays nothing by itself.
func (u *Client) SetSetupMode(ctx context.Context, on bool) error {
	idx := ControlSetupOff
	if on {
		idx = ControlSetupOn
	}
	_, err := u.c.Call(ctx, "Mixer.setSwitchJSON", "Control", idx)
	return err
}

// SetTrim sets an output channel's trim (0..7, ±12 dB in 0.5 dB steps) and returns the value sent.
func (u *Client) SetTrim(ctx context.Context, ch int, db float64) (float64, error) {
	if err := checkChannel(ch); err != nil {
		return 0, err
	}
	if db < trimMinDB || db > trimMaxDB {
		return 0, invalid("trim %.1f dB outside ±12 dB", db)
	}
	q := QuantizeDB(db, trimMinDB, trimMaxDB)
	_, err := u.c.Call(ctx, "Mixer.setPlaybackChVolDBJSON", fmt.Sprintf("Gain %d", ch), 0, q)
	return q, err
}

// SetTrimMute mutes or unmutes one output channel.
func (u *Client) SetTrimMute(ctx context.Context, ch int, muted bool) error {
	if err := checkChannel(ch); err != nil {
		return err
	}
	return u.setSwitch(ctx, fmt.Sprintf("Gain %d Mute", ch), muted)
}

// SetTrimInvert sets one output channel's polarity.
func (u *Client) SetTrimInvert(ctx context.Context, ch int, inverted bool) error {
	if err := checkChannel(ch); err != nil {
		return err
	}
	return u.setSwitch(ctx, fmt.Sprintf("Gain %d Invert", ch), inverted)
}

// result is the {res, msg} envelope FilterManager returns, possibly wrapped in a JSON string.
type result struct {
	Res *bool  `json:"res"`
	Msg string `json:"msg"`
}

func checkResult(op string, raw json.RawMessage) error {
	var r result
	if err := json.Unmarshal(unwrapString(raw), &r); err != nil {
		return nil // operations that return nothing structured are treated as accepted
	}
	if r.Res != nil && !*r.Res {
		if r.Msg == "" {
			r.Msg = "refused"
		}
		return fmt.Errorf("%w: %s: %s", ErrRefused, op, r.Msg)
	}
	return nil
}

// Delays returns the active profile's per-channel delays in samples at 48 kHz.
func (u *Client) Delays(ctx context.Context) ([8]int, error) {
	var out [8]int
	raw, err := u.c.Call(ctx, "FilterManager.getCurrentProfileFirDelays")
	if err != nil {
		return out, err
	}
	var r struct {
		result
		DelayMap []int `json:"delayMap"`
	}
	if err := json.Unmarshal(unwrapString(raw), &r); err != nil {
		return out, fmt.Errorf("unit: delays: %w", err)
	}
	copy(out[:], r.DelayMap)
	return out, nil
}

// SetDelay sets one channel's delay in samples (0..48000) on the active profile.
func (u *Client) SetDelay(ctx context.Context, ch, samples int) error {
	if err := checkChannel(ch); err != nil {
		return err
	}
	if samples < 0 || samples > maxDelay {
		return invalid("delay %d outside 0..%d samples", samples, maxDelay)
	}
	raw, err := u.c.Call(ctx, "FilterManager.setCurrentProfileChannelDelay", ch, samples)
	if err != nil {
		return err
	}
	return checkResult("set delay", raw)
}

// Profiles returns the profile list plus the active profile and its bypass state.
func (u *Client) Profiles(ctx context.Context) (list []Profile, active string, bypassed bool, err error) {
	raw, err := u.c.Call(ctx, "FilterManager.getFilterFileList")
	if err != nil {
		return nil, "", false, err
	}
	var files []string
	if err := json.Unmarshal(unwrapString(raw), &files); err != nil {
		return nil, "", false, fmt.Errorf("unit: profile list: %w", err)
	}
	raw, err = u.c.Call(ctx, "FilterManager.getCurrentFilter")
	if err != nil {
		return nil, "", false, err
	}
	var cur string
	if err := json.Unmarshal(raw, &cur); err != nil {
		return nil, "", false, fmt.Errorf("unit: current profile: %w", err)
	}
	active, bypassed = ParseCurrentFilter(cur)
	return ParseProfiles(files), active, bypassed, nil
}

// SelectProfile activates a profile, optionally in its bypass form.
func (u *Client) SelectProfile(ctx context.Context, name string, bypass bool) error {
	if err := existingName(name, false); err != nil {
		return err
	}
	file := name + ".wav"
	if bypass {
		file = name + "_bypass.wav"
	}
	raw, err := u.c.Call(ctx, "FilterManager.switchToFilter", file)
	if err != nil {
		return err
	}
	return checkResult("select profile", raw)
}

// DuplicateProfile copies a profile; the unit chooses the new name.
func (u *Client) DuplicateProfile(ctx context.Context, name string) error {
	if err := existingName(name, false); err != nil {
		return err
	}
	raw, err := u.c.Call(ctx, "FilterManager.duplicateFilter", name)
	if err != nil {
		return err
	}
	return checkResult("duplicate profile", raw)
}

// RenameProfile renames a user profile.
func (u *Client) RenameProfile(ctx context.Context, from, to string) error {
	if err := existingName(from, true); err != nil {
		return err
	}
	if builtIn[from] {
		return invalid("%q is built in and cannot be renamed", from)
	}
	if err := ValidProfileName(to); err != nil {
		return err
	}
	raw, err := u.c.Call(ctx, "FilterManager.renameFilter", from, to)
	if err != nil {
		return err
	}
	return checkResult("rename profile", raw)
}

// DeleteProfile deletes a user profile.
func (u *Client) DeleteProfile(ctx context.Context, name string) error {
	if err := existingName(name, true); err != nil {
		return err
	}
	if builtIn[name] {
		return invalid("%q is built in and cannot be deleted", name)
	}
	raw, err := u.c.Call(ctx, "FilterManager.deleteFilter", name)
	if err != nil {
		return err
	}
	return checkResult("delete profile", raw)
}

// Band is one parametric EQ band. Channel is "", "L" or "R"; empty applies to both channels.
type Band struct {
	Fc      float64 `json:"Fc"`
	DB      float64 `json:"dB"`
	Q       float64 `json:"Q"`
	Channel string  `json:"channel,omitempty"`
}

type wireBand struct {
	Type    string  `json:"type"`
	Fc      float64 `json:"Fc"`
	DB      float64 `json:"dB"`
	Q       float64 `json:"Q"`
	ID      int     `json:"id"`
	Channel string  `json:"channel,omitempty"`
}

// PEQ returns the active profile's parametric EQ bands.
func (u *Client) PEQ(ctx context.Context) ([]Band, error) {
	raw, err := u.c.Call(ctx, "ParaEQServer.getFilters", peqID)
	if err != nil {
		return nil, err
	}
	var r struct {
		Filters []readBand `json:"filters"`
	}
	if err := json.Unmarshal(unwrapString(raw), &r); err != nil {
		return nil, fmt.Errorf("unit: peq: %w", err)
	}
	out := []Band{}
	for _, b := range r.Filters {
		if b.Type != "BPF" {
			continue // the stock UI implements only peaking bands
		}
		ch := b.Channel
		if ch == "ST" {
			ch = ""
		}
		out = append(out, Band{Fc: float64(b.Fc), DB: float64(b.DB), Q: float64(b.Q), Channel: ch})
	}
	return out, nil
}

// readBand is a band as the unit returns it. Other clients have stored ids (and could store values) as strings
// (seen live 2026-11-10: "filters.0.id" a string), so reading accepts either; writes still send numbers.
type readBand struct {
	Type    string          `json:"type"`
	Fc      flexNum         `json:"Fc"`
	DB      flexNum         `json:"dB"`
	Q       flexNum         `json:"Q"`
	ID      json.RawMessage `json:"id"` // unused
	Channel string          `json:"channel,omitempty"`
}

// flexNum is a JSON number, or a string holding one.
type flexNum float64

func (n *flexNum) UnmarshalJSON(b []byte) error {
	var f float64
	if err := json.Unmarshal(b, &f); err == nil {
		*n = flexNum(f)
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("not a number: %s", b)
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return fmt.Errorf("not a number: %q", s)
	}
	*n = flexNum(f)
	return nil
}

// SetPEQ replaces the active profile's parametric EQ bands.
func (u *Client) SetPEQ(ctx context.Context, bands []Band) error {
	if err := ValidateBands(bands); err != nil {
		return err
	}
	wire := make([]wireBand, len(bands))
	for i, b := range bands {
		wire[i] = wireBand{Type: "BPF", Fc: b.Fc, DB: b.DB, Q: b.Q, ID: i, Channel: b.Channel}
	}
	_, err := u.c.Call(ctx, "ParaEQServer.updateFilters", peqID, wire)
	return err
}

// PEQLimits are the ranges a parametric EQ band must stay within, inclusive.
type PEQLimits struct {
	FcMinHz   float64  `json:"fcMinHz"`
	FcMaxHz   float64  `json:"fcMaxHz"`
	GainMinDB float64  `json:"gainMinDb"`
	GainMaxDB float64  `json:"gainMaxDb"`
	QMin      float64  `json:"qMin"`
	QMax      float64  `json:"qMax"`
	Channels  []string `json:"channels"` // "" is both channels
}

// PEQBandLimits are the limits ValidateBands enforces: those of the stock Para EQ page.
var PEQBandLimits = PEQLimits{FcMinHz: 10, FcMaxHz: 24000, GainMinDB: -24, GainMaxDB: 24, QMin: 0.1, QMax: 30, Channels: []string{"", "L", "R"}}

// ValidateBands applies the PEQ limits shared by SetPEQ and profile import.
func ValidateBands(bands []Band) error {
	l := PEQBandLimits
	for i, b := range bands {
		switch {
		case !(b.Fc >= l.FcMinHz && b.Fc <= l.FcMaxHz):
			return invalid("band %d: Fc %.1f Hz outside %g..%g", i, b.Fc, l.FcMinHz, l.FcMaxHz)
		case !(b.DB >= l.GainMinDB && b.DB <= l.GainMaxDB):
			return invalid("band %d: gain %.1f dB outside %g..%g", i, b.DB, l.GainMinDB, l.GainMaxDB)
		case !(b.Q >= l.QMin && b.Q <= l.QMax):
			return invalid("band %d: Q %.2f outside %g..%g", i, b.Q, l.QMin, l.QMax)
		case !slices.Contains(l.Channels, b.Channel):
			return invalid("band %d: channel %q must be L, R or empty", i, b.Channel)
		}
	}
	return nil
}

func checkChannel(ch int) error {
	if ch < 0 || ch > 7 {
		return invalid("channel %d outside 0..7", ch)
	}
	return nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
