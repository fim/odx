package upnp

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

// The finding: the answer of a SHOUTcast server was read without a limit, so a header line that never ends was
// collected for as long as the server cared to send it.
func TestAnICYAnswerIsReadWithinALimit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	const total = 48 << 20
	var sent atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		for {
			line, err := br.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
		}
		c.Write([]byte("ICY 200 OK\r\nicy-name: "))
		chunk := bytes.Repeat([]byte("x"), 64<<10)
		for sent.Load() < total {
			n, err := c.Write(chunk)
			sent.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	u, _ := url.Parse("http://" + ln.Addr().String() + "/;stream.mp3")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := icyFetchForTest(ctx, u)
	if err == nil {
		resp.Body.Close()
		t.Fatal("a header line without an end was accepted")
	}
	<-done
	// What the renderer did not read stays in the connection's buffers, which hold a megabyte or so, not this.
	if n := sent.Load(); n > total/2 {
		t.Fatalf("the server got %d MB of one header line across before the renderer gave up", n>>20)
	}
}
