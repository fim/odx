package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fim/odx/internal/apierr"
)

// gateway is the odx HTTP API the tools call: the gateway's own handler in-process (InProcess), or a running
// gateway over the network (the stdio proxy). Every tool goes through it, so the gateway's checks (the volume
// ceiling, the sweep rules, the profile import checks, the JSON write guard) apply to MCP exactly as to the web UI
// and the CLI.
type gateway struct {
	http *http.Client
	base string // no trailing slash

	// exports keeps profile exports briefly, one per profile: the export tool's summary and the resource it links to
	// would otherwise make the unit produce the same multi-megabyte document twice, a minute each on a busy unit.
	// Concurrent requests for one profile share a single fetch; different profiles do not wait for each other.
	exportMu  sync.Mutex
	exports   map[string]*export
	exportGen uint64 // bumped by invalidateExports; a fetch begun under an older generation is not kept
	// exportReuse is how long an export is served again without asking the unit; 0 means defaultExportReuse.
	exportReuse time.Duration
}

// export is one profile's export, in flight until done is closed.
type export struct {
	done  chan struct{}
	stamp string // the state's updatedAt when the fetch began
	body  []byte
	err   error
}

// defaultExportReuse is how long a profile export is served again without asking the unit.
const defaultExportReuse = 2 * time.Minute

// invalidateExports forgets every kept export. Every write tool calls it after it runs: a profile's EQ, delays,
// trims, name or very existence may have changed.
func (g *gateway) invalidateExports() {
	g.exportMu.Lock()
	defer g.exportMu.Unlock()
	g.exportGen++
	g.exports = nil
}

// profileExport returns a profile's .deqx-profile.json document, reusing a kept export while the gateway's state
// has not changed since it was fetched (its updatedAt moves on any change, by any client) and no write tool has run.
// A caller whose ctx ends stops waiting; the fetch itself carries on for the others and the cache.
func (g *gateway) profileExport(ctx context.Context, name string) ([]byte, error) {
	stamp, err := g.stateStamp(ctx)
	if err != nil {
		return nil, err
	}
	g.exportMu.Lock()
	e := g.exports[name]
	if e == nil || (e.stamp != stamp && isDone(e)) {
		e = &export{done: make(chan struct{}), stamp: stamp}
		if g.exports == nil {
			g.exports = map[string]*export{}
		}
		g.exports[name] = e
		go g.fetchExport(name, e, g.exportGen, context.WithoutCancel(ctx))
	}
	g.exportMu.Unlock()
	select {
	case <-e.done:
		return e.body, e.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func isDone(e *export) bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

func (g *gateway) fetchExport(name string, e *export, gen uint64, ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute) // the gateway bounds the export itself; this is a backstop
	defer cancel()
	e.body, _, e.err = g.raw(ctx, http.MethodGet, "/api/profile/export?name="+url.QueryEscape(name), nil)
	g.exportMu.Lock()
	keep := e.err == nil && gen == g.exportGen && g.exports[name] == e
	if !keep && g.exports[name] == e {
		delete(g.exports, name)
	}
	g.exportMu.Unlock()
	close(e.done)
	if keep {
		reuse := g.exportReuse
		if reuse <= 0 {
			reuse = defaultExportReuse
		}
		time.AfterFunc(reuse, func() { // release the body when it expires
			g.exportMu.Lock()
			defer g.exportMu.Unlock()
			if g.exports[name] == e {
				delete(g.exports, name)
			}
		})
	}
}

// stateStamp is the gateway snapshot's updatedAt, which changes whenever anything about the unit does.
func (g *gateway) stateStamp(ctx context.Context) (string, error) {
	var s struct {
		UpdatedAt string `json:"updatedAt"`
	}
	b, _, err := g.raw(ctx, http.MethodGet, "/api/state", nil)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return "", err
	}
	return s.UpdatedAt, nil
}

// refused words a non-2xx answer from the gateway for a model reading the tool result; errors.As still finds the
// *apierr.Error.
func refused(e *apierr.Error) error {
	return fmt.Errorf("the gateway refused this (HTTP %d %s): %w", e.Status, http.StatusText(e.Status), e)
}

