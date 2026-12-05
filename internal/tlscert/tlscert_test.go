package tlscert

import (
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func leaf(t *testing.T, dir string, names []string) *x509.Certificate {
	t.Helper()
	c, err := LoadOrCreate(dir, names)
	if err != nil {
		t.Fatal(err)
	}
	x, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func TestCreatesACAAndALeafForTheNames(t *testing.T) {
	dir := t.TempDir()
	x := leaf(t, dir, []string{"localhost", "alexs-mac.local", "192.0.2.170"})
	if x.IsCA {
		t.Fatal("the served certificate must not be a CA")
	}
	for _, n := range []string{"localhost", "alexs-mac.local"} {
		if err := x.VerifyHostname(n); err != nil {
			t.Errorf("leaf does not cover %s: %v", n, err)
		}
	}
	if err := x.VerifyHostname("192.0.2.170"); err != nil {
		t.Errorf("leaf does not cover the IP: %v", err)
	}
	if d := time.Until(x.NotAfter); d > 398*24*time.Hour || d < 300*24*time.Hour {
		t.Errorf("leaf lifetime %v: browsers refuse more than 398 days", d)
	}
	// The leaf chains to the CA the user can download and trust.
	b, err := os.ReadFile(filepath.Join(dir, CAFile))
	if err != nil {
		t.Fatal(err)
	}
	blk, _ := pem.Decode(b)
	ca, err := x509.ParseCertificate(blk.Bytes)
	if err != nil || !ca.IsCA {
		t.Fatalf("ca: %v %v", err, ca)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	if _, err := x.Verify(x509.VerifyOptions{Roots: pool, DNSName: "alexs-mac.local"}); err != nil {
		t.Fatalf("leaf does not verify against the CA: %v", err)
	}
	for _, f := range []string{caKeyFile, leafKeyFile} {
		st, err := os.Stat(filepath.Join(dir, f))
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v mode %v, want 0600", f, err, st)
		}
	}
}

func TestReusesTheCertificateWhileItStillFits(t *testing.T) {
	dir := t.TempDir()
	a := leaf(t, dir, []string{"localhost", "10.0.0.2"})
	b := leaf(t, dir, []string{"10.0.0.2", "localhost"})
	if a.SerialNumber.Cmp(b.SerialNumber) != 0 {
		t.Fatal("a fitting certificate was reissued")
	}
}

// A new address (DHCP moved the Mac) needs a new leaf, but the CA the user trusted stays.
func TestReissuesTheLeafForNewNamesButKeepsTheCA(t *testing.T) {
	dir := t.TempDir()
	a := leaf(t, dir, []string{"localhost", "10.0.0.2"})
	caBefore, _ := os.ReadFile(filepath.Join(dir, CAFile))
	b := leaf(t, dir, []string{"localhost", "10.0.0.9"})
	caAfter, _ := os.ReadFile(filepath.Join(dir, CAFile))
	if a.SerialNumber.Cmp(b.SerialNumber) == 0 {
		t.Fatal("leaf not reissued for a new address")
	}
	if string(caBefore) != string(caAfter) {
		t.Fatal("the CA changed; the user would have to trust it again")
	}
	if !containsIP(b.IPAddresses, net.ParseIP("10.0.0.9")) {
		t.Fatalf("new leaf IPs %v", b.IPAddresses)
	}
}

func TestLocalNamesListsLoopbackAndThisMachine(t *testing.T) {
	names := LocalNames([]string{"extra.lan"})
	want := map[string]bool{"localhost": false, "127.0.0.1": false, "extra.lan": false}
	for _, n := range names {
		if _, ok := want[n]; ok {
			want[n] = true
		}
	}
	for n, ok := range want {
		if !ok {
			t.Errorf("%s missing from %v", n, names)
		}
	}
}
