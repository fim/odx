package unit

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fim/odx/internal/fir"
)

// ExportProfile returns a profile as an importable document: the unit's diagnostic data with the stock UI's export
// transform applied (schemaVersion 1, exportType "deqx-profile", measured data dropped, verification data lifted).
func (u *Client) ExportProfile(ctx context.Context, name string) (map[string]any, error) {
	if err := existingName(name, false); err != nil {
		return nil, err
	}
	raw, err := u.c.Call(ctx, "FilterManager.getDiagnosticData", name)
	if err != nil {
		return nil, err
	}
	var p map[string]any
	if err := json.Unmarshal(unwrapString(raw), &p); err != nil {
		return nil, fmt.Errorf("unit: export %q: %w", name, err)
	}
	p["schemaVersion"] = 1
	p["exportType"] = "deqx-profile"
	delete(p, "measuredData")
	vd, _ := p["verificationData"].(map[string]any)
	for _, k := range []string{"activeRoomMeasurementMode", "referenceVerificationData", "verificationMeasurementData"} {
		p[k] = vd[k] // nil when absent, as the stock UI writes it
	}
	delete(p, "verificationData")
	return p, nil
}

// ValidateImport checks everything an imported profile document carries and returns the document to send, with
// its name and schema fields set. Nothing it refuses can reach the unit: both FIRs must pass rules, PEQ bands the
// same limits as SetPEQ, and the mixer state may only hold the per-output Gain controls within their ranges.
func ValidateImport(profile map[string]any, name string, rules fir.Rules) (map[string]any, error) {
	if err := ValidProfileName(name); err != nil {
		return nil, err
	}
	if err := checkWav(profile, "fir", true, rules); err != nil {
		return nil, err
	}
	if err := checkWav(profile, "firBypass", false, rules); err != nil {
		return nil, err
	}
	if err := checkPEQDoc(profile["peq"]); err != nil {
		return nil, err
	}
	if err := checkMixerAlsa(profile["mixerAlsa"]); err != nil {
		return nil, err
	}
	if err := checkDelays(profile["firDelays"]); err != nil {
		return nil, err
	}
	doc := make(map[string]any, len(profile)+3)
	for k, v := range profile {
		doc[k] = v
	}
	doc["profileName"] = name
	doc["schemaVersion"] = 1
	doc["exportType"] = "deqx-profile"
	return doc, nil
}

