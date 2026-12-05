package gateway

import (
	"context"
	"fmt"
	"hash/fnv"
	"strings"

	"github.com/fim/odx/internal/roon"
	"github.com/fim/odx/internal/streamer"
)

// Roon sends a Squeezebox or an AirPlay player audio only, and over AirPlay calls itself "iTunes". The gateway is
// also a read-only Roon extension (internal/roon, docs/ROON.md): when the session playing comes from Roon and Roon
// has a zone playing to this player, what the API shows of the session (title, artist, album, duration, position,
// artwork, and the controller's name) is Roon's. The overlay is applied where the session is shown, not written into
// the hub: the front end still owns the session's own metadata, and the hub knows nothing of Roon.

// roonTrack is what Roon plays to the session from source and controller, when that session comes from Roon. A
// Squeezebox session whose server has no JSON-RPC is Roon's for certain, so the one zone playing will do when none
// carries the player's name; an AirPlay sender calling itself iTunes may be iTunes itself, so only a zone that
// carries the player's name counts.
func (g *Gateway) roonTrack(source, controller string) (roon.Track, bool) {
	c := g.str.roon
	if c == nil {
		return roon.Track{}, false
	}
	switch {
	case source == "squeezebox" && controller == "Roon":
		return c.NowPlaying(g.cfg.Streamer.Name, true)
	case source == "airplay" && strings.EqualFold(controller, "iTunes"):
		return c.NowPlaying(g.cfg.Streamer.Name, false)
	}
	return roon.Track{}, false
}

// roonArtPath is where the page fetches Roon's artwork for image key: the gateway's own artwork endpoint, which
// asks the Core (the page never reaches Roon itself).
func roonArtPath(key string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte("roon\x00" + key))
	return fmt.Sprintf("/api/streamer/art?v=r%08x", h.Sum32())
}

// withRoon puts Roon's now playing over ss, when the session is Roon's; ss.Meta.ArtURL is already the page's path.
func (g *Gateway) withRoon(ss *streamer.SessionState) {
	tr, ok := g.roonTrack(ss.Source, ss.Controller)
	if !ok {
		return
	}
	ss.Controller = "Roon"
	if tr.Title != "" {
		ss.Meta.Title, ss.Meta.Artist, ss.Meta.Album = tr.Title, tr.Artist, tr.Album
	}
	if tr.Duration > 0 {
		ss.Meta.DurationMs = tr.Duration.Milliseconds()
	}
	ss.PositionMs = tr.Position.Milliseconds()
	if tr.ImageKey != "" {
		ss.Meta.ArtURL = roonArtPath(tr.ImageKey)
	}
}

// roonArtwork is Roon's artwork for the session playing, if it is Roon's and Roon has some.
func (g *Gateway) roonArtwork(ctx context.Context) (body []byte, ctype string, handled bool, err error) {
	ss := g.str.hub.State().Session
	if ss == nil {
		return nil, "", false, nil
	}
	tr, ok := g.roonTrack(ss.Source, ss.Controller)
	if !ok || tr.ImageKey == "" {
		return nil, "", false, nil
	}
	body, ctype, err = g.str.roon.Image(ctx, tr.ImageKey)
	if err != nil {
		return nil, "", true, fmt.Errorf("%w: %v", errNotFound, err)
	}
	return body, ctype, true, nil
}

// roonStatus is the extension's state for GET /api/streamer.
func (g *Gateway) roonStatus() roon.Status {
	if g.str.roon == nil {
		return roon.Status{State: "off", Detail: "switched off (serve --roon off)"}
	}
	return g.str.roon.Status()
}
