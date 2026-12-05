package unit

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Input names. The unit keeps its own name for each input button, which its front panel and stock UI show and which
// can be changed on the unit (an Optical 1 renamed "tv", say); it serves them at GET :4321/sourceButtonNames as JSON keyed
// opt1, opt2, stream, aes, coax, phono, rca, xlr, usb (docs/API-MAP.md §6). No write path for them
// is known. The gateway shows, per input, a local name if one is set, else the unit's own name if it was changed
// from the stock one, else our default.

// ButtonKeys maps the keys of /sourceButtonNames to sources.
var ButtonKeys = map[string]Source{
	"stream": Streaming, "rca": RCA, "opt2": Optical2, "xlr": XLR, "usb": USB, "coax": Coax, "phono": Phono,
	"opt1": Optical1, "aes": AES,
}

// stockButtonLabels are the unit's own defaults (the stock UI's table "Yo"): a name equal to one of these was never
// changed, so our default name is shown instead of the unit's terse one.
var stockButtonLabels = map[Source]string{
	AES: "AES-3", Streaming: "stream", Coax: "coax", Phono: "phono", Optical1: "opt 1", RCA: "RCA", Optical2: "opt 2",
	XLR: "XLR", USB: "USB",
}

// DefaultLabels are the names shown for inputs with neither a local nor a changed unit name.
var DefaultLabels = map[Source]string{
	Streaming: "Streaming", USB: "USB", Optical1: "Optical 1", Optical2: "Optical 2", Coax: "Coax", AES: "AES",
	RCA: "RCA", XLR: "XLR", Phono: "Phono",
}

// maxUnitLabel bounds a name taken from the unit, in characters; anything longer is ignored as not a name.
const maxUnitLabel = 64

// ParseButtonNames reads the unit's /sourceButtonNames answer into the names it gives inputs that differ from its
// stock ones. Unknown keys, non-string, empty or over-long values and values with control characters are ignored;
// a body that is not a JSON object is an error.
func ParseButtonNames(b []byte) (map[Source]string, error) {
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil || raw == nil {
		return nil, fmt.Errorf("source button names: not a JSON object (%v)", err)
	}
	out := map[Source]string{}
	for k, v := range raw {
		src, ok := ButtonKeys[k]
		s, isStr := v.(string)
		if !ok || !isStr {
			continue
		}
		s = strings.TrimSpace(s)
		if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > maxUnitLabel || strings.IndexFunc(s, unicode.IsControl) >= 0 {
			continue
		}
		if s != stockButtonLabels[src] {
			out[src] = s
		}
	}
	return out, nil
}

// Where an input's shown name comes from.
const (
	LabelLocal   = "local"   // set on the gateway
	LabelUnit    = "unit"    // the unit's own name, changed from its stock one
	LabelDefault = "default" // neither
)

// SourceLabel is the name shown for an input.
type SourceLabel struct {
	Label  string `json:"label"`
	Origin string `json:"origin"`         // LabelLocal, LabelUnit or LabelDefault
	Unit   string `json:"unit,omitempty"` // the unit's own name, when it was changed from the stock one
}

// ResolveLabels gives every selectable source its shown name: local (by canonical source name) first, then the
// unit's changed name, then the default.
func ResolveLabels(local map[string]string, unitNames map[Source]string) map[Source]SourceLabel {
	out := make(map[Source]SourceLabel, len(Sources))
	for _, src := range Sources {
		l := SourceLabel{Label: DefaultLabels[src], Origin: LabelDefault, Unit: unitNames[src]}
		if l.Unit != "" {
			l.Label, l.Origin = l.Unit, LabelUnit
		}
		if s := local[string(src)]; s != "" {
			l.Label, l.Origin = s, LabelLocal
		}
		out[src] = l
	}
	return out
}

func fold(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// namedBy lists the sources a name selects: by shown name (case-insensitive) and by canonical name or alias.
func namedBy(name string, labels map[Source]SourceLabel) []Source {
	var out []Source
	k := fold(name)
	for _, src := range Sources {
		if l, ok := labels[src]; ok && fold(l.Label) == k {
			out = append(out, src)
		}
	}
	if src, err := ParseSource(name); err == nil && !slices.Contains(out, src) {
		out = append(out, src)
	}
	return out
}

func describe(srcs []Source, labels map[Source]SourceLabel) string {
	parts := make([]string, len(srcs))
	for i, s := range srcs {
		parts[i] = fmt.Sprintf("%s (%s)", s, labels[s].Label)
	}
	return strings.Join(parts, " and ")
}

// MatchSource selects a source by its shown name or by its canonical name or an alias, case-insensitively. A name
// that fits more than one input is refused as ambiguous.
func MatchSource(name string, labels map[Source]SourceLabel) (Source, error) {
	switch srcs := namedBy(name, labels); len(srcs) {
	case 0:
		shown := make([]string, 0, len(Sources))
		for _, s := range Sources {
			shown = append(shown, labels[s].Label)
		}
		return "", invalid("unknown source %q (want one of %v, or a name: %s)", name, Sources, strings.Join(shown, ", "))
	case 1:
		return srcs[0], nil
	default:
		return "", invalid("%q is ambiguous: it names %s; use the input's own name", name, describe(srcs, labels))
	}
}

// CheckLocalLabel refuses a local name for src that another input already answers to (its shown name, canonical
// name or an alias), so that every name selects one input.
func CheckLocalLabel(src Source, label string, labels map[Source]SourceLabel) error {
	others := slices.DeleteFunc(namedBy(label, labels), func(s Source) bool { return s == src })
	if len(others) > 0 {
		return invalid("%q already names %s; choose another name", strings.TrimSpace(label), describe(others, labels))
	}
	return nil
}
