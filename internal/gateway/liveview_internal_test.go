package gateway

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/fim/odx/internal/live"
)

// While a session runs, its view (the curves are the costly part) is built once per tick and shared by every
// client; a new tick builds it again.
func TestTheLiveViewIsBuiltOncePerTick(t *testing.T) {
	g := New(Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ref := make([]float32, 1<<16)
	eng, err := live.New(live.Config{FS: 48000}, [][]float32{ref})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ls := &liveSession{id: "x", eng: eng, running: true, states: map[string]*liveState{},
		play: &playSession{ctx: ctx, cancel: cancel}}
	for i := 0; i < 5; i++ { // five clients in the same tick
		if v := g.sharedLiveView(ls); v.ID != "x" || v.Live == nil {
			t.Fatalf("view %+v", v)
		}
	}
	if ls.builds != 1 {
		t.Fatalf("built %d times for one tick", ls.builds)
	}
	g.refreshLiveView(ls) // the next tick
	g.sharedLiveView(ls)
	if ls.builds != 2 {
		t.Fatalf("built %d times after a tick", ls.builds)
	}
}
