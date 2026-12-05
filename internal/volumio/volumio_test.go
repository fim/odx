package volumio_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/fim/odx/internal/volumio"
)

func TestNowPlayingRecorded(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "volumio", "getState.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/getState" {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	defer srv.Close()
	np, err := volumio.New(srv.URL).NowPlaying(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if np.Status != "stop" || np.Title != "Example Radio" || np.TrackType != "webradio" {
		t.Fatalf("now playing = %+v", np)
	}
}

func TestCommand(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Path + "?" + r.URL.RawQuery
		w.Write([]byte(`{"time":1,"response":"play Success"}`))
	}))
	defer srv.Close()
	c := volumio.New(srv.URL)
	if err := c.Command(context.Background(), "play"); err != nil {
		t.Fatal(err)
	}
	if got != "/api/v1/commands/?cmd=play" {
		t.Fatalf("request = %s", got)
	}
	if err := c.Command(context.Background(), "rm -rf"); err == nil {
		t.Fatal("unknown command accepted")
	}
}
