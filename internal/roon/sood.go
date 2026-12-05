package roon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"
)

// SOOD is how a Roon Core is found (docs/ROON.md; node-roon-api sood.js): a UDP datagram "SOOD" 0x02, a type byte
// ('Q' query, 'R' reply), then properties, each a 1-byte name length, the name, a 2-byte big-endian value length
// (0xFFFF: null) and the value. sood.js multicasts the query to 239.255.90.90:9003 and broadcasts it on every
// interface; the gateway never does that. It asks one host only (by default this machine, where the Core runs),
// unicast, for the Core's http_port.

// roonServiceID is the Core's SOOD service id (lib.js's query_service_id).
const roonServiceID = "00720724-5143-4a9b-abac-0e50cba674bb"

// SoodPort is the port a Core answers SOOD queries on.
const SoodPort = 9003

func soodQuery(tid string) []byte {
	b := []byte("SOOD\x02Q")
	for _, kv := range [][2]string{{"query_service_id", roonServiceID}, {"_tid", tid}} {
		b = append(b, byte(len(kv[0])))
		b = append(b, kv[0]...)
		b = append(b, byte(len(kv[1])>>8), byte(len(kv[1])))
		b = append(b, kv[1]...)
	}
	return b
}

// parseSood reads a SOOD message's properties as sood.js's _parse does.
func parseSood(b []byte) (map[string]string, bool) {
	if len(b) < 6 || string(b[:4]) != "SOOD" || b[4] != 2 {
		return nil, false
	}
	props := map[string]string{}
	pos := 6
	for pos < len(b) {
		n := int(b[pos])
		pos++
		if n == 0 || pos+n > len(b) {
			return nil, false
		}
		name := string(b[pos : pos+n])
		pos += n
		if pos+2 > len(b) {
			return nil, false
		}
		vn := int(b[pos])<<8 | int(b[pos+1])
		pos += 2
		switch {
		case vn == 0xffff:
			props[name] = ""
		case pos+vn > len(b):
			return nil, false
		default:
			props[name] = string(b[pos : pos+vn])
			pos += vn
		}
	}
	return props, true
}

var errNoSood = errors.New("no Roon Core answered")

// discoverPort asks host's SOOD port for the Core's websocket port, waiting at most wait.
func discoverPort(ctx context.Context, host string, soodPort int, wait time.Duration) (int, error) {
	ip := net.ParseIP(host)
	if ip == nil {
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
		if err != nil || len(ips) == 0 {
			return 0, fmt.Errorf("roon: %s: %v", host, err)
		}
		ip = ips[0]
	}
	pc, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return 0, err
	}
	defer pc.Close()
	var tid [16]byte
	_, _ = rand.Read(tid[:])
	if _, err := pc.WriteToUDP(soodQuery(hex.EncodeToString(tid[:])), &net.UDPAddr{IP: ip, Port: soodPort}); err != nil {
		return 0, err
	}
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = pc.SetReadDeadline(deadline)
	buf := make([]byte, 4096)
	for {
		n, _, err := pc.ReadFromUDP(buf)
		if err != nil {
			return 0, fmt.Errorf("%w on %s:%d", errNoSood, host, soodPort)
		}
		p, ok := parseSood(buf[:n])
		if !ok || buf[5] != 'R' || p["service_id"] != roonServiceID {
			continue
		}
		port, err := strconv.Atoi(p["http_port"])
		if err != nil || port <= 0 || port > 65535 {
			continue
		}
		return port, nil
	}
}
