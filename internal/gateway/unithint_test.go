package gateway_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/unit"
)

// A unit that cannot be reached says where the gateway looked and which flag names another place: the default is
// DEQX's factory host name, which a unit on another network setup may not answer to.
func TestAnUnreachableUnitNamesTheFlagThatSetsItsAddress(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // nothing listens there now
	hint := "the unit is looked for at " + addr + "; pass serve --unit"
	gw := gateway.New(gateway.Config{
		RPCURL: "ws://" + addr, UnitHint: hint, Limits: unit.Limits{MaxVolumeDB: -30}, CallTimeout: time.Second,
		Backoff: 20 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { gw.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(5 * time.Second)
	for {
		s := gw.Snapshot()
		if !s.Connected && strings.HasSuffix(s.Error, " ("+hint+")") && s.Error != " ("+hint+")" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("state error %q, want the dial's error followed by the hint", s.Error)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Entering setup mode answers with where DEQX's setup app is on the unit this gateway is configured for.
func TestSetupAnswersWithTheConfiguredUnitsSetupApp(t *testing.T) {
	h := startWith(t, newFakeUnit(t), gateway.Config{SetupURL: "https://192.0.2.7:5432/"})
	code, out := h.do("POST", "/api/setup", `{"on":true}`)
	if code != 200 || out["setup"] != true || out["setupUrl"] != "https://192.0.2.7:5432/" {
		t.Fatalf("POST /api/setup: %d %v", code, out)
	}
}
