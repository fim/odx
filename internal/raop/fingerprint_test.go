package raop

import (
	"strings"
	"testing"
)

// What a sender says about itself, for telling senders apart (Roon calls itself iTunes): the header names, the
// identity headers' values and the SDP's origin and session lines, never its keys.
func TestSenderFingerprint(t *testing.T) {
	req := &request{method: "ANNOUNCE", header: map[string]string{
		"user-agent": "iTunes/11.0.4 (Windows; N)", "cseq": "2", "dacp-id": "ABCD", "active-remote": "123",
		"content-type": "application/sdp",
	}, body: []byte("v=0\r\no=iTunes 3413821438 0 IN IP4 192.0.2.170\r\ns=iTunes\r\nc=IN IP4 192.0.2.170\r\na=rsaaeskey:SECRET\r\na=aesiv:SECRET\r\n")}
	got := senderFingerprint(req)
	for _, want := range []string{"user-agent=iTunes/11.0.4 (Windows; N)", "dacp-id", "o=iTunes 3413821438", "s=iTunes", "active-remote"} {
		if !strings.Contains(got, want) {
			t.Errorf("fingerprint %q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "SECRET") || strings.Contains(got, "ABCD") || strings.Contains(got, "123") {
		t.Fatalf("fingerprint %q shows a key or a remote-control id", got)
	}
}
