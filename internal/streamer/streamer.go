// Package streamer is the gateway as a network player: protocol front ends (Squeezebox/SlimProto for Roon and Lyrion,
// a UPnP renderer, AirPlay, Spotify Connect) hand decoded audio to one Hub, which keeps a copy as the reference for
// live measurement and plays it to the DEQX through the selected Output: wired (an audio device of this computer, such
// as the DEQX's USB input) or wireless (an endless HTTP stream the DEQX's own streamer plays).
//
// This file is the contract the front ends and the hub are built against (docs/STREAMER.md has the design). Audio
// between them is always signed 32-bit little-endian PCM, interleaved, at the track's own rate: 16- and 24-bit
// sources are left-justified into it, so nothing is resampled or rounded on the way to a bit-perfect output.
package streamer

import (
	"context"
	"errors"
	"io"
	"time"
)

// Format is a track's PCM format. The wire format is always s32le interleaved; Bits is how many of the 32 carry
// signal (16, 24 or 32), for the output and the display.
type Format struct {
	Rate     int `json:"rate"`     // Hz: 44100 … 192000
	Channels int `json:"channels"` // 2 (a mono source is duplicated by its front end)
	Bits     int `json:"bits"`
}

// FrameBytes is the size of one frame (one sample per channel) on the wire.
func (f Format) FrameBytes() int { return 4 * f.Channels }

// Valid reports whether the hub can play f.
func (f Format) Valid() bool {
	return f.Channels == 2 && f.Rate >= 8000 && f.Rate <= 192000 && (f.Bits == 16 || f.Bits == 24 || f.Bits == 32)
}

// Meta is what is known about the track playing; any field may be empty.
type Meta struct {
	Title    string        `json:"title,omitempty"`
	Artist   string        `json:"artist,omitempty"`
	Album    string        `json:"album,omitempty"`
	ArtURL   string        `json:"artUrl,omitempty"` // http(s) URL the gateway can fetch, or a data: URL
	Duration time.Duration `json:"-"`                // 0 when unknown (a radio stream)
}

// Controls are what a front end can do when the listener uses the gateway's own transport buttons; a nil func is a
// control that protocol does not offer (the page hides its button).
type Controls struct {
	Play  func() error
	Pause func() error
	Stop  func() error
	Next  func() error
	Prev  func() error
	Seek  func(to time.Duration) error
}

// ErrPreempted is returned by a Session's calls and writers after another source took the hub.
var ErrPreempted = errors.New("streamer: another source is playing")

// Sink is where a front end plays: the Hub in the gateway, a fake in a front end's tests.
type Sink interface {
	// Open starts a session for source ("squeezebox", "upnp", "airplay", "spotify") as the named controller shows it
	// ("Roon", an iPhone's name…), taking the hub from whichever source had it: the newest listener wins, as on any
	// network player.
	Open(source, controller string, c Controls) (Session, error)
}

// Session is one front end's hold on the hub, from the moment a controller starts playing to it until it stops or
// another source takes over. Its methods are safe for concurrent use.
type Session interface {
	// Begin starts a track. The writer takes s32le interleaved PCM in f and blocks while the hub's buffer is full, so
	// the output's clock paces the source. A new Begin ends the previous track's writer; when f is unchanged the
	// join is gapless. Closing the writer ends the track (the hub plays out what it holds).
	Begin(f Format, m Meta) (io.WriteCloser, error)
	// SetMeta replaces what is shown for the current track (radio titles, late artwork).
	SetMeta(m Meta)
	// SetPosition says where in the track the next frame written belongs: after a seek, or when a controller hands
	// over mid-track. Begin starts a track at 0; the hub counts on from the last position given.
	SetPosition(pos time.Duration)
	// Pause holds playback keeping what is buffered; Resume continues it.
	Pause()
	Resume()
	// Flush drops everything buffered and not yet played: a seek or a skip.
	Flush()
	// Volume reports the level the controller asked for, 0…1. It never makes anything louder than the DEQX's own
	// volume allows: the hub ignores it, or follows it downward only, as the listener chose (docs/STREAMER.md).
	Volume(level float64)
	// Played is how many frames of the current track have left for the output, and when the last of them will be
	// heard as best the output knows: what a front end reports as elapsed time.
	Played() (frames int64, at time.Time)
	// Buffered is how much audio the hub holds unplayed.
	Buffered() time.Duration
	// Done is closed when the session is over without the front end closing it: preempted, or the hub shut down.
	Done() <-chan struct{}
	// Close ends the session; what is buffered plays out unless Flush came first.
	Close() error
}

// Track is what the hub's writer for a track (Begin's result) also is: a front end that needs to know how far THIS
// track has got, rather than whichever track the output is on, asks it. Across a gapless join Session.Played still
// counts the previous track until the output reaches the new one (the hub holds about 2 s); Track.Played is 0 until
// then, and from the first frame heard it counts this track's own.
type Track interface {
	io.WriteCloser
	// Played is how many of this track's frames have left for the output, and when the last of them will be heard.
	Played() (frames int64, at time.Time)
}

// Decoder turns a compressed stream into the hub's PCM. The gateway's is ffmpeg (as capture and media use it); a
// front end takes one as a dependency so its tests can pass a fake.
type Decoder interface {
	// Decode reads enc (codec is a hint: "flac", "mp3", "aac", "alac", "ogg", "wav", "pcm" or "" to probe; for "pcm"
	// in describes the raw input) and returns the format found and s32le interleaved PCM. Closing the reader stops
	// the decoder.
	Decode(ctx context.Context, enc io.Reader, codec string, in Format) (Format, io.ReadCloser, error)
}

// Frontend is one protocol's listener (SlimProto, UPnP, AirPlay, Spotify). The gateway starts each enabled one with
// Run and stops it by cancelling ctx; a front end never imports the gateway, only this package.
type Frontend interface {
	ID() string   // "slimproto", "upnp", "airplay", "spotify"
	Name() string // as the Play page lists it: "Roon and Lyrion (Squeezebox)"
	// Run listens and serves until ctx is cancelled; it returns nil then, or the error that stopped it.
	Run(ctx context.Context) error
	Status() Status
}

// Status is a front end's state for the Play page.
type Status struct {
	State  string `json:"state"`            // "starting", "ready", "playing", "error"
	Detail string `json:"detail,omitempty"` // "Visible to Roon as “odx”", the error, …
}

// Config is what every front end is built with.
type Config struct {
	Name    string // the player's name as controllers show it: "odx"
	Host    string // the LAN address to bind and advertise (the gateway's own, e.g. 192.0.2.10)
	Dec     Decoder
	Sink    Sink
	Logf    func(format string, args ...any)
	DataDir string // for state a front end keeps (Spotify's credentials, the UPnP UUID)
}
