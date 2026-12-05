package slimproto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// SlimProto carries audio and transport but nothing about the track. A Lyrion server tells the rest over its
// JSON-RPC interface (POST /jsonrpc.js on its web port, 9000 unless discovery says otherwise), which also takes the
// transport commands. Roon's Squeezebox support has no such interface: with Roon the session has no metadata and
// the transport buttons are sent as the Squeezebox remote's IR codes.

// rpc is the JSON-RPC endpoint of the connected server, as found when the connection was made.
type rpc struct {
	url    string // "" when the server has none
	base   string // "http://host:port", for artwork
	ok     bool   // it answered a request
	locked bool   // it is there but wants a password
}

var errNoRPC = errors.New("slimproto: the server has no JSON-RPC interface")

// call sends one slim.request for player ("" for the server itself) and returns its result.
func (p *Player) call(ctx context.Context, r rpc, player string, cmd ...any) (map[string]any, int, error) {
	if r.url == "" {
		return nil, 0, errNoRPC
	}
	body, err := json.Marshal(map[string]any{"id": 1, "method": "slim.request", "params": []any{player, cmd}})
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("slimproto: JSON-RPC: %s", resp.Status)
	}
	var out struct {
		Result map[string]any `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("slimproto: JSON-RPC: %w", err)
	}
	if out.Result == nil {
		return nil, resp.StatusCode, errors.New("slimproto: JSON-RPC: no result")
	}
	return out.Result, resp.StatusCode, nil
}

// probeRPC finds out whether the server speaks JSON-RPC.
func (p *Player) probeRPC(ctx context.Context, s server) rpc {
	port := s.jsonPort
	if port == 0 {
		port = p.opt.jsonPort
	}
	if port == 0 {
		return rpc{}
	}
	base := "http://" + net.JoinHostPort(s.host, strconv.Itoa(port))
	r := rpc{url: base + "/jsonrpc.js", base: base}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, code, err := p.call(ctx, r, "", "version", "?")
	switch {
	case err == nil:
		r.ok = true
	case code == http.StatusUnauthorized:
		r.locked = true
		r.url = ""
		p.logf("the server's JSON-RPC wants a password: no metadata or transport controls")
	default:
		return rpc{}
	}
	return r
}

// command sends a transport command for this player.
func (p *Player) command(cmd ...any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _, err := p.call(ctx, p.rpcNow(), macString(p.mac), cmd...)
	return err
}

// controls are the transport buttons the connected server can be asked to act on.
func (p *Player) controls(r rpc) streamer.Controls {
	if r.ok {
		return streamer.Controls{
			Play:  func() error { return p.command("play") },
			Pause: func() error { return p.command("pause", 1) },
			Stop:  func() error { return p.command("stop") },
			Next:  func() error { return p.command("playlist", "index", "+1") },
			Prev:  func() error { return p.command("playlist", "index", "-1") },
			Seek:  func(to time.Duration) error { return p.command("time", to.Seconds()) },
		}
	}
	if r.locked {
		return streamer.Controls{}
	}
	// No JSON-RPC (Roon): the buttons of a Squeezebox remote. It has none for stop or seek.
	ir := func(code uint32) func() error {
		return func() error { return p.send(irFrame(p.jiffies(), code)) }
	}
	return streamer.Controls{Play: ir(irPlay), Pause: ir(irPause), Next: ir(irNext), Prev: ir(irPrev)}
}

// nowPlaying asks a Lyrion server what this player is playing (next: what it will play after that, for a track
// that is being buffered while the current one plays out). position is where in the track the server says
// playback is: non-zero at the start of a stream when the listener seeked.
func (p *Player) nowPlaying(ctx context.Context, r rpc, next bool) (m streamer.Meta, position time.Duration, ok bool) {
	res, _, err := p.call(ctx, r, macString(p.mac), "status", "-", 2, "tags:aldcKNx")
	if err != nil {
		return streamer.Meta{}, 0, false
	}
	loop, _ := res["playlist_loop"].([]any)
	cur := text(res["playlist_cur_index"])
	var entry map[string]any
	for i, e := range loop {
		it, _ := e.(map[string]any)
		if it == nil {
			continue
		}
		if text(it["playlist index"]) == cur || (cur == "" && i == 0) {
			entry = it
			if next && text(res["playlist repeat"]) != "1" { // repeat-one plays the same again
				entry = nil
				if i+1 < len(loop) {
					entry, _ = loop[i+1].(map[string]any)
				}
			}
			break
		}
	}
	if entry == nil {
		return streamer.Meta{}, 0, false
	}
	m = streamer.Meta{Title: text(entry["title"]), Artist: text(entry["artist"]), Album: text(entry["album"])}
	if m.Title == "" {
		m.Title = text(entry["remote_title"])
	}
	if d, err := strconv.ParseFloat(text(entry["duration"]), 64); err == nil && d > 0 {
		m.Duration = time.Duration(math.Round(d*1000)) * time.Millisecond
	}
	switch art, cover := text(entry["artwork_url"]), text(entry["coverid"]); {
	case strings.HasPrefix(art, "http://"), strings.HasPrefix(art, "https://"):
		m.ArtURL = art
	case art != "":
		m.ArtURL = r.base + "/" + strings.TrimPrefix(art, "/")
	case cover != "":
		m.ArtURL = r.base + "/music/" + cover + "/cover.jpg"
	}
	if !next {
		if s, err := strconv.ParseFloat(text(res["time"]), 64); err == nil && s > 0 {
			position = time.Duration(math.Round(s*1000)) * time.Millisecond
		}
	}
	return m, position, true
}

// text reads a JSON value the server sends as a string or as a number, depending on its mood.
func text(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return ""
}
