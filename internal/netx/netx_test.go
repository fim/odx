package netx_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fim/odx/internal/netx"
)

func TestClientResolvesNamesToIPv4AndPassesLiteralsThrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":"):]
	for _, base := range []string{"http://localhost" + port, srv.URL} { // a name, then an IP literal
		resp, err := netx.Client(0).Get(base + "/")
		if err != nil {
			t.Fatalf("%s: %v", base, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != "ok" {
			t.Fatalf("%s: body %q", base, b)
		}
	}
}

func TestUnresolvableNameFailsClearly(t *testing.T) {
	_, err := netx.Client(0).Get("http://no-such-host.invalid:1/")
	if err == nil || !strings.Contains(err.Error(), "no-such-host.invalid") {
		t.Fatalf("err = %v", err)
	}
}
