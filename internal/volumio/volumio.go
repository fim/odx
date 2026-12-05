// Package volumio is a minimal client for the streamer module's Volumio REST API (:3000).
package volumio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fim/odx/internal/netx"
)

// NowPlaying is the subset of /api/v1/getState the gateway exposes.
type NowPlaying struct {
	Status     string `json:"status"`
	Title      string `json:"title"`
	Artist     string `json:"artist"`
	Album      string `json:"album"`
	AlbumArt   string `json:"albumart"`
	TrackType  string `json:"trackType"`
	SampleRate string `json:"samplerate"`
	BitDepth   string `json:"bitdepth"`
	Seek       int64  `json:"seek"`
	Duration   int64  `json:"duration"`
	Service    string `json:"service"`
	URI        string `json:"uri"` // what is loaded: for a gateway-served signal, its URL
}

// Commands are the transport commands the gateway allows.
var Commands = map[string]bool{"play": true, "pause": true, "stop": true, "toggle": true, "next": true, "prev": true}

type Client struct {
	base string
	http *http.Client
}

func New(baseURL string) *Client {
	return &Client{base: strings.TrimRight(baseURL, "/"), http: netx.Client(5 * time.Second)}
}

// NowPlaying reads the player state.
func (c *Client) NowPlaying(ctx context.Context) (*NowPlaying, error) {
	var np NowPlaying
	if err := c.get(ctx, "/api/v1/getState", &np); err != nil {
		return nil, err
	}
	if strings.HasPrefix(np.AlbumArt, "/") {
		np.AlbumArt = c.base + np.AlbumArt
	}
	return &np, nil
}

// Command sends one transport command.
func (c *Client) Command(ctx context.Context, cmd string) error {
	if !Commands[cmd] {
		return fmt.Errorf("volumio: unknown command %q", cmd)
	}
	return c.get(ctx, "/api/v1/commands/?cmd="+url.QueryEscape(cmd), nil)
}

// Host is the streamer's host name or address, as configured.
func (c *Client) Host() string {
	u, err := url.Parse(c.base)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// ReplaceAndPlay replaces the queue with one stream at uri and plays it. Volumio fetches uri itself, so it must be
// reachable from the streamer. Any AirPlay or other session on the streamer is replaced (verified 2026-11-10 on the
// unit's Volumio 3.912: a gateway-served WAV played as a "webradio" item).
func (c *Client) ReplaceAndPlay(ctx context.Context, title, uri string) error {
	b, _ := json.Marshal(map[string]any{"item": map[string]string{"service": "webradio", "type": "webradio", "title": title, "uri": uri}})
	var reply struct {
		Response string `json:"response"`
		Error    string `json:"error"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/replaceAndPlay", b, &reply); err != nil {
		return err
	}
	if !strings.EqualFold(reply.Response, "success") {
		msg := reply.Error
		if msg == "" {
			msg = reply.Response
		}
		return fmt.Errorf("volumio: replaceAndPlay refused: %q", msg)
	}
	return nil
}

func (c *Client) get(ctx context.Context, path string, into any) error {
	return c.do(ctx, http.MethodGet, path, nil, into)
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, into any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("volumio: %w", err)
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("volumio: read: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("volumio: %s: HTTP %d", path, resp.StatusCode)
	}
	if into == nil {
		return nil
	}
	if err := json.Unmarshal(reply, into); err != nil {
		return fmt.Errorf("volumio: decode %s: %w", path, err)
	}
	return nil
}
