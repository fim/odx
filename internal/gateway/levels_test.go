package gateway_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/jrpc/jrpctest"
	"github.com/fim/odx/internal/unit"
)

// fakeLevels is the unit's :9002 service: the layout getters, and pushes of one frame at a time.
func fakeLevels(t *testing.T) *jrpctest.Server {
	num := func(n int) jrpctest.Method { return func([]json.RawMessage) (any, error) { return n, nil } }
	return jrpctest.New(t, map[string]jrpctest.Method{
		"IOLevels.getFIFOHeaderCnt": num(4), "IOLevels.getFIFOOffset": num(0),
		"IOLevels.getInChCnt": num(2), "IOLevels.getOutChCnt": num(8),
	})
}

func pushFrame(t *testing.T, srv *jrpctest.Server, in0 int32) {
	t.Helper()
	ints := []int32{0, 1, 2, 3, in0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	data := make([]int, 0, 4*len(ints))
	for _, v := range ints {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(v))
		for _, x := range b {
			data = append(data, int(x))
		}
	}
	srv.Notify(context.Background(), "IOLevel.updateFIRLevels", map[string]any{"type": "Buffer", "data": data})
}

func TestLevelsStreamOnlyWhileWatched(t *testing.T) {
	fu := newFakeUnit(t)
	lv := fakeLevels(t)
	gw := gateway.New(gateway.Config{RPCURL: fu.URL(), LevelsURL: lv.URL, Limits: unit.Limits{MaxVolumeDB: -10},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), LevelsLinger: 100 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go gw.Run(ctx)
	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()

	if n := lv.Clients(); n != 0 {
		t.Fatalf("%d meter connections before anyone watches", n)
	}
	reqCtx, stop := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(reqCtx, "GET", srv.URL+"/api/levels", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content-type %q", resp.Header.Get("Content-Type"))
	}
	got := make(chan map[string][]float64, 8)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m map[string][]float64
				if json.Unmarshal([]byte(d), &m) == nil {
					got <- m
				}
			}
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for lv.Clients() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no meter connection while watching")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // handshake done
	pushFrame(t, lv, 2147483647/10)    // -20 dBFS on input L
	select {
	case m := <-got:
		if v := m["in"][0]; v < -20.1 || v > -19.9 {
			t.Fatalf("in[0] = %v, want -20", v)
		}
		if len(m["out"]) != 8 {
			t.Fatalf("out = %v", m["out"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no levels event")
	}
	stop()
	resp.Body.Close()
	deadline = time.Now().Add(2 * time.Second)
	for lv.Clients() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("meter connection kept open after the last viewer left")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDiagnosticLogsAreProxiedReadOnly(t *testing.T) {
	var gotPaths []string
	unitHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.Method+" "+r.URL.String())
		switch r.URL.Path {
		case "/diagLogs":
			io.WriteString(w, `[{"id":"system","label":"System state"},{"id":"crash","label":"crash log"}]`)
		case "/diagLog":
			io.WriteString(w, "log for "+r.URL.Query().Get("id"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer unitHTTP.Close()
	fu := newFakeUnit(t)
	gw := gateway.New(gateway.Config{RPCURL: fu.URL(), DiagURL: unitHTTP.URL, Limits: unit.Limits{MaxVolumeDB: -10},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()

	listCalls := func() int {
		n := 0
		for _, p := range gotPaths {
			if strings.HasSuffix(p, "/diagLogs") {
				n++
			}
		}
		return n
	}
	resp, err := http.Get(srv.URL + "/api/diag")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"system"`) {
		t.Fatalf("list: %d %s", resp.StatusCode, body)
	}
	resp, _ = http.Get(srv.URL + "/api/diag/crash")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "log for crash" {
		t.Fatalf("crash log: %d %q", resp.StatusCode, body)
	}
	resp, _ = http.Get(srv.URL + "/api/diag/..%2Fetc")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown id: %d", resp.StatusCode)
	}
	if n := listCalls(); n != 1 {
		t.Fatalf("the log list was fetched %d times for one list and two logs; it should be cached", n)
	}
	for _, p := range gotPaths {
		if !strings.HasPrefix(p, "GET ") {
			t.Fatalf("non-GET request reached the unit: %s (its web servers are sent GET only)", p)
		}
	}
}
