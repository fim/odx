package raop

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fim/odx/internal/streamer"
)

const (
	extraLatencyFrames = 11025 // what an AirPort Express adds to the latency a sender states, at 44.1 kHz
	maxAlignWait       = 4 * time.Second
	timingEvery        = 3 * time.Second
	// underrunBelow: with nothing left to write and the hub holding less than this, the cushion is gone (the output
	// runs faster than the sender, or the sender stalled): build it again before going on.
	underrunBelow = 50 * time.Millisecond

	rtpAudio      = 0x60
	rtpTimingReq  = 0x52
	rtpTimingResp = 0x53
	rtpSync       = 0x54
	rtpResendReq  = 0x55
	rtpResend     = 0x56

	// What the decoder refuses is played as silence, and the END-tag rule (alac.go) refuses nearly all of what is
	// no ALAC packet. Not all: under a wrong key AES-CBC still leaves a packet's last len%16 bytes as sent, so the
	// END tag and the padding pass whatever the key, and an element marked uncompressed that is exactly long
	// enough then decodes, to noise near full scale (12 of 3,000,000 in review, all above −6 dBFS). No rule about
	// the samples themselves can tell that from music: uncompressed frames are what an encoder sends for noise.
	// So the rule is about the company a packet keeps:
	//   - after a refused packet, the next quarantine packets that decode are silence too: a packet is heard only
	//     when the quarantine packets before it decoded as well. One in 250,000 passes alone; four in a row do not.
	//   - maxRefusedRun refused packets in a row (two seconds) and the sender is not listened to further.
	quarantine    = 3
	maxRefusedRun = 250
)

// stream is the UDP side of one sender: audio in, the control channel (sync packets in, resend requests out,
// retransmits in) and the timing channel (our clock queries, the sender's answers), and the player that feeds the
// hub in order.
//
// The hub's writer paces playback, so nothing here resamples or drops to follow the sender's clock. What the
// sender's clock decides is when audio starts: a sender sends about two seconds ahead of the moment it means to be
// heard, and the player holds the first packet (at the start, after a flush, after an underrun) until its moment,
// so that cushion sits in the buffers and pause, skip and loss behave as on any AirPlay speaker.
type stream struct {
	c        *conn
	ann      *announce
	block    cipher.Block
	dec      *alacDecoder
	fallback time.Duration

	audio, control, timing *net.UDPConn
	toControl, toTiming    *net.UDPAddr
	jit                    *jitter
	wake                   chan struct{}
	quit                   chan struct{}
	quitOnce               sync.Once
	wg                     sync.WaitGroup
	gen                    atomic.Uint64 // counts flushes: a packet taken before one is not written after it
	aligning               atomic.Bool   // the next packet waits for its moment (see above)
	base                   time.Time     // our clock's zero for the timing exchange
	resendSeq              atomic.Uint32
	heard                  atomic.Int64 // when the sender's last datagram arrived on any socket (Unix ns)
	refused                atomic.Int64 // packets that did not decode and were played as silence
	distrusted             atomic.Int64 // packets that decoded right after refused ones, played as silence too
	samples                []int32
	pcm                    []byte

	mu          sync.Mutex
	sess        streamer.Session
	anchorSet   bool // a sync packet said: frame anchorRTP is heard at anchorAt
	anchorRTP   uint32
	anchorAt    time.Time
	offsets     [8]clockSample // sender's clock minus ours, from the last timing exchanges
	offsetN     int
	needBegin   bool
	wrote       bool   // audio went to the hub since the last Begin was asked for
	nextTS      uint32 // the timestamp after the last frame written
	haveTrack   bool   // a progress report gave the track's bounds
	trackStart  uint32
	trackEnd    uint32
	boundarySet bool // the next track starts at boundary: Begin there
	boundary    uint32
}

type clockSample struct {
	offset, rtt time.Duration
	ok          bool
}

