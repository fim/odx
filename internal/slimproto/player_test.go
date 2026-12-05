package slimproto

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

const wantCaps = "Model=squeezelite,ModelName=odx,HasDigitalOut=1,Firmware=v2.0.0,MaxSampleRate=192000,flc,pcm,aif"

func TestFrontendIdentity(t *testing.T) {
	var f streamer.Frontend = New(streamer.Config{Name: "odx"})
	if f.ID() != "slimproto" || f.Name() != "Roon and Lyrion (Squeezebox)" {
		t.Fatalf("ID %q, Name %q", f.ID(), f.Name())
	}
	if st := f.Status(); st.State != "starting" {
		t.Fatalf("state %q before Run, want starting", st.State)
	}
}

func TestHELOOnTheWire(t *testing.T) {
	e := start(t)
	c := e.srv.accept()
	f := c.read()
	want := []byte{12, 0} // device id 12 (as squeezelite), revision 0
	want = append(want, e.p.mac[:]...)
	want = append(want, make([]byte, 16)...) // uuid
	want = append(want, 0, 0)                // wlan channel list: a first connection
	want = append(want, make([]byte, 8)...)  // bytes received
	want = append(want, 0, 0)                // language
	want = append(want, wantCaps...)
	if f.op != "HELO" || !bytes.Equal(f.payload, want) {
		t.Fatalf("HELO\n got %q %x\nwant %x", f.op, f.payload, want)
	}
	if e.p.mac[0]&0x03 != 0x02 {
		t.Fatalf("MAC %x is not a locally administered unicast address", e.p.mac)
	}
	eventually(t, "ready once connected", func() bool { return e.p.Status().State == "ready" })
	if d := e.p.Status().Detail; !strings.Contains(d, "odx") {
		t.Fatalf("status detail %q does not name the player", d)
	}
}