// raw sends one request and returns the answer's body and content type. A JSON body is sent for every method but
// GET (the gateway accepts writes only as application/json); a non-2xx answer becomes an *APIError.
func (g *gateway) raw(ctx context.Context, method, path string, body any) ([]byte, string, error) {
	var rd io.Reader
	if method != http.MethodGet {
		if body == nil {
			body = struct{}{}
		}
		b, err := json.Marshal(body)
		if err != nil {
			return nil, "", err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, rd)
	if err != nil {
		return nil, "", err
	}
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("the odx gateway at %s could not be reached (is `odx serve` running?): %w", g.base, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, "", refused(apierr.Parse(resp.StatusCode, b))
	}
	return b, resp.Header.Get("Content-Type"), nil
}

// json sends a request and decodes the JSON answer into a generic value.
func (g *gateway) json(ctx context.Context, method, path string, body any) (any, error) {
	b, _, err := g.raw(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("the gateway answered something that is not JSON: %w", err)
	}
	return v, nil
}

// firstEvent opens a Server-Sent Events stream and returns the data of the first event named name, giving up after
// wait.
func (g *gateway) firstEvent(ctx context.Context, path, name string, wait time.Duration) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := g.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("no %s event within %s", name, wait)
		}
		return nil, fmt.Errorf("the odx gateway at %s could not be reached: %w", g.base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, refused(apierr.Read(resp))
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	event := ""
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: ") && event == name:
			return json.RawMessage(strings.TrimPrefix(line, "data: ")), nil
		case line == "":
			event = ""
		}
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("no %s event within %s", name, wait)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("the %s stream ended before its first event", name)
}

// InProcess returns an HTTP client whose requests are served by h directly, with no network in between. Responses
// stream: a handler that keeps writing (an event stream) is read as it writes, and closing the body cancels it.
func InProcess(h http.Handler) *http.Client {
	return &http.Client{Transport: handlerTransport{h}}
}

type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	sreq := req.Clone(ctx)
	if sreq.Body == nil {
		sreq.Body = http.NoBody
	}
	sreq.RequestURI = req.URL.RequestURI()
	if sreq.Host == "" {
		sreq.Host = req.URL.Host
	}
	pr, pw := io.Pipe()
	w := &pipeWriter{header: http.Header{}, pw: pw, ready: make(chan struct{})}
	go func() {
		defer func() {
			if p := recover(); p != nil { // as net/http's server would: the process survives a handler's panic
				w.WriteHeader(http.StatusInternalServerError)
				pw.CloseWithError(fmt.Errorf("handler panic: %v", p))
				return
			}
			w.WriteHeader(http.StatusOK) // a handler that wrote nothing answered 200 with no body
			pw.Close()
		}()
		defer sreq.Body.Close() // a RoundTripper closes the request body, whatever happens
		t.h.ServeHTTP(w, sreq)
	}()
	select {
	case <-w.ready:
	case <-ctx.Done():
		cancel()
		pr.Close()
		return nil, ctx.Err()
	}
	return &http.Response{
		Status:     fmt.Sprintf("%d %s", w.status, http.StatusText(w.status)),
		StatusCode: w.status,
		Proto:      "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:        w.sent,
		Body:          &cancelBody{ReadCloser: pr, cancel: cancel},
		ContentLength: -1,
		Request:       req,
	}, nil
}

// pipeWriter is the handler's side of an in-process response.
type pipeWriter struct {
	header http.Header
	sent   http.Header // the header as it was when the status went out
	status int
	pw     *io.PipeWriter
	once   sync.Once
	ready  chan struct{}
}

func (w *pipeWriter) Header() http.Header { return w.header }

func (w *pipeWriter) WriteHeader(code int) {
	w.once.Do(func() {
		w.status, w.sent = code, w.header.Clone()
		close(w.ready)
	})
}

func (w *pipeWriter) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.pw.Write(b)
}

func (w *pipeWriter) Flush() { w.WriteHeader(http.StatusOK) }

// cancelBody ends the handler's request when the reader is done with the answer.
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	b.cancel()
	err := b.ReadCloser.Close()
	if errors.Is(err, io.ErrClosedPipe) {
		return nil
	}
	return err
}
