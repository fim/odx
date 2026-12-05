package deploy

import (
	"strings"
	"testing"
)

// The after-install check waits for the new gateway to reach the unit. A gateway that does not answer yet (it is
// still starting) must not stop the installer before it has said anything: the check is there to warn.
func TestTheAfterInstallCheckWarnsWhenTheGatewayDoesNotAnswer(t *testing.T) {
	f := newFakeGateway(t)
	f.set("/api/state", "") // 404, empty body: what a gateway still starting looks like to curl -s
	// Forced past the guards, which would refuse a port without /api/state before anything is installed.
	code, out, _, _ := installIn(t, t.TempDir(), f.srv.URL, ":", "ODX_INSTALL_CHECK_WAIT=0", "ODX_FORCE_INSTALL=1")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "has not reached the unit") {
		t.Errorf("no warning:\n%s", out)
	}
}

// When macOS refuses the new binary the local network, the gateway's state says so ("no route to host"): the
// installer names the setting to change, whatever the log holds.
func TestTheAfterInstallCheckNamesLocalNetworkFromTheGatewaysState(t *testing.T) {
	f := newFakeGateway(t)
	f.set("/api/state", `{"connected":false,"error":"jrpc: dial ws://unit.local:9001: dial tcp4 192.0.2.11:9001: connect: no route to host"}`)
	code, out, _, _ := installIn(t, t.TempDir(), f.srv.URL, ":", "ODX_INSTALL_CHECK_WAIT=0")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "Local Network") {
		t.Errorf("does not name Local Network:\n%s", out)
	}
}

// A connected gateway gets no warning.
func TestTheAfterInstallCheckIsQuietWhenConnected(t *testing.T) {
	f := newFakeGateway(t)
	f.set("/api/state", `{"connected":true}`)
	code, out, _, _ := installIn(t, t.TempDir(), f.srv.URL, ":", "ODX_INSTALL_CHECK_WAIT=0")
	if code != 0 || strings.Contains(out, "has not reached") || strings.Contains(out, "Local Network") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}
