package slimproto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/fim/odx/internal/streamer"
)

// The frames of SlimProto (Logitech's documented Squeezebox protocol, TCP 3483). A player's frame is a four-letter
// opcode, a 32-bit length and the payload; a server's is a 16-bit length (of opcode and payload), the opcode and
// the payload. Every number is big-endian.

const (
	deviceID      = 12                   // the id SqueezePlay-family software players (squeezelite) announce
	reconnectFlag = 0x4000               // in HELO's WLAN channel list: this player was connected before
	maxRate       = 192000               // streamer.Format's ceiling
	capsHead      = "Model=squeezelite," // what Roon and Lyrion know a software Squeezebox as
	capsTail      = ",HasDigitalOut=1,Firmware=v2.0.0,MaxSampleRate=192000," +
		"flc,pcm,aif" // only lossless, only what the decoder is asked for
	strmFixed = 24
)

// clientFrame builds a player's frame.
func clientFrame(op string, payload []byte) []byte {
	b := make([]byte, 0, 8+len(payload))
	b = append(b, op[:4]...)
	b = binary.BigEndian.AppendUint32(b, uint32(len(payload)))
	return append(b, payload...)
}

// readServerFrame reads one frame from the server.
func readServerFrame(r io.Reader) (op string, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(r, h[:]); err != nil {
		return "", nil, err
	}
	n := int(binary.BigEndian.Uint16(h[:]))
	if n < 4 {
		return "", nil, fmt.Errorf("slimproto: a %d-byte frame has no opcode", n)
	}
	b := make([]byte, n)
	if _, err = io.ReadFull(r, b); err != nil {
		return "", nil, err
	}
	return string(b[:4]), b[4:], nil
}

// helo is the player's introduction.
type helo struct {
	MAC           [6]byte
	Reconnect     bool
	BytesReceived uint64
	Caps          string
}

func (h helo) encode() []byte {
	p := make([]byte, 36, 36+len(h.Caps))
	p[0] = deviceID
	// p[1]: firmware revision 0
	copy(p[2:8], h.MAC[:])
	// p[8:24]: UUID, unused
	if h.Reconnect {
		binary.BigEndian.PutUint16(p[24:], reconnectFlag)
	}
	binary.BigEndian.PutUint64(p[26:], h.BytesReceived)
	// p[34:36]: language, unused
	return clientFrame("HELO", append(p, h.Caps...))
}

// stat is the player's status report; Event says why it is sent ("STMs": the track started, …).
type stat struct {
	Event         string
	StreamBufSize uint32 // the stream (undecoded) buffer, bytes
	StreamBufFull uint32
	BytesReceived uint64 // of the current stream
	Jiffies       uint32 // the player's clock, ms
	OutBufSize    uint32 // the output (decoded) buffer, bytes
	OutBufFull    uint32
	ElapsedMs     uint32 // of the track being heard
	ServerStamp   uint32 // echoed from a "strm t"
}

func (s stat) encode() []byte {
	p := make([]byte, 53)
	be := binary.BigEndian
	copy(p[0:4], s.Event)
	// p[4:7]: CR/LF count, MAS initialised, MAS mode (hardware players only)
	be.PutUint32(p[7:], s.StreamBufSize)
	be.PutUint32(p[11:], s.StreamBufFull)
	be.PutUint64(p[15:], s.BytesReceived)
	be.PutUint16(p[23:], 0xffff) // signal strength: not wireless
	be.PutUint32(p[25:], s.Jiffies)
	be.PutUint32(p[29:], s.OutBufSize)
	be.PutUint32(p[33:], s.OutBufFull)
	be.PutUint32(p[37:], s.ElapsedMs/1000)
	// p[41:43]: voltage
	be.PutUint32(p[43:], s.ElapsedMs)
	be.PutUint32(p[47:], s.ServerStamp)
	// p[51:53]: error code
	return clientFrame("STAT", p)
}