func TestMACIsStableAndStored(t *testing.T) {
	dir := t.TempDir()
	cfg := streamer.Config{Name: "odx", Host: "127.0.0.1", DataDir: dir}
	a := New(cfg)
	b, err := os.ReadFile(filepath.Join(dir, "slimproto.json"))
	if err != nil {
		t.Fatalf("the MAC was not stored: %v", err)
	}
	if !strings.Contains(string(b), macString(a.mac)) {
		t.Fatalf("state %s does not hold the MAC %s", b, macString(a.mac))
	}
	// The stored address wins over whatever would be derived now.
	stored := strings.Replace(string(b), macString(a.mac), "02:11:22:33:44:55", 1)
	if err := os.WriteFile(filepath.Join(dir, "slimproto.json"), []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := New(cfg).mac; got != [6]byte{0x02, 0x11, 0x22, 0x33, 0x44, 0x55} {
		t.Fatalf("MAC %x, want the stored one", got)
	}
}

func TestPlayFromStartToEnd(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	audio := pcm(44100, 7) // one second
	sc := e.play(c)
	c.expect("STMf", "STMc")
	sc.send([]byte(okHeaders))
	c.expect("STMh")
	if got := c.frame("RESP"); string(got) != okHeaders {
		t.Fatalf("RESP %q, want the stream's response headers", got)
	}
	sc.send(fakeEncoded(44100, 16, 2, audio))
	started := c.expect("STMs")
	s := e.session(0)
	if got := e.written(s, 0, len(audio)); !bytes.Equal(got, audio) {
		t.Fatal("the sink did not get the decoded audio unchanged")
	}
	eventually(t, "playing", func() bool { return e.p.Status().State == "playing" })
	if started.signal != 0xffff || started.jiffies == 0 && started.elapsedMs > 1000 {
		t.Fatalf("STMs fields: %+v", started)
	}
	st := c.timer(0xDEADBEEF)
	if st.elapsedMs != 1000 || st.elapsedSec != 1 {
		t.Fatalf("elapsed %d ms / %d s after one second of audio, want 1000 / 1", st.elapsedMs, st.elapsedSec)
	}
	wantBytes := uint64(10 + len(audio))
	if st.bytesReceived != wantBytes || st.streamSize == 0 || st.outSize == 0 {
		t.Fatalf("buffer fields %+v, want %d bytes received and non-zero buffer sizes", st, wantBytes)
	}
	sc.close()
	c.expect("STMd", "STMu")
	if got := c.frame("DSCO"); !bytes.Equal(got, []byte{0}) {
		t.Fatalf("DSCO %x, want reason 0 (the server closed the stream)", got)
	}
	eventually(t, "the session closed after the last track played out", func() bool { return s.count("close") == 1 })
	if s.count("flush") != 0 {
		t.Fatal("the end of a playlist must play out, not flush")
	}
	_, tracks := s.snapshot()
	if len(tracks) != 1 || tracks[0].f != (streamer.Format{Rate: 44100, Channels: 2, Bits: 16}) {
		t.Fatalf("tracks %+v", tracks)
	}
	o := e.sink.open(0)
	if o.source != "squeezebox" || o.controller != "Roon" {
		t.Fatalf("opened as %q / %q, want squeezebox / Roon (no JSON-RPC: Roon)", o.source, o.controller)
	}
	if got := e.dec.seen(); len(got) != 1 || got[0] != "flac" {
		t.Fatalf("decoder asked for %v, want flac", got)
	}
	eventually(t, "ready again", func() bool { return e.p.Status().State == "ready" })
}

func TestPauseUnpauseFlushStop(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(48000, 24, 2, pcm(24000, 1)))
	c.expect("STMf", "STMc", "STMh", "STMs")
	s := e.session(0)
	e.written(s, 0, 24000*8)

	c.strm('p', strmOpts{})
	if st := c.expect("STMp"); st.elapsedMs != 500 {
		t.Fatalf("elapsed %d ms at pause, want 500", st.elapsedMs)
	}
	eventually(t, "sink paused", func() bool { return s.count("pause") == 1 })
	if e.p.Status().State == "playing" {
		t.Fatal("paused but still reporting playing")
	}
	for _, f := range c.quiet(150 * time.Millisecond) {
		t.Fatalf("frame %s while paused: a paused player sends no heartbeat", f.op)
	}
	c.strm('u', strmOpts{})
	c.expect("STMr")
	eventually(t, "sink resumed", func() bool { return s.count("resume") == 1 })
	eventually(t, "playing again", func() bool { return e.p.Status().State == "playing" })

	c.strm('f', strmOpts{})
	c.expect("STMf")
	eventually(t, "sink flushed", func() bool { return s.count("flush") == 1 })
	if s.count("close") != 0 {
		t.Fatal("a flush (a seek) must keep the session")
	}

	// A new track after the flush plays in the same session; stop ends it at once.
	sc2 := e.play(c)
	sc2.send([]byte(okHeaders))
	sc2.send(fakeEncoded(48000, 24, 2, pcm(4800, 9)))
	c.expect("STMf", "STMc", "STMh", "STMs")
	c.strm('q', strmOpts{})
	st := c.expect("STMf")
	if st.elapsedMs != 0 {
		t.Fatalf("elapsed %d ms after stop, want 0", st.elapsedMs)
	}
	eventually(t, "session closed by stop", func() bool { return s.count("close") == 1 })
	if s.count("flush") != 2 {
		t.Fatal("stop must drop what is buffered before closing")
	}
	if e.sink.count() != 1 {
		t.Fatalf("%d sessions, want 1", e.sink.count())
	}
	for _, f := range c.quiet(150 * time.Millisecond) {
		if f.op == "STAT" {
			t.Fatalf("STAT %s after stop", f.payload[:4])
		}
	}
}

