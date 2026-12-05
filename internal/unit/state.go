package unit

import (
	"regexp"
	"sort"
	"strings"
	"time"
)

// Source is an input the user can select.
type Source string

const (
	Streaming Source = "streaming"
	RCA       Source = "rca"
	Optical2  Source = "optical2"
	XLR       Source = "xlr"
	USB       Source = "usb"
	Coax      Source = "coax"
	Phono     Source = "phono"
	Optical1  Source = "optical1"
	AES       Source = "aes"
	// Setup is reported while the unit is in speaker-calibration mode. It is never selectable from our tools.
	Setup Source = "setup"
)

// Sources lists the selectable sources in the unit's Control enum order.
var Sources = []Source{Streaming, RCA, Optical2, XLR, USB, Coax, Phono, Optical1, AES}

// controlIndex is the "Control" enum item that selects each source (API-MAP §3.2). 9 and 10 (calibration) are
// deliberately absent.
var controlIndex = map[Source]int{
	Streaming: 0, RCA: 1, Optical2: 2, XLR: 3, USB: 4, Coax: 5, Phono: 6, Optical1: 7, AES: 8,
}

// ModeCalibration is the "Mode" item for speaker calibration (setup mode); the firmware can leave Mode there after
// setup ends (API-MAP §3.6), when Control decides the source.
const ModeCalibration = 4

// The Control items that enter and leave setup (speaker calibration) mode.
const (
	ControlSetupOn  = 9
	ControlSetupOff = 10
)

// ControlIndex is the Control item that selects src.
func ControlIndex(src Source) (int, bool) {
	idx, ok := controlIndex[src]
	return idx, ok
}

var sourceAliases = map[string]Source{
	"streaming": Streaming, "stream": Streaming, "volumio": Streaming,
	"rca": RCA, "xlr": XLR, "usb": USB, "coax": Coax, "phono": Phono,
	"optical1": Optical1, "opt1": Optical1, "optical 1": Optical1, "ch 1": Optical1,
	"optical2": Optical2, "opt2": Optical2, "optical 2": Optical2, "ch 2": Optical2,
	"aes": AES, "aes-3": AES, "aes3": AES,
}

// ParseSource accepts canonical names and the labels the stock UI uses ("opt 1", "AES-3", …).
func ParseSource(s string) (Source, error) {
	k := strings.ToLower(strings.TrimSpace(s))
	if src, ok := sourceAliases[k]; ok {
		return src, nil
	}
	if src, ok := sourceAliases[strings.ReplaceAll(k, " ", "")]; ok {
		return src, nil
	}
	return "", invalid("unknown source %q (want one of %v)", s, Sources)
}

// SourceFrom derives the current source from the selected items of Mode, Digital Input and Analogue Input
// Selection, as the stock UI does.
func SourceFrom(mode, digital, analogue int) Source {
	switch mode {
	case 0:
		return [...]Source{Optical1, Optical2, Coax, AES}[clamp(digital, 0, 3)]
	case 1:
		switch analogue {
		case 1:
			return XLR
		case 3:
			return Phono
		default:
			return RCA
		}
	case 2:
		return Streaming
	case 3:
		return USB
	default:
		return Setup
	}
}

// Trim is one output channel's trim, mute and polarity.
type Trim struct {
	DB       float64 `json:"db"`
	Muted    bool    `json:"muted"`
	Inverted bool    `json:"inverted"`
}

// State is the mixer-derived state of the unit. Profile, delay and PEQ state live alongside it in the gateway.
type State struct {
	VolumeDB float64 `json:"volumeDb"`
	Muted    bool    `json:"muted"`
	Source   Source  `json:"source"`
	Trims    [8]Trim `json:"trims"`
	mode     int
	digital  int
	analogue int
	control  int // Control's last command, valid when hasCtrl
	hasCtrl  bool
	// cmd is a source command the unit acknowledged (Command): the source for CommandHold, while the unit's reports
	// name it, the source before it or the previous command (they trail switches, and a previous switch's report can
	// arrive after a later command). A report naming any other source, or setup, is someone else's choice and ends
	// the hold at once. Empty: none.
	cmd     Source
	cmdAt   time.Time
	cmdFrom Source // what the reports said when the command was acknowledged
	cmdPrev Source // the command before it
}

// CommandHold is how long an acknowledged source command outranks the unit's own reports.
var CommandHold = 8 * time.Second

var trimName = regexp.MustCompile(`^Gain ([0-7])( Mute| Invert)?$`)

// Apply folds one element into the state and reports whether anything visible changed.
func (s *State) Apply(e Element) bool {
	before := *s
	switch e.Name {
	case "Master":
		if db := firstDB(e); db != nil {
			s.VolumeDB = *db
		}
	case "Master Mute":
		if sw := firstSwitch(e); sw != nil {
			s.Muted = *sw == 1
		}
	case "Mode":
		s.mode = e.Enum.Selected
	case "Digital Input":
		s.digital = e.Enum.Selected
	case "Analogue Input Selection":
		s.analogue = e.Enum.Selected
	case "Control":
		s.control, s.hasCtrl = e.Enum.Selected, true
	default:
		m := trimName.FindStringSubmatch(e.Name)
		if m == nil {
			return false
		}
		ch := int(m[1][0] - '0')
		switch m[2] {
		case "":
			if db := firstDB(e); db != nil {
				s.Trims[ch].DB = *db
			}
		case " Mute":
			if sw := firstSwitch(e); sw != nil {
				s.Trims[ch].Muted = *sw == 1
			}
		case " Invert":
			if sw := firstSwitch(e); sw != nil {
				s.Trims[ch].Inverted = *sw == 1
			}
		}
	}
	s.derive()
	return *s != before
}

