package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/fim/odx/internal/netx"
)

// diagEntry is one log the unit offers at :4321/diagLogs.
type diagEntry struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

var diagClient = netx.Client(60 * time.Second) // the system log is ~350 KB over a slow link

// diagGet fetches path from the unit's status HTTP service. GET only: the unit's web servers are sent nothing else
// (API-MAP §10a).
func (g *Gateway) diagGet(r *http.Request, path string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, g.cfg.DiagURL+path, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := diagClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return b, resp.StatusCode, err
}

// diagListTTL is how long the unit's log list is reused; it is fixed by firmware, so this only saves round trips.
const diagListTTL = 30 * time.Second

func (g *Gateway) diagList(r *http.Request) ([]diagEntry, error) {
	g.diagMu.Lock()
	defer g.diagMu.Unlock()
	if g.diagCache != nil && time.Since(g.diagAt) < diagListTTL {
		return g.diagCache, nil
	}
	b, code, err := g.diagGet(r, "/diagLogs")
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("unit answered HTTP %d for its log list", code)
	}
	var list []diagEntry
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("unit log list: %w", err)
	}
	g.diagCache, g.diagAt = list, time.Now()
	return list, nil
}

func (g *Gateway) getDiagList(w http.ResponseWriter, r *http.Request) {
	if g.cfg.DiagURL == "" {
		fail(w, fmt.Errorf("%w: diagnostic logs not configured", errNotFound))
		return
	}
	list, err := g.diagList(r)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// getDiagLog returns one log as plain text. Only ids the unit itself lists are fetched.
func (g *Gateway) getDiagLog(w http.ResponseWriter, r *http.Request) {
	if g.cfg.DiagURL == "" {
		fail(w, fmt.Errorf("%w: diagnostic logs not configured", errNotFound))
		return
	}
	id := r.PathValue("id")
	list, err := g.diagList(r)
	if err != nil {
		fail(w, err)
		return
	}
	known := false
	for _, e := range list {
		known = known || e.ID == id
	}
	if !known {
		fail(w, fmt.Errorf("%w: the unit has no log %q", errNotFound, id))
		return
	}
	b, code, err := g.diagGet(r, "/diagLog?id="+url.QueryEscape(id))
	if err != nil {
		fail(w, err)
		return
	}
	if code != http.StatusOK {
		fail(w, fmt.Errorf("unit answered HTTP %d for log %q", code, id))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}