func TestGaplessTrackChange(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	one, two := pcm(22050, 1), pcm(11025, 5000)
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, one))
	c.expect("STMf", "STMc", "STMh", "STMs")
	s := e.session(0)
	e.written(s, 0, len(one))

	// The first track's stream ends; its tail is still playing while the server sends the next.
	e.sink.setHold(true)
	s.setLag(100)
	sc.close()
	c.expect("STMd")
	sc2 := e.play(c)
	sc2.send([]byte(okHeaders))
	sc2.send(fakeEncoded(44100, 16, 2, two))
	c.expect("STMf", "STMc", "STMh")
	e.written(s, 1, len(two))
	s.setLag(0) // the 100 frames of tail have played; the output has not yet reached the second track
	if st := c.timer(1); st.elapsedMs != 500 {
		t.Fatalf("elapsed %d ms while the first track plays out, want its 500", st.elapsedMs)
	}
	sc2.close()
	c.expect("STMd") // the second is decoded before it is heard: the server may queue a third
	for _, f := range c.quiet(100 * time.Millisecond) {
		if f.op == "STAT" && string(f.payload[:4]) != "STMt" {
			t.Fatalf("STAT %s before the second track is heard", f.payload[:4])
		}
	}
	s.release()
	if st := c.expect("STMs"); st.elapsedMs != 250 {
		t.Fatalf("elapsed %d ms as the second track starts in the fake, want 250", st.elapsedMs)
	}
	c.expect("STMu")
	ev, tracks := s.snapshot()
	if len(tracks) != 2 || !bytes.Equal(tracks[0].data, one) || !bytes.Equal(tracks[1].data, two) {
		t.Fatalf("tracks: %d, want both whole", len(tracks))
	}
	if e.sink.count() != 1 {
		t.Fatal("a gapless change must stay in one session")
	}
	for _, x := range ev[:len(ev)-1] {
		if x == "flush" || x == "close" || x == "end" {
			t.Fatalf("session events %v: nothing may end or flush between gapless tracks", ev)
		}
	}
}

func TestServerDropReconnects(t *testing.T) {
	e := start(t)
	c, first := e.connect()
	if binary.BigEndian.Uint16(first[24:]) != 0 {
		t.Fatal("first HELO carries the reconnect flag")
	}
	c.c.Close()
	eventually(t, "not ready while disconnected", func() bool { return e.p.Status().State != "ready" })
	_, again := e.connect()
	if got := binary.BigEndian.Uint16(again[24:]); got != 0x4000 {
		t.Fatalf("wlan channel list %#x on reconnect, want 0x4000", got)
	}
	if !bytes.Equal(again[2:8], first[2:8]) {
		t.Fatal("MAC changed across a reconnect")
	}
	eventually(t, "ready again", func() bool { return e.p.Status().State == "ready" })
}

func TestServerSilenceReconnects(t *testing.T) {
	e := start(t, func(o *options) { o.serverTimeout = 80 * time.Millisecond })
	e.connect() // and say nothing more
	_, again := e.connect()
	if binary.BigEndian.Uint16(again[24:]) != 0x4000 {
		t.Fatal("no reconnect flag after the server went silent")
	}
}

