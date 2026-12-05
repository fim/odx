package raop

import (
	"crypto/rsa"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"net"
	"strings"
	"sync"
)

// airport_express.pem is the RSA private key of Apple's AirPort Express, extracted in 2011 and published since in
// every open RAOP receiver (shairport, shairport-sync, …). It is not a secret and protects nothing here: a sender
// proves with it that it talks to "an AirPort Express" and wraps the stream's AES key with its public half, so a
// receiver cannot speak AirPlay 1 without it.
//
//go:embed airport_express.pem
var airportPEM []byte

var airportKey = sync.OnceValue(func() *rsa.PrivateKey {
	block, _ := pem.Decode(airportPEM)
	if block == nil {
		panic("raop: airport_express.pem is not PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		panic("raop: airport_express.pem: " + err.Error())
	}
	return key
})

// unpaddedBase64 decodes base64 with or without its padding: senders leave it off.
func unpaddedBase64(s string) ([]byte, error) {
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(s), "="))
}

// appleResponse answers a sender's Apple-Challenge: the challenge, the address the sender reached us on and our
// hardware address, padded to 32 bytes and signed with the AirPort key (PKCS#1 v1.5, no digest), base64 unpadded.
func appleResponse(key *rsa.PrivateKey, challenge string, local net.IP, mac [6]byte) (string, error) {
	chal, err := unpaddedBase64(challenge)
	if err != nil {
		return "", errors.New("Apple-Challenge is not base64")
	}
	if len(chal) > 16 {
		return "", errors.New("Apple-Challenge is longer than 16 bytes")
	}
	msg := append([]byte{}, chal...)
	if v4 := local.To4(); v4 != nil {
		msg = append(msg, v4...)
	} else {
		msg = append(msg, local.To16()...)
	}
	msg = append(msg, mac[:]...)
	for len(msg) < 32 {
		msg = append(msg, 0)
	}
	sig, err := rsa.SignPKCS1v15(nil, key, 0, msg)
	if err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(sig), nil
}
