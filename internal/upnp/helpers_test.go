package upnp

import (
	"context"
	"net/http"
	"net/url"
)

// tracks is every track begun on the hub, across sessions, in order.
func (s *fakeSink) tracks() []fakeWriter {
	s.mu.Lock()
	sessions := append([]*fakeSession(nil), s.sessions...)
	s.mu.Unlock()
	var out []fakeWriter
	for _, fs := range sessions {
		b, _, _, _ := fs.snapshot()
		out = append(out, b...)
	}
	return out
}

// icyFetchForTest speaks to a SHOUTcast server on this machine, as for a control point here.
func icyFetchForTest(ctx context.Context, u *url.URL) (*http.Response, error) {
	return newFetcher(true, nil).fetchICY(ctx, u)
}