func TestPreemptedByAnotherSource(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	a, b := pcm(4410, 1), pcm(8820, 900)
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, a))
	c.expect("STMf", "STMc", "STMh", "STMs")
	s := e.session(0)
	e.written(s, 0, len(a))
	eventually(t, "playing", func() bool { return e.p.Status().State == "playing" })
	if st := c.timer(4); st.elapsedMs != 100 {
		t.Fatalf("elapsed %d ms, want 100", st.elapsedMs)
	}

	s.preempt() // AirPlay, say, took the hub
	ir := c.frame("IR  ")
	if len(ir) != 10 || binary.BigEndian.Uint32(ir[6:]) != 0x768920df {
		t.Fatalf("IR frame %x, want the remote's pause code (the server is told playback stopped here)", ir)
	}
	eventually(t, "no longer playing", func() bool { return e.p.Status().State != "playing" })
	for _, f := range c.quiet(150 * time.Millisecond) {
		if f.op == "STAT" {
			t.Fatalf("STAT %s after being preempted: nothing here is playing", f.payload[:4])
		}
	}
	if st := c.timer(5); st.elapsedMs != 100 {
		t.Fatalf("elapsed %d ms while preempted, want it frozen at 100", st.elapsedMs)
	}
	if e.sink.count() != 1 {
		t.Fatal("the player took the hub back on its own")
	}

	// The server pauses (it heard the IR code), then the listener presses play there: the stream goes on.
	c.strm('p', strmOpts{})
	c.expect("STMp")
	c.strm('u', strmOpts{})
	c.expect("STMr")
	sc.send(b)
	s2 := e.session(1)
	e.written(s2, 0, len(b))
	if _, tr := s2.snapshot(); !bytes.Equal(tr[0].data, b) {
		t.Fatal("the stream did not continue where it was")
	}
	if st := c.timer(6); st.elapsedMs != 300 {
		t.Fatalf("elapsed %d ms after resuming, want 300 (the track's position)", st.elapsedMs)
	}
	sc.close()
	c.expect("STMd", "STMu")
}

func TestVolumeNeverAmplifies(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	audg := func(gain uint32, adjust byte) {
		p := make([]byte, 8, 18)
		p = append(p, adjust, 255)
		p = binary.BigEndian.AppendUint32(p, gain)
		p = binary.BigEndian.AppendUint32(p, gain)
		c.send("audg", p)
	}
	audg(0x8000, 1) // before anything plays: remembered
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, pcm(441, 1)))
	s := e.session(0)
	eventually(t, "volume 0.5 applied to the new session", func() bool { return s.lastVolume() == 0.5 })
	audg(0x20000, 1) // +6 dB asked
	eventually(t, "clamped to unity", func() bool { return s.lastVolume() == 1 })
	audg(0x4000, 1)
	eventually(t, "0.25", func() bool { return s.lastVolume() == 0.25 })
	audg(0x4000, 0) // digital volume control off at the server: fixed
	eventually(t, "fixed level is unity", func() bool { return s.lastVolume() == 1 })
}

func TestPlayerNameGetAndSet(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	// The name is said unasked as the player connects (Roon shows what it hears there, not "SqueezeLite").
	if got := c.frame("SETD"); string(got) != "\x00odx\x00" {
		t.Fatalf("SETD %q as the player connected", got)
	}
	c.send("setd", []byte{0})
	if got := c.frame("SETD"); string(got) != "\x00odx\x00" {
		t.Fatalf("SETD %q", got)
	}
	c.send("setd", append([]byte{0}, "Listening room\x00"...))
	if got := c.frame("SETD"); string(got) != "\x00Listening room\x00" {
		t.Fatalf("SETD %q after a rename", got)
	}
	c.send("setd", []byte{0})
	if got := c.frame("SETD"); string(got) != "\x00Listening room\x00" {
		t.Fatalf("SETD %q", got)
	}
	// Kept across a restart, until the gateway itself is renamed.
	e.stop()
	if got := New(e.config()).playerName(); got != "Listening room" {
		t.Fatalf("name %q after a restart, want the one the server set", got)
	}
	cfg := e.config()
	cfg.Name = "Hi-fi"
	if got := New(cfg).playerName(); got != "Hi-fi" {
		t.Fatalf("name %q after the gateway was renamed, want Hi-fi", got)
	}
}

