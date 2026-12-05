// Package tlscert gives the gateway an HTTPS identity on the LAN, the way mkcert does: a local CA, created once and
// kept (the user may trust it on a phone to silence the warning), and a server certificate signed by it for this
// machine's names and addresses, reissued whenever those change or it nears expiry. Browsers only allow the
// microphone on a secure page, so the measurement page needs this to work from anything but localhost.
package tlscert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// File names inside the directory. CAFile is safe to hand out; the keys never leave the directory (mode 0600).
const (
	CAFile      = "ca.pem"
	caKeyFile   = "ca-key.pem"
	leafFile    = "cert.pem"
	leafKeyFile = "key.pem"
)

const (
	caLifetime   = 10 * 365 * 24 * time.Hour
	leafLifetime = 397 * 24 * time.Hour // browsers refuse server certificates valid for more than 398 days
	renewBefore  = 30 * 24 * time.Hour
)

// LoadOrCreate returns a server certificate for names (host names and IP addresses), creating the CA and the
// certificate in dir as needed. A stored certificate is reused while it covers every name and has more than 30
// days left; otherwise a new one is issued by the same CA.
func LoadOrCreate(dir string, names []string) (tls.Certificate, error) {
	if len(names) == 0 {
		return tls.Certificate{}, errors.New("tlscert: no names to certify")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, err
	}
	ca, caKey, err := loadOrCreateCA(dir)
	if err != nil {
		return tls.Certificate{}, err
	}
	if c, err := tls.LoadX509KeyPair(filepath.Join(dir, leafFile), filepath.Join(dir, leafKeyFile)); err == nil {
		if x, err := x509.ParseCertificate(c.Certificate[0]); err == nil && fits(x, ca, names) {
			return c, nil
		}
	}
	return issue(dir, ca, caKey, names)
}

// LocalNames is what the certificate should cover on this machine: localhost, loopback, every non-loopback
// unicast address of an up interface, the mDNS name, and any extra names (--allowed-host).
func LocalNames(extra []string) []string {
	names := []string{"localhost", "127.0.0.1", "::1"}
	if h, err := os.Hostname(); err == nil {
		label := strings.ToLower(strings.TrimSuffix(strings.Split(h, ".")[0], "."))
		if label != "" {
			names = append(names, label+".local")
		}
	}
	if ifs, err := net.Interfaces(); err == nil {
		for _, ifc := range ifs {
			if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, _ := ifc.Addrs()
			for _, a := range addrs {
				if ipn, ok := a.(*net.IPNet); ok && ipn.IP.IsGlobalUnicast() {
					names = append(names, ipn.IP.String())
				}
			}
		}
	}
	for _, e := range extra {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
			names = append(names, e)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func fits(x *x509.Certificate, ca *x509.Certificate, names []string) bool {
	if time.Until(x.NotAfter) < renewBefore || x.CheckSignatureFrom(ca) != nil {
		return false
	}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			if !containsIP(x.IPAddresses, ip) {
				return false
			}
		} else if !slices.Contains(x.DNSNames, n) {
			return false
		}
	}
	return true
}

func containsIP(ips []net.IP, ip net.IP) bool {
	return slices.ContainsFunc(ips, func(x net.IP) bool { return x.Equal(ip) })
}

func loadOrCreateCA(dir string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certPath, keyPath := filepath.Join(dir, CAFile), filepath.Join(dir, caKeyFile)
	if c, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil {
		x, err := x509.ParseCertificate(c.Certificate[0])
		key, ok := c.PrivateKey.(*ecdsa.PrivateKey)
		if err == nil && ok && x.IsCA && time.Until(x.NotAfter) > renewBefore {
			return x, key, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Stat(certPath); statErr == nil {
			return nil, nil, fmt.Errorf("tlscert: the CA in %s cannot be read: %w", dir, err)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	host, _ := os.Hostname()
	tmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: "odx local CA (" + host + ")", Organization: []string{"odx"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(caLifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	if err := writePair(certPath, keyPath, der, key); err != nil {
		return nil, nil, err
	}
	x, err := x509.ParseCertificate(der)
	return x, key, err
}

func issue(dir string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, names []string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: names[0], Organization: []string{"odx"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(leafLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, n)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	if err := writePair(filepath.Join(dir, leafFile), filepath.Join(dir, leafKeyFile), der, key); err != nil {
		return tls.Certificate{}, err
	}
	return tls.LoadX509KeyPair(filepath.Join(dir, leafFile), filepath.Join(dir, leafKeyFile))
}

// writePair writes the certificate (0644) and its key (0600), each via a temporary file and a rename.
func writePair(certPath, keyPath string, der []byte, key *ecdsa.PrivateKey) error {
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	if err := writeFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return err
	}
	return writeFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

func writeFile(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil { // WriteFile keeps an existing file's mode
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	return n
}