// Command records a Control command (0–10) the unit acknowledged. A source (0–8) is the source at once: the unit
// reports Mode and the input selections moments later, and until then the old ones.
func (s *State) Command(idx int) bool {
	before := *s
	s.control, s.hasCtrl = idx, true
	prev := s.cmd
	s.cmd = ""
	if idx >= 0 && idx < len(Sources) {
		s.cmd, s.cmdAt, s.cmdFrom, s.cmdPrev = Sources[idx], time.Now(), s.reported(), prev
	}
	s.derive()
	return *s != before
}

// Refresh re-derives the source, ending a hold whose time is up; call it once CommandHold has passed after a
// Command, since the unit may report nothing more.
func (s *State) Refresh() bool {
	before := *s
	s.derive()
	return *s != before
}

// reported is the source as the unit's own Mode and input selections say.
func (s *State) reported() Source {
	src := SourceFrom(s.mode, s.digital, s.analogue)
	// Leaving setup can leave Mode at "Speaker Calibration" while the unit plays the source Control last selected
	// (API-MAP §3.6). A source command (0–8) is then the truth; 9 and 10 still mean setup.
	if src == Setup && s.hasCtrl && s.control >= 0 && s.control < len(Sources) {
		src = Sources[s.control]
	}
	return src
}

func (s *State) derive() {
	if s.cmd != "" {
		rep := s.reported()
		other := rep != s.cmd && rep != s.cmdFrom && rep != s.cmdPrev
		if time.Since(s.cmdAt) >= CommandHold || other || rep == Setup {
			s.cmd = "" // the hold is over, or someone else chose: the unit's reports rule
		}
	}
	s.Source = s.reported()
	if s.cmd != "" {
		s.Source = s.cmd
	}
}

// Control is the last "Control" command the state has seen, and whether it has seen one.
func (s *State) Control() (int, bool) { return s.control, s.hasCtrl }

// Mode is the unit's last reported "Mode" item (ModeCalibration in setup).
func (s *State) Mode() int { return s.mode }

// ControlElement is the element a Control command produces, for recording a write the unit acknowledged.
func ControlElement(idx int) Element {
	return Element{Name: "Control", IsEnum: true, Enum: Enum{Selected: idx}}
}

func firstDB(e Element) *float64 {
	if len(e.Channels) == 0 {
		return nil
	}
	return e.Channels[0].DB
}

func firstSwitch(e Element) *int {
	if len(e.Channels) == 0 {
		return nil
	}
	return e.Channels[0].Switch
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// Profile is one FIR profile on the unit.
type Profile struct {
	Name      string `json:"name"`
	HasBypass bool   `json:"hasBypass"`
	BuiltIn   bool   `json:"builtIn"`
}

var builtIn = map[string]bool{"headphones": true, "tweeter_protected_allpass": true}

// reserved names cannot be created by rename or import (API-MAP §4).
var reserved = map[string]bool{"fir": true, "headphones": true, "tweeter_protected_allpass": true}

// ParseProfiles derives the profile list from FilterManager.getFilterFileList, sorted by name.
func ParseProfiles(files []string) []Profile {
	set := map[string]bool{}
	for _, f := range files {
		set[f] = true
	}
	var out []Profile
	for _, f := range files {
		if !strings.HasSuffix(f, ".wav") || strings.HasSuffix(f, "_bypass.wav") {
			continue
		}
		name := strings.TrimSuffix(f, ".wav")
		out = append(out, Profile{Name: name, HasBypass: set[name+"_bypass.wav"], BuiltIn: builtIn[name]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ParseCurrentFilter splits FilterManager.getCurrentFilter's file name into profile name and bypass state.
func ParseCurrentFilter(file string) (name string, bypassed bool) {
	if n, ok := strings.CutSuffix(file, "_bypass.wav"); ok {
		return n, true
	}
	return strings.TrimSuffix(file, ".wav"), false
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9 _\-]{2,}$`)

// ValidProfileName applies the stock UI's naming rules.
func ValidProfileName(name string) error {
	switch {
	case !validName.MatchString(name):
		return invalid("profile name %q must be at least 2 characters of letters, digits, space, _ or -", name)
	case strings.HasSuffix(name, "_bypass"):
		return invalid("profile name %q may not end in _bypass", name)
	case reserved[name]:
		return invalid("profile name %q is reserved", name)
	}
	return nil
}

// existingName checks a name that refers to an existing profile before it reaches the unit's file operations.
// Built-in profiles may be selected and duplicated but never renamed or deleted; other reserved names never pass.
func existingName(name string, destructive bool) error {
	switch {
	case !validName.MatchString(name):
		return invalid("profile name %q is not a valid profile name", name)
	case strings.HasSuffix(name, "_bypass"):
		return invalid("profile name %q: use the bypass option instead of the _bypass name", name)
	case reserved[name] && (destructive || !builtIn[name]):
		return invalid("profile %q is reserved and cannot be changed", name)
	}
	return nil
}