// checkWav validates the base64 WAV at doc[key].wav; an absent optional one (the unit generates the bypass) passes.
func checkWav(profile map[string]any, key string, required bool, rules fir.Rules) error {
	sub, _ := profile[key].(map[string]any)
	wav, _ := sub["wav"].(string)
	if wav == "" {
		if required {
			return invalid("profile has no %s.wav", key)
		}
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(wav)
	if err != nil {
		return invalid("%s.wav is not base64: %v", key, err)
	}
	// Cloud-made profiles store integer samples at full scale with the real peak in maxCoeff (API-MAP §4.3).
	scale := 1.0
	if mc, ok := sub["maxCoeff"].(float64); ok && mc > 0 {
		scale = mc
	}
	f, err := fir.ParseScaled(b, scale)
	if err != nil {
		return invalid("%s.wav: %v", key, err)
	}
	if problems := fir.Check(f, rules); len(problems) > 0 {
		label := "filter"
		if key == "firBypass" {
			label = "bypass filter"
		}
		return invalid("%s refused: %s", label, strings.Join(problems, "; "))
	}
	return nil
}

func checkPEQDoc(v any) error {
	_, err := parsePEQDoc(v)
	return err
}

// ProfilePEQ is the PEQ a profile document (an export) stores: the bands selecting that profile loads.
func ProfilePEQ(doc map[string]any) ([]Band, error) { return parsePEQDoc(doc["peq"]) }

func parsePEQDoc(v any) ([]Band, error) {
	m, _ := v.(map[string]any)
	if v == nil || len(m) == 0 {
		return []Band{}, nil
	}
	raw, ok := m["filters"]
	if !ok {
		return nil, invalid("PEQ format not recognised (no \"filters\"); remove it and load the EQ separately")
	}
	b, _ := json.Marshal(raw)
	var wire []wireBand
	if err := json.Unmarshal(b, &wire); err != nil {
		return nil, invalid("PEQ format not recognised: %v", err)
	}
	bands := make([]Band, 0, len(wire))
	for _, w := range wire {
		if w.Type != "BPF" {
			return nil, invalid("PEQ band type %q not supported (peaking only)", w.Type)
		}
		ch := w.Channel
		if ch == "ST" {
			ch = ""
		}
		bands = append(bands, Band{Fc: w.Fc, DB: w.DB, Q: w.Q, Channel: ch})
	}
	if err := ValidateBands(bands); err != nil {
		return nil, invalid("PEQ band %s", strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	}
	return bands, nil
}

var (
	alsaName  = regexp.MustCompile(`name '([^']*)'`)
	alsaValue = regexp.MustCompile(`(?m)^\s*value(?:\.\d+)? (\S+)`)
	gainCtl   = regexp.MustCompile(`^Gain [0-7] (Volume|Mute|Invert|Delay)$`)
)

// checkMixerAlsa allows only the per-output controls a profile carries, within their ranges.
func checkMixerAlsa(v any) error {
	text, _ := v.(string)
	if text == "" {
		return nil
	}
	blocks := strings.Split(text, "control.")
	for _, blk := range blocks[1:] {
		n := alsaName.FindStringSubmatch(blk)
		if n == nil {
			return invalid("mixer state has a control without a name")
		}
		kind := gainCtl.FindStringSubmatch(n[1])
		if kind == nil {
			return invalid("mixer state may only set the output Gain controls; it sets %q", n[1])
		}
		for _, val := range alsaValue.FindAllStringSubmatch(blk, -1) {
			if err := checkCtlValue(n[1], kind[1], val[1]); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkCtlValue(name, kind, val string) error {
	switch kind {
	case "Mute", "Invert":
		if val != "true" && val != "false" {
			return invalid("mixer state: %s = %s, want true or false", name, val)
		}
	case "Volume":
		n, err := strconv.Atoi(val)
		if err != nil || n < 0 || n > 48 {
			return invalid("mixer state: %s = %s, outside 0..48 (±12 dB)", name, val)
		}
	case "Delay":
		n, err := strconv.Atoi(val)
		if err != nil || n < 0 || n > maxDelay {
			return invalid("mixer state: %s = %s, outside 0..%d samples", name, val, maxDelay)
		}
	}
	return nil
}

func checkDelays(v any) error {
	if v == nil {
		return nil
	}
	list, ok := v.([]any)
	if !ok || len(list) != 8 {
		return invalid("firDelays must be 8 sample counts")
	}
	for i, x := range list {
		f, ok := x.(float64)
		if !ok || f < 0 || f > maxDelay || f != float64(int(f)) {
			return invalid("firDelays[%d] = %v, outside 0..%d samples", i, x, maxDelay)
		}
	}
	return nil
}

// ImportProfile uploads a profile document under name after ValidateImport has passed it.
func (u *Client) ImportProfile(ctx context.Context, profile map[string]any, name string, rules fir.Rules) error {
	doc, err := ValidateImport(profile, name, rules)
	if err != nil {
		return err
	}
	text, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	raw, err := u.c.Call(ctx, "FilterManager.importProfileData", string(text))
	if err != nil {
		return err
	}
	var r struct {
		Res       bool   `json:"res"`
		Duplicate bool   `json:"duplicate"`
		Msg       string `json:"msg"`
	}
	if err := json.Unmarshal(unwrapString(raw), &r); err != nil || !r.Res {
		switch {
		case r.Duplicate:
			return fmt.Errorf("%w: import: a profile named %q already exists", ErrRefused, name)
		case r.Msg != "":
			return fmt.Errorf("%w: import: %s", ErrRefused, r.Msg)
		default:
			return fmt.Errorf("%w: import: unexpected answer %s", ErrRefused, raw)
		}
	}
	return nil
}

// Measurements are the room/speaker measurements a profile carries on the unit, passed through raw (their shape is
// DEQX's; a calibration is needed to learn it). Nil fields mean the profile has none.
type Measurements struct {
	Measured     json.RawMessage `json:"measured"`
	Verification json.RawMessage `json:"verification"`
}

const (
	chunkThreshold = 1 << 20 // the stock UI switches to chunked reads above 1 MB
	chunkSize      = 131072
	chunkPause     = 20 * time.Millisecond
)

// Measurements reads a profile's measured and verification data.
func (u *Client) Measurements(ctx context.Context, name string) (*Measurements, error) {
	if err := existingName(name, false); err != nil {
		return nil, err
	}
	m := &Measurements{}
	raw, err := u.c.Call(ctx, "FilterManager.getMeasuredData", name)
	if err != nil {
		return nil, err
	}
	m.Measured = jsonOrNil(raw)
	raw, err = u.c.Call(ctx, "FilterManager.getVerificationDataSize", name)
	if err != nil {
		return nil, err
	}
	var size int
	if text := strings.Trim(strings.TrimSpace(string(unwrapString(raw))), `"`); text != "" && text != "null" {
		n, err := strconv.Atoi(text)
		if err != nil {
			return nil, fmt.Errorf("unit: verification data size for %q: %q is not a number", name, text)
		}
		size = n
	}
	if size > chunkThreshold {
		var doc strings.Builder
		for off := 0; off < size; off += chunkSize { // bounded by the reported size, whatever the chunks say
			if off > 0 {
				time.Sleep(chunkPause) // the stock UI paces its chunk reads; the firmware is fragile
			}
			raw, err := u.c.Call(ctx, "FilterManager.getVerificationDataChunk", name, off, chunkSize)
			if err != nil {
				return nil, err
			}
			var part *string
			if err := json.Unmarshal(raw, &part); err != nil || part == nil {
				return nil, fmt.Errorf("unit: verification data for %q: chunk at %d unreadable", name, off)
			}
			if *part == "" {
				break
			}
			doc.WriteString(*part)
		}
		m.Verification = jsonOrNil(json.RawMessage(strconv.Quote(doc.String())))
		return m, nil
	}
	raw, err = u.c.Call(ctx, "FilterManager.getVerificationData", name)
	if err != nil {
		return nil, err
	}
	m.Verification = jsonOrNil(raw)
	return m, nil
}

// jsonOrNil unwraps a JSON-in-a-string result; null, "" and unparsable text give nil.
func jsonOrNil(raw json.RawMessage) json.RawMessage {
	inner := unwrapString(raw)
	s := strings.TrimSpace(string(inner))
	if s == "" || s == "null" || s == `""` || !json.Valid([]byte(s)) {
		return nil
	}
	return json.RawMessage(s)
}
