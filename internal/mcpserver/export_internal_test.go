package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// exportStub serves /api/state with a settable updatedAt and /api/profile/export, holding each export until
// release is closed (or answering at once when it is nil) and counting them per profile.
type exportStub struct {
	mu      sync.Mutex
	stamp   string
	counts  map[string]int
	release map[string]chan struct{}
	inside  atomic.Int32
}

func (s *exportStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/state":
		s.mu.Lock()
		stamp := s.stamp
		s.mu.Unlock()
		w.Write([]byte(`{"updatedAt":"` + stamp + `"}`))
	case "/api/profile/export":
		name := r.URL.Query().Get("name")
		s.mu.Lock()
		s.counts[name]++
		rel := s.release[name]
		s.mu.Unlock()
		s.inside.Add(1)
		if rel != nil {
			<-rel
		}
		w.Write([]byte(`{"profileName":"` + name + `"}`))
	default:
		w.Write([]byte(`{}`))
	}
}

func (s *exportStub) count(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[name]
}

func newExportStub(t *testing.T) (*exportStub, *gateway) {
	st := &exportStub{stamp: "t1", counts: map[string]int{}, release: map[string]chan struct{}{}}
	srv := httptest.NewServer(st)
	t.Cleanup(srv.Close)
	return st, &gateway{http: srv.Client(), base: srv.URL}
}

func TestExportIsReusedUntilAWriteOrAStateChange(t *testing.T) {
	st, g := newExportStub(t)
	ctx := context.Background()
	for range 2 {
		if b, err := g.profileExport(ctx, "A"); err != nil || !strings.Contains(string(b), `"A"`) {
			t.Fatalf("export: %s %v", b, err)
		}
	}
	if n := st.count("A"); n != 1 {
		t.Fatalf("%d exports for two reads, want 1", n)
	}
	g.invalidateExports() // what every write tool does after it runs
	g.profileExport(ctx, "A")
	if n := st.count("A"); n != 2 {
		t.Fatalf("after a write: %d exports, want 2", n)
	}
	st.mu.Lock()
	st.stamp = "t2" // the unit changed under another client
	st.mu.Unlock()
	g.profileExport(ctx, "A")
	if n := st.count("A"); n != 3 {
		t.Fatalf("after a state change: %d exports, want 3", n)
	}
}

func TestExportsAreSharedPerProfileAndDoNotBlockOthers(t *testing.T) {
	st, g := newExportStub(t)
	relA := make(chan struct{})
	st.release["A"] = relA
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() { defer wg.Done(); g.profileExport(ctx, "A") }()
	}
	for st.inside.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	// B is not held up behind A's slow export.
	done := make(chan error, 1)
	go func() { _, err := g.profileExport(ctx, "B"); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("profile B waited for profile A's export")
	}
	close(relA)
	wg.Wait()
	if n := st.count("A"); n != 1 {
		t.Fatalf("three concurrent exports of A made %d requests, want 1", n)
	}
}

func TestAWaitingExportHonoursItsContext(t *testing.T) {
	st, g := newExportStub(t)
	rel := make(chan struct{})
	st.release["A"] = rel
	defer close(rel)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := g.profileExport(ctx, "A")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
}

func TestAnExpiredExportIsReleased(t *testing.T) {
	_, g := newExportStub(t)
	g.exportReuse = 20 * time.Millisecond
	g.profileExport(context.Background(), "A")
	deadline := time.Now().Add(2 * time.Second)
	for {
		g.exportMu.Lock()
		n := len(g.exports)
		g.exportMu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the expired export is still held")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