func newStream(c *conn, ann *announce, controlPort, timingPort int) (*stream, error) {
	st := &stream{
		c: c, ann: ann, fallback: c.srv.fallbackLatency, jit: newJitter(ann.frameLen),
		wake: make(chan struct{}, 1), quit: make(chan struct{}), base: time.Now(), needBegin: true,
		samples: make([]int32, 2*ann.frameLen), pcm: make([]byte, 8*ann.frameLen),
	}
	var err error
	if ann.aesKey != nil {
		if st.block, err = aes.NewCipher(ann.aesKey); err != nil {
			return nil, err
		}
	}
	if ann.codec == "alac" {
		if st.dec, err = newALAC(ann.alac); err != nil {
			return nil, err
		}
	}
	for _, sock := range []**net.UDPConn{&st.audio, &st.control, &st.timing} {
		if *sock, err = net.ListenUDP("udp4", &net.UDPAddr{IP: c.local}); err != nil {
			st.closeSockets()
			return nil, err
		}
	}
	if controlPort != 0 {
		st.toControl = &net.UDPAddr{IP: c.remote, Port: controlPort}
	}
	if timingPort != 0 {
		st.toTiming = &net.UDPAddr{IP: c.remote, Port: timingPort}
	}
	st.heard.Store(time.Now().UnixNano())
	st.wg.Add(4)
	go st.readAudio()
	go st.readControl()
	go st.readTiming()
	go st.askTime()
	return st, nil
}

func (st *stream) closeSockets() {
	for _, s := range []*net.UDPConn{st.audio, st.control, st.timing} {
		if s != nil {
			s.Close()
		}
	}
}

func (st *stream) ports() (audio, control, timing int) {
	p := func(c *net.UDPConn) int { return c.LocalAddr().(*net.UDPAddr).Port }
	return p(st.audio), p(st.control), p(st.timing)
}

// start begins playing what arrives into sess.
func (st *stream) start(sess streamer.Session) {
	st.mu.Lock()
	st.sess = sess
	st.mu.Unlock()
	st.wg.Add(1)
	go st.play(sess)
}

// signalStop makes everything wind down without waiting for it.
func (st *stream) signalStop() {
	st.quitOnce.Do(func() {
		close(st.quit)
		st.closeSockets()
	})
}

// wait waits for the goroutines after signalStop. The player may sit in a write the hub does not release; it is
// then left to end when the hub does.
func (st *stream) wait() {
	done := make(chan struct{})
	go func() {
		st.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		if lost, skipped := st.jit.counters(); lost+skipped > 0 {
			st.c.logf("%d packets lost and played as silence, %d skipped to catch up", lost, skipped)
		}
		if n := st.refused.Load(); n > 0 {
			st.c.logf("%d packets that did not decode were played as silence", n)
		}
		if n := st.distrusted.Load(); n > 0 {
			st.c.logf("%d packets that decoded straight after ones that did not were played as silence too", n)
		}
	case <-time.After(2 * time.Second):
		st.c.logf("the player is still writing to the hub; leaving it")
	}
}

func (st *stream) stopped() bool {
	select {
	case <-st.quit:
		return true
	default:
		return false
	}
}

// sleep waits for d, a new packet, or the end.
func (st *stream) sleep(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-st.wake:
	case <-st.quit:
	}
}

// fromSender reports whether a datagram came from the sender this stream belongs to, and notes that it is there.
func (st *stream) fromSender(from *net.UDPAddr) bool {
	if from == nil || !from.IP.Equal(st.c.remote) {
		return false
	}
	st.heard.Store(time.Now().UnixNano())
	return true
}

// lastHeard is when the sender's last datagram arrived, on any of the stream's sockets.
func (st *stream) lastHeard() time.Time { return time.Unix(0, st.heard.Load()) }

func (st *stream) readAudio() {
	defer st.wg.Done()
	buf := make([]byte, 4096)
	for {
		n, from, err := st.audio.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if st.fromSender(from) {
			st.audioPacket(buf[:n], time.Now(), false)
		}
	}
}

