package status_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fim/odx/internal/jrpc/jrpctest"
	"github.com/fim/odx/internal/status"
)

// replay serves every recorded DeqxStatus getter from fixtures/status-4320.json.
func replay(t *testing.T, without ...string) *jrpctest.Server {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "status-4320.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Calls []struct {
			Method   string `json:"method"`
			Response struct {
				Result json.RawMessage `json:"result"`
			} `json:"response"`
		} `json:"calls"`
	}
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	methods := map[string]jrpctest.Method{}
	for _, c := range fx.Calls {
		res := c.Response.Result
		methods[c.Method] = func([]json.RawMessage) (any, error) { return res, nil }
	}
	for _, m := range without {
		delete(methods, m)
	}
	return jrpctest.New(t, methods)
}

func TestFetchRecorded(t *testing.T) {
	srv := replay(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := status.Fetch(ctx, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if s.Model != "Pre-8" || s.OSRevision != "1.4.177" || s.FWRevision != "1.18" || s.IP != "192.0.2.231" {
		t.Fatalf("identity = %+v", s)
	}
	if s.SampleRateKHz != 192 || s.DACFilter != "40" || s.CloudEnv != "prod" {
		t.Fatalf("audio = %+v", s)
	}
	if s.SourceNames["opt1"] != "opt 1" || s.SourceGains["OPTICAL1"] != 0 || len(s.SourceGains) != 9 {
		t.Fatalf("sources = %v %v", s.SourceNames, s.SourceGains)
	}
	if s.DigitalBoard["SV5D"] != 5.07 || s.AnalogueBoard["S1V2"] != 1.21 || s.FanRPM != 1419 {
		t.Fatalf("boards = %v %v fan %v", s.DigitalBoard, s.AnalogueBoard, s.FanRPM)
	}
	if s.Screensaver.Type != "clock-analogue" || s.Screensaver.DelaySeconds != 31 || s.Screensaver.BrightnessPct != 60 {
		t.Fatalf("screensaver = %+v", s.Screensaver)
	}
	if s.MeasuringRoom {
		t.Fatal("measuring room should be false")
	}
	if s.DiskUsedPct != 46 {
		t.Fatalf("disk = %v", s.DiskUsedPct)
	}
}

func TestUnwrap(t *testing.T) {
	for in, want := range map[string]string{",1.18\n,": "1.18", ",Pre-8,": "Pre-8", "0": "0", ",,": ""} {
		if got := status.Unwrap(in); got != want {
			t.Errorf("Unwrap(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFetchReturnsPartialDataWhenAGetterIsMissing(t *testing.T) {
	srv := replay(t, "DeqxStatus.getCloudServerEnv", "DeqxStatus.readAnaBoardVoltage")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := status.Fetch(ctx, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if s.Model != "Pre-8" || s.FanRPM != 1419 {
		t.Fatalf("partial status lost good fields: %+v", s)
	}
	if len(s.Errors) != 2 {
		t.Fatalf("errors = %v, want 2", s.Errors)
	}
}

func TestFetchFailsWhenUnreachable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := status.Fetch(ctx, "ws://127.0.0.1:1"); err == nil {
		t.Fatal("unreachable status service did not fail")
	}
}
