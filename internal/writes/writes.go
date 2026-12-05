// Package writes names the classes of writes the gateway can make to the unit and its streamer, and the set of them
// a gateway allows (serve --writes; docs/DESIGN.md, "Write classes"). A gateway allows none unless told: the zero
// Set is read-only.
package writes

import (
	"fmt"
	"strings"
)

// Class is one kind of write to the unit or its streamer.
type Class string

const (
	Level   Class = "level"   // volume, mute, input
	Stream  Class = "stream"  // playback through the streamer and the network player
	Tone    Class = "tone"    // EQ, trims, delays, room EQ, undo
	Profile Class = "profile" // profile selection, bypass, and the profiles on the unit's disk
	Measure Class = "measure" // setup mode, sweeps, test signals, live measurement, comparisons, restore points
)

// Classes are all the classes, in the order they are listed everywhere.
var Classes = []Class{Level, Stream, Tone, Profile, Measure}

var describe = map[Class]string{
	Level:   "volume, mute and input",
	Stream:  "playback through the streamer and the network player",
	Tone:    "EQ, trims, delays, room EQ and undo",
	Profile: "profile selection, bypass and the profiles on the unit",
	Measure: "setup mode, sweeps, test signals, live measurement and comparisons",
}

// Describe says in a few words what the class changes.
func (c Class) Describe() string { return describe[c] }

// Flag and Env are how a gateway is told which classes it allows.
const (
	Flag = "--writes"
	Env  = "ODX_WRITES"
)

// Refusal is the reason a gateway gives for a write of class c it does not allow.
func Refusal(c Class) string { return Only(c).Refusal() }

// Refusal is the reason a gateway gives for a write that needs the classes in s, none of which it allows: each
// named with what it changes, in Classes' order, and the --writes list that allows them.
func (s Set) Refusal() string {
	l := s.List()
	parts := make([]string, len(l))
	names := make([]string, len(l))
	for i, c := range l {
		parts[i] = fmt.Sprintf("%s (%s)", c, c.Describe())
		names[i] = string(c)
	}
	what := "class " + strings.Join(parts, "")
	if len(parts) > 1 {
		what = "classes " + strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
	}
	return fmt.Sprintf("writes of %s are off on this gateway: start odx serve with %s %s (or all; env %s) to allow them",
		what, Flag, strings.Join(names, ","), Env)
}

// Missing is the classes of s that allowed does not allow.
func (s Set) Missing(allowed Set) Set { return s &^ allowed }

// Set is the classes a gateway allows. The zero Set allows none.
type Set uint8

func bit(c Class) Set {
	for i, x := range Classes {
		if x == c {
			return 1 << i
		}
	}
	return 0
}

// All allows every class.
func All() Set { return Only(Classes...) }

// Only allows exactly the given classes.
func Only(cs ...Class) Set {
	var s Set
	for _, c := range cs {
		s |= bit(c)
	}
	return s
}

// Has reports whether s allows c. An unknown class is never allowed.
func (s Set) Has(c Class) bool { b := bit(c); return b != 0 && s&b != 0 }

// List is the allowed classes, in Classes' order; nil for none.
func (s Set) List() []Class {
	var out []Class
	for _, c := range Classes {
		if s.Has(c) {
			out = append(out, c)
		}
	}
	return out
}

// String is the Set as Parse reads it: "none", "all" or a comma list.
func (s Set) String() string {
	switch s {
	case 0:
		return "none"
	case All():
		return "all"
	}
	names := make([]string, 0, len(Classes))
	for _, c := range s.List() {
		names = append(names, string(c))
	}
	return strings.Join(names, ",")
}

// Parse reads a --writes value: "none", "all", or a comma list of classes.
func Parse(v string) (Set, error) {
	bad := func(why string) (Set, error) {
		return 0, fmt.Errorf("%s %q: %s; want none, all, or a comma list of %s", Flag, v, why, joined())
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "none":
		return 0, nil
	case "all":
		return All(), nil
	case "":
		return bad("empty")
	}
	var s Set
	for _, part := range strings.Split(v, ",") {
		c := Class(strings.ToLower(strings.TrimSpace(part)))
		if bit(c) == 0 {
			return bad(fmt.Sprintf("%q is not a class", strings.TrimSpace(part)))
		}
		s |= bit(c)
	}
	return s, nil
}

func joined() string {
	names := make([]string, len(Classes))
	for i, c := range Classes {
		names[i] = string(c)
	}
	return strings.Join(names, ",")
}
