package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/fim/odx/internal/netx"
	"github.com/fim/odx/internal/unit"
)

// Input names (docs/DESIGN.md, "Favourites, notes and input names"). The unit's own names for its inputs come from
// GET :4321/sourceButtonNames, read when a session starts and every LabelPoll after (the stock UI asks every 3.45 s;
// names change only when someone renames an input on the unit). The unit's web servers are sent GET and nothing
// else (API-MAP §10a). A local name (stored with the preferences) takes precedence;
// clearing it shows the unit's name again, or our default. No way to write a name to the unit is known.

// labelClient is short: the names are a few hundred bytes, and a slow answer is simply tried again next time.
var labelClient = netx.Client(5 * time.Second)

// labelState is what the gateway knows of the unit's input names.
type labelState struct {
	unit    map[unit.Source]string // the unit's changed names, from its last good answer
	failing bool                   // the last poll failed (logged once, when it started failing)
}

// fetchUnitLabels reads the unit's input names. GET only.
func (g *Gateway) fetchUnitLabels(ctx context.Context) (map[unit.Source]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.cfg.DiagURL+"/sourceButtonNames", nil)
	if err != nil {
		return nil, err
	}
	resp, err := labelClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return unit.ParseButtonNames(b)
}

// pollLabels reads the unit's input names now and every LabelPoll until ctx ends. A failure keeps the last names
// and is logged once; the recovery is logged once too.
func (g *Gateway) pollLabels(ctx context.Context) {
	t := time.NewTicker(g.cfg.LabelPoll)
	defer t.Stop()
	for {
		names, err := g.fetchUnitLabels(ctx)
		if ctx.Err() != nil {
			return
		}
		g.labelsMu.Lock()
		wasFailing := g.labels.failing
		g.labels.failing = err != nil
		if err == nil {
			g.labels.unit = names
		}
		g.labelsMu.Unlock()
		switch {
		case err != nil && !wasFailing:
			g.log.Warn("the unit's input names are unavailable; keeping the last known (logged once until they are back)", "err", err)
		case err == nil && wasFailing:
			g.log.Info("the unit's input names are readable again")
		}
		if err == nil {
			g.refreshLabels()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// currentLabels resolves every input's shown name from the local names and the unit's.
func (g *Gateway) currentLabels() map[unit.Source]unit.SourceLabel {
	g.labelsMu.Lock()
	names := g.labels.unit
	g.labelsMu.Unlock()
	return unit.ResolveLabels(g.prefs.Data().SourceLabels, names)
}

// refreshLabels publishes the resolved names in the snapshot when they changed.
func (g *Gateway) refreshLabels() {
	ls := g.currentLabels()
	g.update(func(s *Snapshot) bool {
		if sameLabels(s.SourceLabels, ls) {
			return false
		}
		s.SourceLabels = ls
		return true
	})
}

func sameLabels(a, b map[unit.Source]unit.SourceLabel) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