// audioPacket takes one RTP audio packet into the buffer: first-hand from the audio port, or resent on the control
// port.
func (st *stream) audioPacket(b []byte, now time.Time, resent bool) {
	if len(b) <= 12 || b[0]&0xc0 != 0x80 || b[1]&0x7f != rtpAudio {
		return
	}
	p := packet{seq: binary.BigEndian.Uint16(b[2:]), ts: binary.BigEndian.Uint32(b[4:]), data: append([]byte(nil), b[12:]...), at: now, resent: resent}
	if first, n := st.jit.put(p); n > 0 {
		st.askResend(first, n)
	}
	select {
	case st.wake <- struct{}{}:
	default:
	}
}

// askResend asks the sender for packets that did not arrive.
func (st *stream) askResend(first uint16, n int) {
	if st.toControl == nil || n <= 0 {
		return
	}
	b := []byte{0x80, 0x80 | rtpResendReq, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(b[2:], uint16(st.resendSeq.Add(1)))
	binary.BigEndian.PutUint16(b[4:], first)
	binary.BigEndian.PutUint16(b[6:], uint16(n))
	st.control.WriteToUDP(b, st.toControl)
}

func (st *stream) readControl() {
	defer st.wg.Done()
	buf := make([]byte, 4096)
	for {
		n, from, err := st.control.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n < 4 || !st.fromSender(from) {
			continue
		}
		now := time.Now()
		switch b := buf[:n]; b[1] & 0x7f {
		case rtpSync:
			if n >= 20 {
				st.sync(b, now)
			}
		case rtpResend:
			st.audioPacket(b[4:], now, true)
		}
	}
}

// sync takes a sync packet: "the frame with this timestamp is the one playing now, by my clock at this time". The
// sender's time is translated through the timing exchange when that has an answer, else the packet's arrival
// stands for it (on a LAN they differ by a millisecond or two, which only moves when audio starts).
func (st *stream) sync(b []byte, now time.Time) {
	rtp := binary.BigEndian.Uint32(b[4:])
	if binary.BigEndian.Uint16(b[2:]) == 7 { // the sender expects an AirPort Express's extra quarter second
		rtp -= uint32(extraLatencyFrames * st.ann.format.Rate / 44100)
	}
	at := now
	st.mu.Lock()
	defer st.mu.Unlock()
	if off, ok := st.offsetLocked(); ok {
		if t := st.base.Add(ntpToDuration(binary.BigEndian.Uint64(b[8:])) - off); t.Sub(now).Abs() < time.Second {
			at = t
		}
	}
	st.anchorSet, st.anchorRTP, st.anchorAt = true, rtp, at
}

// offsetLocked is the sender's clock minus ours: from the exchange with the shortest round trip.
func (st *stream) offsetLocked() (time.Duration, bool) {
	best := clockSample{}
	for _, s := range st.offsets {
		if s.ok && (!best.ok || s.rtt < best.rtt) {
			best = s
		}
	}
	return best.offset, best.ok
}

func durationToNTP(d time.Duration) uint64 {
	return uint64(d/time.Second)<<32 | uint64(d%time.Second)<<32/uint64(time.Second)
}

func ntpToDuration(v uint64) time.Duration {
	return time.Duration(v>>32)*time.Second + time.Duration((v&0xffffffff)*uint64(time.Second)>>32)
}

// askTime sends the sender a clock query now and every few seconds.
func (st *stream) askTime() {
	defer st.wg.Done()
	if st.toTiming == nil {
		return
	}
	for {
		b := make([]byte, 32)
		b[0], b[1], b[3] = 0x80, 0x80|rtpTimingReq, 7
		binary.BigEndian.PutUint64(b[24:], durationToNTP(time.Since(st.base)))
		st.timing.WriteToUDP(b, st.toTiming)
		select {
		case <-time.After(timingEvery):
		case <-st.quit:
			return
		}
	}
}

func (st *stream) readTiming() {
	defer st.wg.Done()
	buf := make([]byte, 128)
	for {
		n, from, err := st.timing.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n < 32 || !st.fromSender(from) || buf[1]&0x7f != rtpTimingResp {
			continue
		}
		t4 := time.Since(st.base)
		t1 := ntpToDuration(binary.BigEndian.Uint64(buf[8:]))
		t2 := ntpToDuration(binary.BigEndian.Uint64(buf[16:]))
		t3 := ntpToDuration(binary.BigEndian.Uint64(buf[24:]))
		rtt := (t4 - t1) - (t3 - t2)
		if rtt < 0 || rtt > time.Second {
			continue
		}
		st.mu.Lock()
		st.offsets[st.offsetN%len(st.offsets)] = clockSample{offset: ((t2 - t1) + (t3 - t4)) / 2, rtt: rtt, ok: true}
		st.offsetN++
		st.mu.Unlock()
	}
}

// flush is the sender's FLUSH (pause, seek, skip): drop what is held here and in the hub. hasFloor: packets
// timestamped before floor are stragglers from before it.
func (st *stream) flush(floor uint32, hasFloor bool) {
	st.gen.Add(1)
	st.aligning.Store(true)
	st.jit.flush(floor, hasFloor, time.Now())
	st.mu.Lock()
	st.needBegin, st.wrote, st.boundarySet = true, false, false
	sess := st.sess
	st.mu.Unlock()
	if sess != nil {
		sess.Flush()
	}
}

// progress takes the track's bounds from the sender. A start not yet reached is where the next track begins; one
// already passed places what is playing within its track.
func (st *stream) progress(start, end uint32) {
	st.mu.Lock()
	changed := !st.haveTrack || st.trackStart != start
	st.haveTrack, st.trackStart, st.trackEnd = true, start, end
	sess, wrote, next := st.sess, st.wrote, st.nextTS
	var pos time.Duration
	set := false
	if wrote {
		if ahead := int32(start - next); ahead > 0 {
			if changed {
				st.boundarySet, st.boundary = true, start
			}
		} else if p, ok := st.positionLocked(next); ok {
			st.boundarySet = false
			pos, set = p, true
		}
	}
	st.mu.Unlock()
	if set && sess != nil {
		sess.SetPosition(pos)
	}
}

// positionLocked is where the frame timestamped ts lies in the track the sender described.
func (st *stream) positionLocked(ts uint32) (time.Duration, bool) {
	if !st.haveTrack {
		return 0, false
	}
	in, length := int32(ts-st.trackStart), int32(st.trackEnd-st.trackStart)
	if in < 0 || length <= 0 || in > length {
		return 0, false
	}
	return framesToDuration(int64(in), st.ann.format.Rate), true
}

// dueIn is how long until the frame timestamped ts (its packet arrived at arrived) is to be heard.
func (st *stream) dueIn(ts uint32, arrived, now time.Time) time.Duration {
	st.mu.Lock()
	defer st.mu.Unlock()
	due := arrived.Add(st.fallback)
	if st.anchorSet {
		due = st.anchorAt.Add(framesToDuration(int64(int32(ts-st.anchorRTP)), st.ann.format.Rate))
	}
	if latest := arrived.Add(maxAlignWait); due.After(latest) { // a sync packet that makes no sense
		due = latest
	}
	return due.Sub(now)
}

// decode turns a packet's payload into s32le PCM in st.pcm and returns the frame count.
func (st *stream) decode(payload []byte) (int, error) {
	if st.block != nil { // AES-128-CBC over the whole blocks, each packet from the same IV; the tail is in clear
		if n := len(payload) &^ 15; n > 0 {
			cipher.NewCBCDecrypter(st.block, st.ann.aesIV).CryptBlocks(payload[:n], payload[:n])
		}
	}
	if st.dec == nil { // 16-bit big-endian PCM
		n := len(payload) / 4
		if n == 0 || n > st.ann.frameLen {
			return 0, fmt.Errorf("a PCM packet of %d bytes", len(payload))
		}
		for i := 0; i < 2*n; i++ {
			binary.LittleEndian.PutUint32(st.pcm[4*i:], uint32(int32(int16(binary.BigEndian.Uint16(payload[2*i:])))<<16))
		}
		return n, nil
	}
	n, err := st.dec.decode(payload, st.samples)
	if err != nil {
		return 0, err
	}
	shift := uint(32 - st.ann.alac.BitDepth) // left-justified: the hub's wire format
	for i, s := range st.samples[:2*n] {
		binary.LittleEndian.PutUint32(st.pcm[4*i:], uint32(s<<shift))
	}
	return n, nil
}

// play feeds the hub: packets in order, silence for the ones that never came.
func (st *stream) play(sess streamer.Session) {
	defer st.wg.Done()
	var w io.WriteCloser
	refusedRun, distrust := 0, 0 // refused packets in a row, and how many that decode are still to be silenced
	st.aligning.Store(true)
	for !st.stopped() {
		gen := st.gen.Load()
		now := time.Now()
		if st.aligning.Load() {
			ts, arrived, ok := st.jit.peek()
			if !ok {
				st.sleep(50 * time.Millisecond)
				continue
			}
			if wait := st.dueIn(ts, arrived, now); wait > 0 {
				st.sleep(min(wait, 20*time.Millisecond))
				continue
			}
			if st.gen.Load() != gen {
				continue
			}
			st.aligning.Store(false)
		}
		p, res, first, n := st.jit.pop(now)
		st.askResend(first, n)
		frames := st.ann.frameLen
		switch res {
		case popWait:
			if st.jit.depth() == 0 && sess.Buffered() < underrunBelow {
				st.aligning.Store(true)
			}
			st.sleep(10 * time.Millisecond)
			continue
		case popReady:
			got, err := st.decode(p.data)
			switch {
			case err != nil:
				// Silence, which is all the listener gets to know: the log says why, once (a sender whose every
				// packet is refused sends 125 a second), and how many when the stream ends.
				if st.refused.Add(1) == 1 {
					st.c.logf("a packet did not decode and is played as silence (said once for this stream): %v", err)
				}
				clear(st.pcm)
				distrust = quarantine
				if refusedRun++; refusedRun >= maxRefusedRun {
					st.c.shutdown(fmt.Sprintf("%d packets in a row did not decode (a wrong key, or not audio): not listening further", refusedRun))
					return
				}
			case distrust > 0: // it decoded, straight after ones that did not: not believed yet
				distrust--
				st.distrusted.Add(1)
				frames = got
				clear(st.pcm)
			default:
				refusedRun = 0
				frames = got
			}
		case popLost:
			clear(st.pcm)
		}
		if st.gen.Load() != gen {
			continue // flushed while we held it
		}

		st.mu.Lock()
		begin := st.needBegin || w == nil
		if st.boundarySet && int32(p.ts-st.boundary) >= 0 {
			begin, st.boundarySet = true, false
		}
		pos, havePos := time.Duration(0), false
		if begin {
			pos, havePos = st.positionLocked(p.ts)
		}
		st.needBegin, st.wrote, st.nextTS = false, true, p.ts+uint32(frames)
		st.mu.Unlock()
		if begin {
			var err error
			if w, err = sess.Begin(st.ann.format, st.c.currentMeta()); err != nil {
				st.fail(err)
				return
			}
			if havePos && pos > 0 {
				sess.SetPosition(pos)
			}
		}
		if _, err := w.Write(st.pcm[:8*frames]); err != nil {
			st.fail(err)
			return
		}
		if st.gen.Load() != gen {
			sess.Flush() // the write straddled a flush: what it added is from before it
			st.mu.Lock()
			st.needBegin, st.wrote = true, false
			st.mu.Unlock()
		}
	}
}

// fail ends the sender's connection when the hub will not take its audio any more.
func (st *stream) fail(err error) {
	if st.stopped() {
		return
	}
	if errors.Is(err, streamer.ErrPreempted) {
		st.c.shutdown("another source is playing")
	} else {
		st.c.shutdown("the hub refused the audio: " + err.Error())
	}
}
