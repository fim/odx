package volumio_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fim/odx/internal/volumio"
)

func TestReplaceAndPlaySendsAWebradioItem(t *testing.T) {
	var method, path, ctype string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, ctype = r.Method, r.URL.Path, r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Write([]byte(`{"response":"success"}`))
	}))
	defer srv.Close()
	err := volumio.New(srv.URL).ReplaceAndPlay(context.Background(), "odx sweep L", "http://192.0.2.170:7341/api/sweep.wav?ch=L")
	if err != nil {
		t.Fatal(err)
	}
	if method != "POST" || path != "/api/v1/replaceAndPlay" || ctype != "application/json" {
		t.Fatalf("request %s %s (%s)", method, path, ctype)
	}
	item, _ := body["item"].(map[string]any)
	if item["service"] != "webradio" || item["type"] != "webradio" || item["title"] != "odx sweep L" ||
		item["uri"] != "http://192.0.2.170:7341/api/sweep.wav?ch=L" {
		t.Fatalf("item %v", body)
	}
}

func TestReplaceAndPlayRefusalIsAnError(t *testing.T) {
	for _, reply := range []string{`{"response":"error","error":"nope"}`, `not json`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(reply)) }))
		err := volumio.New(srv.URL).ReplaceAndPlay(context.Background(), "x", "http://h/x.wav")
		srv.Close()
		if err == nil {
			t.Errorf("reply %s accepted", reply)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) }))
	defer srv.Close()
	if err := volumio.New(srv.URL).ReplaceAndPlay(context.Background(), "x", "http://h/x.wav"); err == nil {
		t.Error("HTTP 500 accepted")
	}
}

func TestNowPlayingCarriesTheURI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"play","service":"webradio","seek":1234,"uri":"http://h/x.wav"}`))
	}))
	defer srv.Close()
	np, err := volumio.New(srv.URL).NowPlaying(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if np.URI != "http://h/x.wav" || np.Seek != 1234 || np.Status != "play" {
		t.Fatalf("%+v", np)
	}
}

func TestHost(t *testing.T) {
	if h := volumio.New("http://deqx-gen-4.local:3000/").Host(); h != "deqx-gen-4.local" {
		t.Fatalf("host %q", h)
	}
}
