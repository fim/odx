package gateway_test

import (
	"testing"

	"github.com/fim/odx/internal/gateway"
)

// When the bands cannot be read after a profile switch, the snapshot still holds the previous profile's: it says so
// (peqStale), so a client restoring "what was there" does not write profile A's bands onto B. The next read that
// works clears it. (Code review, 2026-11-14: the failed read was only logged.)
func TestTheSnapshotSaysWhenItsBandsCouldNotBeRead(t *testing.T) {
	h := startSets(t, "")
	selectProfile(t, h, "listening room", false)
	if code, out := h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2}]}`); code != 200 {
		t.Fatalf("put: %d %v", code, out)
	}
	if s := h.gw.Snapshot(); s.PEQStale || len(s.PEQ) != 1 {
		t.Fatalf("before: stale %v, bands %v", s.PEQStale, s.PEQ)
	}
	_, st := h.do("GET", "/api/state", "")
	if _, has := st["peqStale"]; has {
		t.Fatalf("peqStale in a state whose bands were read: %v", st["peqStale"])
	}

	setFake(h, func(f *fakeUnit) { f.failPEQRead = true })
	if code, out := h.do("POST", "/api/profile", `{"name":"tweeter_protected_allpass","bypass":false}`); code != 200 {
		t.Fatalf("profile: %d %v", code, out)
	}
	s := h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == "tweeter_protected_allpass" && s.PEQStale })
	if len(s.PEQ) != 1 {
		t.Fatalf("the bands left in the snapshot: %v", s.PEQ)
	}
	if _, st := h.do("GET", "/api/state", ""); st["peqStale"] != true {
		t.Fatalf("the state does not say its bands are stale: %v", st["peqStale"])
	}

	// A read that works puts it right: here the read-back of a write.
	setFake(h, func(f *fakeUnit) { f.failPEQRead = false })
	if code, out := h.do("PUT", "/api/peq", `{"bands":[]}`); code != 200 {
		t.Fatalf("put: %d %v", code, out)
	}
	if s := h.gw.Snapshot(); s.PEQStale || len(s.PEQ) != 0 {
		t.Fatalf("after a good read: stale %v, bands %v", s.PEQStale, s.PEQ)
	}

	// A write whose read-back fails leaves the bands from before it in the snapshot: stale too.
	setFake(h, func(f *fakeUnit) { f.failPEQReadBack = true })
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":60,"dB":-2,"Q":5}]}`)
	if s := h.gw.Snapshot(); !s.PEQStale {
		t.Fatalf("after a failed read-back the snapshot's %d bands are not marked stale", len(s.PEQ))
	}
}

// The periodic re-read clears the mark by itself once the unit answers again.
func TestStaleBandsAreReadAgainAtTheNextResync(t *testing.T) {
	fu := newFakeUnit(t)
	fu.failPEQRead = true
	h := startWith(t, fu, gateway.Config{Resync: 50_000_000}) // 50 ms
	h.waitFor(func(s gateway.Snapshot) bool { return s.PEQStale })
	setFake(h, func(f *fakeUnit) { f.failPEQRead = false })
	h.waitFor(func(s gateway.Snapshot) bool { return !s.PEQStale })
}