// irFrame is a remote-control button, which servers act on as if the listener pressed it.
func irFrame(jiffies, code uint32) []byte {
	p := make([]byte, 10)
	binary.BigEndian.PutUint32(p, jiffies)
	// p[4], p[5]: code format and bit count, which servers ignore
	binary.BigEndian.PutUint32(p[6:], code)
	return clientFrame("IR  ", p)
}

// The Slim Devices remote's codes (the server's IR/Slim_Devices_Remote.ir).
const (
	irPlay  = 0x768910ef
	irPause = 0x768920df
	irNext  = 0x7689a05f
	irPrev  = 0x7689c03f
)

// strm is the server's stream command.
type strm struct {
	Cmd        byte // s start, p pause, u unpause, q stop, f flush, t status, a skip ahead
	Autostart  byte // '0' wait for u, '1' start when buffered, '2'/'3' the same after a "cont"
	Format     byte // 'f' FLAC, 'p' PCM, '?' told later by "codc"; others are never advertised
	SampleSize byte // PCM only: '0'…'3' for 8…32 bits, '?' when the stream describes itself
	SampleRate byte
	Channels   byte
	Endian     byte // '0' big, '1' little
	Threshold  byte // KB of stream to hold before starting
	Flags      byte
	ReplayGain uint32 // for p, u, a and t: a time in ms
	Port       uint16
	IP         [4]byte // 0.0.0.0: the server of the control connection
	Header     []byte  // the HTTP request to send for the stream
}

func parseStrm(p []byte) (strm, error) {
	if len(p) < strmFixed {
		return strm{}, errors.New("slimproto: short strm frame")
	}
	s := strm{Cmd: p[0], Autostart: p[1], Format: p[2], SampleSize: p[3], SampleRate: p[4], Channels: p[5],
		Endian: p[6], Threshold: p[7], Flags: p[11], ReplayGain: binary.BigEndian.Uint32(p[14:]),
		Port: binary.BigEndian.Uint16(p[18:]), Header: p[strmFixed:]}
	copy(s.IP[:], p[20:24])
	return s, nil
}

// pcmRates is the protocol's sample-rate table, indexed by the rate byte less '0'.
var pcmRates = [...]int{11025, 22050, 32000, 44100, 48000, 8000, 12000, 16000, 24000, 96000, 88200, 176400, 192000}

// pcm is the raw PCM a strm frame describes; ok is false when it leaves that to the stream's own header.
func (s strm) pcm() (f streamer.Format, bigEndian, ok bool) {
	size, rate, ch := int(s.SampleSize)-'0', int(s.SampleRate)-'0', int(s.Channels)-'0'
	if size < 0 || size > 3 || rate < 0 || rate >= len(pcmRates) || ch < 1 || ch > 2 {
		return streamer.Format{}, false, false
	}
	return streamer.Format{Rate: pcmRates[rate], Channels: ch, Bits: 8 * (size + 1)}, s.Endian == '0', true
}

// parseDiscovery reads a server's answer to a discovery broadcast: 'E', then tag (4 bytes), length (1), value.
func parseDiscovery(b []byte) (map[string]string, bool) {
	if len(b) == 0 || b[0] != 'E' {
		return nil, false
	}
	tlv := map[string]string{}
	for b = b[1:]; len(b) >= 5; {
		n := int(b[4])
		if len(b) < 5+n {
			break
		}
		tlv[string(b[:4])] = string(b[5 : 5+n])
		b = b[5+n:]
	}
	return tlv, true
}

// capabilitiesFor is HELO's capability list for a player called name. Model stays squeezelite (what servers recognise);
// ModelName is what Roon shows for the device, so it carries the player's name, without the commas and equals signs
// that would split the list.
func capabilitiesFor(name string) string {
	name = strings.TrimSpace(strings.NewReplacer(",", " ", "=", " ", "\x00", "").Replace(name))
	if name == "" {
		name = "SqueezeLite"
	}
	return capsHead + "ModelName=" + name + capsTail
}
