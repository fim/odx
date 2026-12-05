package raop

import (
	"slices"
	"strings"
)

// identityHeaders are the headers whose values say who the sender is; every other header is shown by name only
// (DACP-ID and Active-Remote reach its remote control, so their values stay out of the log).
var identityHeaders = map[string]bool{"user-agent": true, "x-apple-client-name": true, "client-instance": false}

// senderFingerprint is what a sender says about itself in an ANNOUNCE: its header names, the values of the identity
// headers, and the SDP's origin (o=) and session (s=) lines. Logged once per connection, so senders that give the
// same name (Roon calls itself iTunes) can be told apart. Never the a= lines: they carry the session's keys.
func senderFingerprint(req *request) string {
	names := make([]string, 0, len(req.header))
	for k := range req.header {
		names = append(names, k)
	}
	slices.Sort(names)
	parts := make([]string, 0, len(names)+2)
	for _, k := range names {
		if identityHeaders[k] {
			parts = append(parts, k+"="+req.header[k])
		} else {
			parts = append(parts, k)
		}
	}
	for _, l := range strings.Split(string(req.body), "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "o=") || strings.HasPrefix(l, "s=") {
			parts = append(parts, l)
		}
	}
	return strings.Join(parts, "; ")
}