func TestServerRedirect(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	c.send("vers", []byte("9.0.0"))
	c.send("aude", []byte{1, 1})
	c.send("serv", append([]byte{127, 0, 0, 1}, "1234567890"...))
	_, helo := e.connect()
	if caps := string(helo[36:]); caps != wantCaps+",SyncgroupID=1234567890" {
		t.Fatalf("capabilities %q after serv, want the sync group passed on", caps)
	}
	c2 := e.srv.conns
	select {
	case <-c2:
		t.Fatal("a second connection after the redirect")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestDiscovery(t *testing.T) {
	e := &env{t: t, srv: newFakeServer(t), sink: &fakeSink{}, dec: &fakeDecoder{}, dir: t.TempDir()}
	e.run(func(o *options) { o.discover = []string{e.srv.addr()} })
	e.connect() // found by its answer alone: no address was configured
	e.srv.mu.Lock()
	defer e.srv.mu.Unlock()
	var tlv bool
	for _, q := range e.srv.queries {
		if len(q) == 0 || q[0] != 'e' {
			t.Fatalf("discovery packet %q", q)
		}
		if string(q) == "eIPAD\x00NAME\x00JSON\x00VERS\x00" {
			tlv = true
		}
	}
	if !tlv {
		t.Fatalf("no TLV discovery request among %q", e.srv.queries)
	}
}

func TestLyrionMetadataAndControls(t *testing.T) {
	j := newFakeJSON(t)
	j.setStatus(map[string]any{
		"mode": "play", "playlist_cur_index": "3", "playlist repeat": 0,
		"playlist_loop": []any{
			map[string]any{"playlist index": 3, "id": 11, "title": "So What", "artist": "Miles Davis", "album": "Kind of Blue", "duration": "545.2", "coverid": "ab12"},
			map[string]any{"playlist index": 4, "id": 12, "title": "Freddie Freeloader", "artist": "Miles Davis", "album": "Kind of Blue", "duration": 586, "artwork_url": "/imageproxy/x/image.jpg"},
		},
	})
	e := &env{t: t, srv: newFakeServer(t), sink: &fakeSink{}, dec: &fakeDecoder{}, dir: t.TempDir()}
	e.srv.setJSON(j.port())
	e.run(WithServer(e.srv.addr()))
	c, _ := e.connect()
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, pcm(441, 1)))
	c.expect("STMf", "STMc", "STMh", "STMs")
	s := e.session(0)
	o := e.sink.open(0)
	if o.controller != "Lyrion" {
		t.Fatalf("controller %q, want Lyrion (it answers JSON-RPC)", o.controller)
	}
	_, tracks := s.snapshot()
	base := "http://127.0.0.1:" + strconv.Itoa(j.port())
	want := streamer.Meta{Title: "So What", Artist: "Miles Davis", Album: "Kind of Blue",
		ArtURL: base + "/music/ab12/cover.jpg", Duration: 545200 * time.Millisecond}
	if tracks[0].m != want {
		t.Fatalf("meta %+v\nwant %+v", tracks[0].m, want)
	}
	if ok, player := j.sent("status", "-", "2", "tags:aldcKNx"); !ok || player != macString(e.p.mac) {
		t.Fatalf("status query: sent %v for player %q, want this player's MAC %s", ok, player, macString(e.p.mac))
	}

	// The next track's metadata goes with its Begin while the first plays out; a radio title change is followed.
	e.sink.setHold(true)
	s.setLag(100)
	sc.close()
	c.expect("STMd")
	sc2 := e.play(c)
	sc2.send([]byte(okHeaders))
	sc2.send(fakeEncoded(44100, 16, 2, pcm(441, 1)))
	e.written(s, 1, 441*8)
	_, tracks = s.snapshot()
	if tracks[1].m.Title != "Freddie Freeloader" || tracks[1].m.ArtURL != base+"/imageproxy/x/image.jpg" || tracks[1].m.Duration != 586*time.Second {
		t.Fatalf("next track's meta %+v", tracks[1].m)
	}
	j.setStatus(map[string]any{"playlist_cur_index": 4, "playlist_loop": []any{
		map[string]any{"playlist index": 4, "title": "Freddie Freeloader (live)", "artist": "Miles Davis"}}})
	s.release()
	eventually(t, "late metadata set", func() bool { return s.lastMeta().Title == "Freddie Freeloader (live)" })

	for name, tc := range map[string]struct {
		do   func() error
		want []string
	}{
		"pause": {o.controls.Pause, []string{"pause", "1"}},
		"play":  {o.controls.Play, []string{"play"}},
		"stop":  {o.controls.Stop, []string{"stop"}},
		"next":  {o.controls.Next, []string{"playlist", "index", "+1"}},
		"prev":  {o.controls.Prev, []string{"playlist", "index", "-1"}},
		"seek":  {func() error { return o.controls.Seek(90500 * time.Millisecond) }, []string{"time", "90.5"}},
	} {
		if tc.do == nil {
			t.Fatalf("%s: no control offered with a Lyrion server", name)
		}
		if err := tc.do(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if ok, player := j.sent(tc.want...); !ok || player != macString(e.p.mac) {
			t.Fatalf("%s: command %v not sent for this player", name, tc.want)
		}
	}
	// Preempted with a Lyrion server: it is told to pause by name, not by a remote's toggle.
	j.mu.Lock()
	j.commands, j.players = nil, nil
	j.mu.Unlock()
	s.preempt()
	eventually(t, "pause 1 after preemption", func() bool { ok, _ := j.sent("pause", "1"); return ok })
}

func TestSeekTellsTheHubWhereTheStreamStarts(t *testing.T) {
	j := newFakeJSON(t)
	j.setStatus(map[string]any{"playlist_cur_index": 0, "time": 61.5, "playlist_loop": []any{
		map[string]any{"playlist index": 0, "title": "So What"}}})
	e := &env{t: t, srv: newFakeServer(t), sink: &fakeSink{}, dec: &fakeDecoder{}, dir: t.TempDir()}
	e.srv.setJSON(j.port())
	e.run(WithServer(e.srv.addr()))
	c, _ := e.connect()
	sc := e.play(c) // as after a seek at the server: the stream starts 61.5 s into the track
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, pcm(4410, 1)))
	c.expect("STMf", "STMc", "STMh", "STMs")
	s := e.session(0)
	e.written(s, 0, 4410*8)
	s.mu.Lock()
	pos := append([]time.Duration(nil), s.positions...)
	s.mu.Unlock()
	if len(pos) != 1 || pos[0] != 61500*time.Millisecond {
		t.Fatalf("positions given to the hub %v, want 61.5 s once", pos)
	}
	if st := c.timer(9); st.elapsedMs != 100 {
		t.Fatalf("elapsed %d ms, want 100: the protocol counts from the start of the stream", st.elapsedMs)
	}
}

