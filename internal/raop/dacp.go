package raop

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// dacpRemote drives the sender's own transport with DACP, the protocol of Apple's Remote: a sender that can be
// driven says so with DACP-ID and Active-Remote headers and advertises "iTunes_Ctrl_<DACP-ID>" as _dacp._tcp; a
// command is an HTTP GET to that service on the sender, carrying the Active-Remote token.
type dacpRemote struct {
	srv         *Server
	local, host net.IP
	id, token   string
	client      *http.Client

	mu   sync.Mutex
	port int
}

// controls is what the gateway's transport buttons can do with this sender: nothing unless it offered a remote.
func (c *conn) controls() streamer.Controls {
	if !validDACP(c.dacpID, false) || !validDACP(c.activeRem, true) {
		return streamer.Controls{}
	}
	d := &dacpRemote{srv: c.srv, local: c.local, host: c.remote, id: c.dacpID, token: c.activeRem,
		client: &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, Proxy: nil}}}
	cmd := func(name string) func() error { return func() error { return d.send(name) } }
	return streamer.Controls{Play: cmd("play"), Pause: cmd("pause"), Next: cmd("nextitem"), Prev: cmd("previtem")}
}

// validDACP reports whether a header value is what it should be (a hex id, a decimal token): it ends up in a DNS
// name and an HTTP header.
func validDACP(v string, decimal bool) bool {
	if v == "" || len(v) > 32 {
		return false
	}
	for _, c := range v {
		switch {
		case c >= '0' && c <= '9':
		case !decimal && (c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'):
		default:
			return false
		}
	}
	return true
}

func (d *dacpRemote) send(command string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d.mu.Lock()
	port := d.port
	d.mu.Unlock()
	if port == 0 {
		var err error
		if port, err = d.srv.dacpPort(ctx, d.local, d.id); err != nil {
			return fmt.Errorf("airplay: the sender's remote control was not found: %w", err)
		}
		d.mu.Lock()
		d.port = port
		d.mu.Unlock()
	}
	url := "http://" + net.JoinHostPort(d.host.String(), strconv.Itoa(port)) + "/ctrl-int/1/" + command
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Active-Remote", d.token)
	resp, err := d.client.Do(req)
	if err != nil {
		d.mu.Lock()
		d.port = 0 // the sender's remote moves when its app restarts: look again next time
		d.mu.Unlock()
		return fmt.Errorf("airplay: the sender's remote control: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("airplay: the sender refused %q: %s", command, resp.Status)
	}
	return nil
}
