package roon

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"
)

func TestASoodQueryIsWhatSoodJSSends(t *testing.T) {
	q := soodQuery("tid-1")
	want := []byte("SOOD\x02Q")
	want = append(want, 16)
	want = append(want, "query_service_id"...)
	want = append(want, 0, 36)
	want = append(want, roonServiceID...)
	want = append(want, 4)
	want = append(want, "_tid"...)
	want = append(want, 0, 5)
	want = append(want, "tid-1"...)
	if !bytes.Equal(q, want) {
		t.Fatalf("query\n%q\nwant\n%q", q, want)
	}
}

func soodReply(props ...string) []byte {
	b := []byte("SOOD\x02R")
	for i := 0; i+1 < len(props); i += 2 {
		b = append(b, byte(len(props[i])))
		b = append(b, props[i]...)
		b = append(b, byte(len(props[i+1])>>8), byte(len(props[i+1])))
		b = append(b, props[i+1]...)
	}
	return b
}

func TestASoodReplyGivesTheCoresPort(t *testing.T) {
	p, ok := parseSood(soodReply("service_id", roonServiceID, "unique_id", "u1", "name", "Core", "http_port", "9330"))
	if !ok || p["http_port"] != "9330" || p["name"] != "Core" {
		t.Fatalf("%v %v", p, ok)
	}
	for _, bad := range [][]byte{nil, []byte("SOOD\x01R"), []byte("XXXX\x02R"), append(soodReply(), 5, 'a')} {
		if _, ok := parseSood(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

// fakeSood answers one query on loopback as a Core does, from wherever it was asked.
func fakeSood(t *testing.T, reply []byte) (port int, got chan []byte) {
	t.Helper()
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	got = make(chan []byte, 4)
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			got <- append([]byte(nil), buf[:n]...)
			if reply != nil {
				pc.WriteToUDP(reply, from)
			}
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr).Port, got
}

func TestDiscoverAsksTheHostAloneAndReadsItsPort(t *testing.T) {
	port, got := fakeSood(t, soodReply("service_id", roonServiceID, "unique_id", "u1", "http_port", "9330"))
	p, err := discoverPort(context.Background(), "127.0.0.1", port, time.Second)
	if err != nil || p != 9330 {
		t.Fatalf("port %d %v", p, err)
	}
	q := <-got
	if !bytes.HasPrefix(q, []byte("SOOD\x02Q")) || !bytes.Contains(q, []byte(roonServiceID)) {
		t.Fatalf("query %q", q)
	}
}

func TestDiscoverIgnoresOtherServicesAndTimesOut(t *testing.T) {
	port, _ := fakeSood(t, soodReply("service_id", "something-else", "http_port", "1234"))
	start := time.Now()
	if p, err := discoverPort(context.Background(), "127.0.0.1", port, 200*time.Millisecond); err == nil {
		t.Fatalf("found %d", p)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("did not time out")
	}
}
