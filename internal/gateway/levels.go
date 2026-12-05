package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fim/odx/internal/jrpc"
	"github.com/fim/odx/internal/levels"
)

// meterHub holds the :9002 connection open only while someone watches the meters. The stock UI keeps it open
// permanently, which costs the unit's slow network link for nothing.
type meterHub struct {
	mu     sync.Mutex
	subs   map[chan levels.Levels]struct{}
	cancel context.CancelFunc // non-nil while a connection is running
	linger *time.Timer
}

// subscribeLevels returns a channel of level frames (only the newest is kept for a slow reader) and an unsubscribe
// function. The first subscriber starts the meter connection; it closes LevelsLinger after the last one leaves.
func (g *Gateway) subscribeLevels() (<-chan levels.Levels, func(), error) {
	if g.cfg.LevelsURL == "" {
		return nil, nil, errors.New("level meters not configured")
	}
	h := &g.meters
	ch := make(chan levels.Levels, 1)
	h.mu.Lock()
	if h.subs == nil {
		h.subs = map[chan levels.Levels]struct{}{}
	}
	h.subs[ch] = struct{}{}
	if h.linger != nil {
		h.linger.Stop()
		h.linger = nil
	}
	if h.cancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		h.cancel = cancel
		go g.runLevels(ctx)
	}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.subs, ch)
		if len(h.subs) == 0 && h.cancel != nil && h.linger == nil {
			h.linger = time.AfterFunc(g.cfg.LevelsLinger, func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				if len(h.subs) == 0 && h.cancel != nil {
					h.cancel()
					h.cancel = nil
				}
				h.linger = nil
			})
		}
	}, nil
}

func (g *Gateway) broadcastLevels(l levels.Levels) {
	h := &g.meters
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case <-ch: // drop the frame the reader has not taken yet
		default:
		}
		ch <- l
	}
}

// runLevels keeps a meter connection until ctx ends, reconnecting after a second if it drops.
func (g *Gateway) runLevels(ctx context.Context) {
	for ctx.Err() == nil {
		if err := g.levelsSession(ctx); err != nil && ctx.Err() == nil {
			g.log.Warn("level meter connection", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (g *Gateway) levelsSession(ctx context.Context) error {
	var layout atomic.Pointer[levels.Layout] // pushes may arrive before the layout has been read
	handlers := map[string]jrpc.Handler{
		"IOLevel.updateFIRLevels": func(_ context.Context, args []json.RawMessage) (any, error) {
			l := layout.Load()
			if l == nil || len(args) == 0 {
				return "ok", nil
			}
			lv, err := levels.DecodePush(args[0], *l)
			if err != nil {
				return nil, err
			}
			g.broadcastLevels(lv)
			return "ok", nil
		},
	}
	dctx, cancel := context.WithTimeout(ctx, g.cfg.CallTimeout)
	defer cancel()
	conn, err := jrpc.Dial(dctx, g.cfg.LevelsURL, handlers)
	if err != nil {
		return err
	}
	defer conn.Close()
	var l levels.Layout
	for _, f := range []struct {
		method string
		into   *int
	}{
		{"IOLevels.getFIFOHeaderCnt", &l.HeaderCount}, {"IOLevels.getFIFOOffset", &l.HeaderOffset},
		{"IOLevels.getInChCnt", &l.Inputs}, {"IOLevels.getOutChCnt", &l.Outputs},
	} {
		raw, err := conn.Call(dctx, f.method)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, f.into); err != nil {
			return fmt.Errorf("%s: %w", f.method, err)
		}
	}
	layout.Store(&l)
	select {
	case <-ctx.Done():
		return nil
	case <-conn.Done():
		return conn.Err()
	}
}

// levelsEvents streams meter frames as Server-Sent Events ("levels": {"in": [dBFS…], "out": [dBFS…]}).
func (g *Gateway) levelsEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, errors.New("streaming unsupported"))
		return
	}
	ch, unsubscribe, err := g.subscribeLevels()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, apiError{Error: err.Error()})
		return
	}
	defer unsubscribe()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case l := <-ch:
			b, _ := json.Marshal(l)
			if _, err := fmt.Fprintf(w, "event: levels\ndata: %s\n\n", b); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