func TestRoonControlsAreRemoteButtons(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, pcm(441, 1)))
	c.expect("STMf", "STMc", "STMh", "STMs")
	e.session(0)
	o := e.sink.open(0)
	if o.controls.Stop != nil || o.controls.Seek != nil {
		t.Fatal("stop and seek offered without JSON-RPC: a remote has no such buttons")
	}
	for _, tc := range []struct {
		do   func() error
		code uint32
	}{{o.controls.Play, 0x768910ef}, {o.controls.Pause, 0x768920df}, {o.controls.Next, 0x7689a05f}, {o.controls.Prev, 0x7689c03f}} {
		if err := tc.do(); err != nil {
			t.Fatal(err)
		}
		ir := c.frame("IR  ")
		if len(ir) != 10 || binary.BigEndian.Uint32(ir[6:]) != tc.code || ir[4] != 0 || ir[5] != 0 {
			t.Fatalf("IR frame %x, want code %#x", ir, tc.code)
		}
	}
}

func TestRawPCMAndWAV(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	// 16-bit big-endian mono at 48 kHz, as a server sends raw PCM: two samples.
	c.strm('s', strmOpts{format: 'p', size: '1', rate: '4', ch: '1', endian: '0', port: e.srv.streamPort(), header: request})
	sc := e.srv.nextStream()
	sc.send([]byte(okHeaders))
	sc.send([]byte{0x12, 0x34, 0xff, 0xfe})
	sc.close()
	s := e.session(0)
	want := []byte{0, 0, 0x34, 0x12, 0, 0, 0x34, 0x12, 0, 0, 0xfe, 0xff, 0, 0, 0xfe, 0xff}
	if got := e.written(s, 0, len(want)); !bytes.Equal(got, want) {
		t.Fatalf("raw PCM reached the sink as %x\nwant %x (left-justified s32le, mono on both channels)", got, want)
	}
	_, tracks := s.snapshot()
	if tracks[0].f != (streamer.Format{Rate: 48000, Channels: 2, Bits: 16}) {
		t.Fatalf("format %+v", tracks[0].f)
	}
	c.expect("STMf", "STMc", "STMh", "STMs", "STMd", "STMu")
	if len(e.dec.seen()) != 0 {
		t.Fatal("raw PCM went through the decoder")
	}

	// A WAV file sent as it is (format p, self-describing) goes to the decoder as wav.
	c.strm('s', strmOpts{format: 'p', port: e.srv.streamPort(), header: request})
	sc = e.srv.nextStream()
	sc.send([]byte(okHeaders))
	audio := pcm(100, 3)
	sc.send(append([]byte("RIFF\x00\x00\x00\x00WAVE"), fakeEncoded(96000, 24, 2, audio)...))
	sc.close()
	s = e.session(1)
	if got := e.written(s, 0, len(audio)); !bytes.Equal(got, audio) {
		t.Fatal("WAV audio did not reach the sink")
	}
	if got := e.dec.seen(); len(got) != 1 || got[0] != "wav" {
		t.Fatalf("decoder asked for %v, want wav", got)
	}
}

