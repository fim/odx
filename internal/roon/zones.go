package roon

import (
	"strings"
	"time"
)

// Zone is a zone as com.roonlabs.transport:2 describes it (node-roon-api-transport lib.js, the Zone and Output
// classes). Only what the gateway reads is kept.
type Zone struct {
	ZoneID       string      `json:"zone_id"`
	DisplayName  string      `json:"display_name"`
	State        string      `json:"state"` // "playing", "paused", "loading", "stopped"
	Outputs      []Output    `json:"outputs"`
	NowPlaying   *NowPlaying `json:"now_playing,omitempty"`
	SeekPosition *float64    `json:"seek_position,omitempty"`
}

// Output is one of a zone's outputs.
type Output struct {
	OutputID    string `json:"output_id"`
	ZoneID      string `json:"zone_id"`
	DisplayName string `json:"display_name"`
}

// NowPlaying is a zone's now_playing.
type NowPlaying struct {
	SeekPosition *float64 `json:"seek_position,omitempty"` // seconds
	Length       float64  `json:"length,omitempty"`        // seconds; 0 when unknown (a radio stream)
	ImageKey     string   `json:"image_key,omitempty"`
	OneLine      Lines    `json:"one_line"`
	TwoLine      Lines    `json:"two_line"`
	ThreeLine    Lines    `json:"three_line"`
}

// Lines is a now_playing display's text.
type Lines struct {
	Line1 string `json:"line1,omitempty"`
	Line2 string `json:"line2,omitempty"`
	Line3 string `json:"line3,omitempty"`
}

// Track is what Roon says plays in a zone.
type Track struct {
	Zone                 string // the zone's display name
	State                string
	Title, Artist, Album string
	Duration             time.Duration // 0 when unknown
	Position             time.Duration // where Roon says the zone is, run on to now while it plays
	ImageKey             string
}

// track reads z's now playing. at is when its seek position arrived; now, when it is asked (zero: the position as
// given).
func (z Zone) track(at, now time.Time) Track {
	t := Track{Zone: z.DisplayName, State: z.State}
	np := z.NowPlaying
	if np == nil {
		return t
	}
	switch {
	case np.ThreeLine.Line1 != "":
		t.Title, t.Artist, t.Album = np.ThreeLine.Line1, np.ThreeLine.Line2, np.ThreeLine.Line3
	case np.TwoLine.Line1 != "":
		t.Title, t.Artist = np.TwoLine.Line1, np.TwoLine.Line2
	default:
		t.Title = np.OneLine.Line1
	}
	t.Duration = seconds(np.Length)
	t.ImageKey = np.ImageKey
	seek := np.SeekPosition
	if seek == nil {
		seek = z.SeekPosition
	}
	if seek != nil {
		t.Position = seconds(*seek)
		if z.State == "playing" && !at.IsZero() && now.After(at) {
			t.Position += now.Sub(at)
		}
		if t.Duration > 0 && t.Position > t.Duration {
			t.Position = t.Duration
		}
	}
	return t
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// holds reports whether z carries the player: its own name or one of its outputs' names contains the player's.
func (z Zone) holds(player string) bool {
	p := strings.ToLower(strings.TrimSpace(player))
	if p == "" {
		return false
	}
	if strings.Contains(strings.ToLower(z.DisplayName), p) {
		return true
	}
	for _, o := range z.Outputs {
		if strings.Contains(strings.ToLower(o.DisplayName), p) {
			return true
		}
	}
	return false
}

// Match finds the zone playing to the player: one whose name or an output's name contains the player's name and
// that has something on (playing preferred, then paused or loading). With fallback (the session is known to come
// from Roon), when no zone carries the name, the one zone that is playing is taken; two playing is no answer.
func Match(zones []Zone, player string, fallback bool) (Zone, bool) {
	rank := func(z Zone) int {
		if z.NowPlaying == nil {
			return 0
		}
		switch z.State {
		case "playing":
			return 3
		case "loading", "paused":
			return 2
		}
		return 0
	}
	var best Zone
	bestRank := 0
	for _, z := range zones {
		if r := rank(z); r > bestRank && z.holds(player) {
			best, bestRank = z, r
		}
	}
	if bestRank > 0 {
		return best, true
	}
	if !fallback {
		return Zone{}, false
	}
	var playing []Zone
	for _, z := range zones {
		if rank(z) == 3 {
			playing = append(playing, z)
		}
	}
	if len(playing) == 1 {
		return playing[0], true
	}
	return Zone{}, false
}
