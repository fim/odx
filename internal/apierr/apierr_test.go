package apierr_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/fim/odx/internal/apierr"
)

func TestParse(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   string
	}{
		{422, `{"error":"unit: -5.0 dB is above the ceiling of -10.0 dB"}`, "unit: -5.0 dB is above the ceiling of -10.0 dB"},
		{502, "upstream said no\n", "upstream said no"},                  // a body that is not the gateway's JSON
		{404, `{"error":""}`, `{"error":""}`},                            // no reason in it: the body is all there is
		{503, "", "HTTP 503 Service Unavailable"},                        // nothing at all
		{500, strings.Repeat("x", 1000), strings.Repeat("x", 500) + "…"}, // a page of HTML is cut short
	} {
		e := apierr.Parse(c.status, []byte(c.body))
		if e.Status != c.status || e.Message != c.want || e.Error() != c.want {
			t.Errorf("Parse(%d, %.30q) = %d %q", c.status, c.body, e.Status, e.Message)
		}
	}
}

func TestRead(t *testing.T) {
	resp := &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(`{"error":"a sweep is already running"}`))}
	if e := apierr.Read(resp); e.Status != 409 || e.Message != "a sweep is already running" {
		t.Fatalf("Read = %+v", e)
	}
}