func TestWaitsForUnpauseWithoutAutostart(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	c.strm('s', strmOpts{autostart: '0', port: e.srv.streamPort(), header: request})
	sc := e.srv.nextStream()
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, pcm(441, 1)))
	sc.close()
	c.expect("STMf", "STMc", "STMh", "STMl") // buffered, waiting for the server's go
	time.Sleep(50 * time.Millisecond)
	if e.sink.count() != 0 {
		t.Fatal("played before the server said to")
	}
	c.strm('u', strmOpts{})
	c.expect("STMr", "STMs", "STMd", "STMu")
}

func TestUnsupportedCodecAndFailedStream(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	c.strm('s', strmOpts{format: 'm', port: e.srv.streamPort(), header: request}) // mp3: never advertised
	c.expect("STMf", "STMn")
	if e.sink.count() != 0 {
		t.Fatal("opened the hub for a codec it cannot play")
	}
	sc := e.play(c)
	sc.send([]byte("HTTP/1.1 404 Not Found\r\n\r\n"))
	sc.close()
	c.expect("STMf", "STMc", "STMh", "STMn")
}

func TestStopsWhenSwitchedOff(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, pcm(441, 1)))
	c.expect("STMf", "STMc", "STMh", "STMs")
	s := e.session(0)
	e.stop()
	if s.count("close") != 1 || s.count("flush") != 1 {
		ev, _ := s.snapshot()
		t.Fatalf("session events %v after the front end was stopped, want it flushed and closed", ev)
	}
	if st := e.p.Status(); st.State == "playing" || st.State == "ready" {
		t.Fatalf("state %q after stopping", st.State)
	}
}

// The model name a server shows is the player's name, with nothing in it that would break the capability list.
func TestModelNameIsThePlayersName(t *testing.T) {
	for name, want := range map[string]string{
		"odx":                  "ModelName=odx,",
		"Listening room, left": "ModelName=Listening room  left,",
		"a=b":                  "ModelName=a b,",
		"":                     "ModelName=SqueezeLite,",
	} {
		if got := capabilitiesFor(name); !strings.Contains(got, want) || !strings.HasPrefix(got, "Model=squeezelite,") {
			t.Errorf("%q: %q, want %q in it", name, got, want)
		}
	}
}
