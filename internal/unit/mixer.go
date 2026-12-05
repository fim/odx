// Package unit is the DEQX PRE-8 domain model: mixer elements, derived state, sources and the typed operations the
// gateway may perform. docs/API-MAP.md is the contract it implements.
package unit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// Channel is one channel of a mixer element. Pointers are nil when the element has no such value.
type Channel struct {
	Channel int
	DB      *float64
	Level   *int
	Switch  *int
}

// Enum is the item list of an enum element and the selected item.
type Enum struct {
	Items    []string
	Selected int
}

// Element is one ALSA mixer control as reported by Mixer.getState, Mixer.getElementState or a clientSync push.
type Element struct {
	Name              string
	IsEnum            bool
	HasPlaybackVolume bool
	HasPlaybackSwitch bool
	MinDB, MaxDB      float64
	Channels          []Channel
	Enum              Enum
}

type rawElement struct {
	Name              string        `json:"name"`
	IsEnum            flag          `json:"isEnum"`
	HasPlaybackVolume flag          `json:"hasPlaybackVolume"`
	HasPlaybackSwitch flag          `json:"hasPlaybackSwitch"`
	PlaybackVolMinDB  float64       `json:"playbackVolMinDB"`
	PlaybackVolMaxDB  float64       `json:"playbackVolMaxDB"`
	PlaybackVolumes   []rawChannel  `json:"playbackVolumes"`
	Enums             []rawEnumItem `json:"enums"`
}

type rawChannel struct {
	Channel int      `json:"channel"`
	DB      *float64 `json:"dB"`
	Level   *int     `json:"level"`
	Switch  *int     `json:"switch"`
}

type rawEnumItem struct {
	Channel int      `json:"channel"`
	Name    string   `json:"name"`
	Index   intOrStr `json:"index"`
}

// flag decodes the server's 0/1 integers (and tolerates booleans).
type flag bool

func (f *flag) UnmarshalJSON(b []byte) error {
	switch string(b) {
	case "1", "true":
		*f = true
	case "0", "false", "null":
		*f = false
	default:
		return fmt.Errorf("unit: bad flag %s", b)
	}
	return nil
}

// intOrStr decodes enum indices, which the server sends as strings ("10") but may send as numbers.
type intOrStr int

func (i *intOrStr) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		n, err := strconv.Atoi(s)
		if err != nil {
			return fmt.Errorf("unit: bad enum index %q", s)
		}
		*i = intOrStr(n)
		return nil
	}
	var n int
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*i = intOrStr(n)
	return nil
}

// unwrapString returns the inner document when raw is a JSON string holding JSON, as most mixer results are.
func unwrapString(raw json.RawMessage) []byte {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return []byte(s)
		}
	}
	return raw
}

// ParseElement decodes one element from a JSON value or a JSON string holding it.
func ParseElement(raw json.RawMessage) (Element, error) {
	var r rawElement
	if err := json.Unmarshal(unwrapString(raw), &r); err != nil {
		return Element{}, fmt.Errorf("unit: parse element: %w", err)
	}
	return r.element(), nil
}

// ParseState decodes the element array returned by Mixer.getState.
func ParseState(raw json.RawMessage) ([]Element, error) {
	var rs []rawElement
	if err := json.Unmarshal(unwrapString(raw), &rs); err != nil {
		return nil, fmt.Errorf("unit: parse mixer state: %w", err)
	}
	els := make([]Element, len(rs))
	for i, r := range rs {
		els[i] = r.element()
	}
	return els, nil
}

func (r rawElement) element() Element {
	e := Element{
		Name:              r.Name,
		IsEnum:            bool(r.IsEnum),
		HasPlaybackVolume: bool(r.HasPlaybackVolume),
		HasPlaybackSwitch: bool(r.HasPlaybackSwitch),
		MinDB:             r.PlaybackVolMinDB,
		MaxDB:             r.PlaybackVolMaxDB,
	}
	for _, c := range r.PlaybackVolumes {
		e.Channels = append(e.Channels, Channel(c))
	}
	if e.IsEnum && len(r.Enums) > 0 {
		e.Enum.Items = make([]string, len(r.Enums))
		for _, it := range r.Enums {
			if it.Channel >= 0 && it.Channel < len(r.Enums) {
				e.Enum.Items[it.Channel] = it.Name
			}
		}
		// enums[0].index is the selected item; the other entries carry 127 as padding.
		e.Enum.Selected = int(r.Enums[0].Index)
	}
	return e
}

// QuantizeDB rounds db to the mixer's 0.5 dB step and clamps it to [min, max].
func QuantizeDB(db, min, max float64) float64 {
	q := math.Round(db*2) / 2
	return math.Max(min, math.Min(max, q))
}
