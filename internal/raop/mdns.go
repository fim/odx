package raop

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
	"unicode/utf8"
)

// A minimal mDNS / DNS-SD responder (RFC 6762, 6763) for one service on one interface, and the one query the DACP
// remote needs. Standard library only: what a RAOP receiver needs is five records and an answer to four questions.

const (
	typeA   = 1
	typePTR = 12
	typeTXT = 16
	typeSRV = 33
	typeANY = 255

	classIN    = 1
	cacheFlush = 0x8000 // on a record's class: "this replaces what you have"; on a question's: "answer me directly"

	ttlHost  = 120  // records that name a host (SRV, A)
	ttlOther = 4500 // the rest

	mdnsPort      = 5353
	announceCount = 3
)

var mdnsGroup = net.IPv4(224, 0, 0, 251)

// dnsName is a domain name as its labels: a service instance's first label may hold dots and spaces.
type dnsName []string

func (n dnsName) equal(o dnsName) bool {
	if len(n) != len(o) {
		return false
	}
	for i := range n {
		if !strings.EqualFold(n[i], o[i]) {
			return false
		}
	}
	return true
}

func (n dnsName) String() string { return strings.Join(n, ".") }

type dnsQuestion struct {
	name    dnsName
	typ     uint16
	unicast bool // the asker wants the answer sent to it alone
}

type dnsRecord struct {
	name  dnsName
	typ   uint16
	flush bool
	ttl   uint32
	// by type:
	ptr       dnsName
	srvTarget dnsName
	srvPort   uint16
	txt       []string
	a         [4]byte
}

type dnsMsg struct {
	id        uint16
	response  bool
	questions []dnsQuestion
	answers   []dnsRecord
	extra     []dnsRecord // additional records (and, parsed, authority records)
}

type dnsPacker struct {
	b     []byte
	names map[string]int // a name's suffix → where it was written, for compression
}

func (p *dnsPacker) u16(v uint16) { p.b = binary.BigEndian.AppendUint16(p.b, v) }

func (p *dnsPacker) name(n dnsName) {
	for i := range n {
		key := strings.ToLower(strings.Join(n[i:], "\x00"))
		if at, ok := p.names[key]; ok {
			p.u16(0xc000 | uint16(at))
			return
		}
		if len(p.b) < 0x4000 {
			p.names[key] = len(p.b)
		}
		label := n[i]
		if len(label) > 63 {
			label = label[:63]
		}
		p.b = append(p.b, byte(len(label)))
		p.b = append(p.b, label...)
	}
	p.b = append(p.b, 0)
}

func (p *dnsPacker) record(r dnsRecord) {
	p.name(r.name)
	p.u16(r.typ)
	class := uint16(classIN)
	if r.flush {
		class |= cacheFlush
	}
	p.u16(class)
	p.b = binary.BigEndian.AppendUint32(p.b, r.ttl)
	lenAt := len(p.b)
	p.u16(0)
	switch r.typ {
	case typePTR:
		p.name(r.ptr)
	case typeSRV:
		p.u16(0) // priority
		p.u16(0) // weight
		p.u16(r.srvPort)
		p.name(r.srvTarget)
	case typeTXT:
		for _, s := range r.txt {
			if len(s) > 255 {
				s = s[:255]
			}
			p.b = append(p.b, byte(len(s)))
			p.b = append(p.b, s...)
		}
		if len(r.txt) == 0 {
			p.b = append(p.b, 0)
		}
	case typeA:
		p.b = append(p.b, r.a[:]...)
	}
	binary.BigEndian.PutUint16(p.b[lenAt:], uint16(len(p.b)-lenAt-2))
}

// pack encodes the message; a response is marked authoritative, as every mDNS response is.
func (m *dnsMsg) pack() []byte {
	p := &dnsPacker{names: map[string]int{}}
	p.u16(m.id)
	flags := uint16(0)
	if m.response {
		flags = 0x8400
	}
	p.u16(flags)
	p.u16(uint16(len(m.questions)))
	p.u16(uint16(len(m.answers)))
	p.u16(0)
	p.u16(uint16(len(m.extra)))
	for _, q := range m.questions {
		p.name(q.name)
		p.u16(q.typ)
		class := uint16(classIN)
		if q.unicast {
			class |= cacheFlush
		}
		p.u16(class)
	}
	for _, r := range m.answers {
		p.record(r)
	}
	for _, r := range m.extra {
		p.record(r)
	}
	return p.b
}

var errDNS = errors.New("mdns: malformed message")

// readName reads the name at off and returns where reading continues after it.
func readName(b []byte, off int) (dnsName, int, error) {
	var n dnsName
	end, size := -1, 0
	for jumps := 0; ; {
		if off >= len(b) {
			return nil, 0, errDNS
		}
		l := int(b[off])
		switch {
		case l == 0:
			if end < 0 {
				end = off + 1
			}
			return n, end, nil
		case l&0xc0 == 0xc0:
			if off+1 >= len(b) {
				return nil, 0, errDNS
			}
			if end < 0 {
				end = off + 2
			}
			if jumps++; jumps > 16 {
				return nil, 0, errDNS
			}
			off = int(binary.BigEndian.Uint16(b[off:]) & 0x3fff)
		case l > 63 || off+1+l > len(b):
			return nil, 0, errDNS
		default:
			if size += l + 1; size > 255 {
				return nil, 0, errDNS
			}
			n = append(n, string(b[off+1:off+1+l]))
			off += 1 + l
		}
	}
}

func parseDNS(b []byte) (*dnsMsg, error) {
	if len(b) < 12 {
		return nil, errDNS
	}
	m := &dnsMsg{id: binary.BigEndian.Uint16(b), response: b[2]&0x80 != 0}
	counts := [4]int{}
	for i := range counts {
		counts[i] = int(binary.BigEndian.Uint16(b[4+2*i:]))
	}
	off := 12
	for i := 0; i < counts[0]; i++ {
		name, next, err := readName(b, off)
		if err != nil || next+4 > len(b) {
			return nil, errDNS
		}
		class := binary.BigEndian.Uint16(b[next+2:])
		m.questions = append(m.questions, dnsQuestion{name: name, typ: binary.BigEndian.Uint16(b[next:]), unicast: class&cacheFlush != 0})
		off = next + 4
	}
	for section := 1; section < 4; section++ {
		for i := 0; i < counts[section]; i++ {
			name, next, err := readName(b, off)
			if err != nil || next+10 > len(b) {
				return nil, errDNS
			}
			r := dnsRecord{name: name, typ: binary.BigEndian.Uint16(b[next:]), flush: binary.BigEndian.Uint16(b[next+2:])&cacheFlush != 0, ttl: binary.BigEndian.Uint32(b[next+4:])}
			n := int(binary.BigEndian.Uint16(b[next+8:]))
			data := next + 10
			if data+n > len(b) {
				return nil, errDNS
			}
			off = data + n
			switch r.typ {
			case typePTR:
				if r.ptr, _, err = readName(b[:off], data); err != nil {
					return nil, errDNS
				}
			case typeSRV:
				if n < 7 {
					return nil, errDNS
				}
				r.srvPort = binary.BigEndian.Uint16(b[data+4:])
				if r.srvTarget, _, err = readName(b[:off], data+6); err != nil {
					return nil, errDNS
				}
			case typeTXT:
				for t := b[data:off]; len(t) > 0; {
					l := int(t[0])
					if 1+l > len(t) {
						return nil, errDNS
					}
					if l > 0 {
						r.txt = append(r.txt, string(t[1:1+l]))
					}
					t = t[1+l:]
				}
			case typeA:
				if n != 4 {
					return nil, errDNS
				}
				copy(r.a[:], b[data:])
			}
			if section == 1 {
				m.answers = append(m.answers, r)
			} else {
				m.extra = append(m.extra, r)
			}
		}
	}
	return m, nil
}

// mdnsService is the one service advertised: an instance of service on host:port at ip.
type mdnsService struct {
	instance string  // the instance's label: "0211223344AB@odx"
	service  dnsName // {"_raop", "_tcp"}
	host     string  // our host name's label; ".local" is added
	ip       [4]byte
	port     uint16
	txt      []string
}

func (s *mdnsService) serviceName() dnsName { return append(append(dnsName{}, s.service...), "local") }
func (s *mdnsService) instanceName() dnsName {
	return append(dnsName{s.instance}, s.serviceName()...)
}
func (s *mdnsService) hostName() dnsName { return dnsName{s.host, "local"} }

var enumName = dnsName{"_services", "_dns-sd", "_udp", "local"}

func (s *mdnsService) ptr() dnsRecord {
	return dnsRecord{name: s.serviceName(), typ: typePTR, ttl: ttlOther, ptr: s.instanceName()}
}
func (s *mdnsService) enum() dnsRecord {
	return dnsRecord{name: enumName, typ: typePTR, ttl: ttlOther, ptr: s.serviceName()}
}
func (s *mdnsService) srv() dnsRecord {
	return dnsRecord{name: s.instanceName(), typ: typeSRV, flush: true, ttl: ttlHost, srvTarget: s.hostName(), srvPort: s.port}
}
func (s *mdnsService) txtRecord() dnsRecord {
	return dnsRecord{name: s.instanceName(), typ: typeTXT, flush: true, ttl: ttlOther, txt: s.txt}
}
func (s *mdnsService) addr() dnsRecord {
	return dnsRecord{name: s.hostName(), typ: typeA, flush: true, ttl: ttlHost, a: s.ip}
}

// announcement is every record, unasked: sent when the service starts, and with no time to live when it stops.
func (s *mdnsService) announcement(goodbye bool) *dnsMsg {
	m := &dnsMsg{response: true, answers: []dnsRecord{s.ptr(), s.enum(), s.srv(), s.txtRecord(), s.addr()}}
	if goodbye {
		for i := range m.answers {
			m.answers[i].ttl = 0
		}
	}
	return m
}

// answer is the response to a query, nil when it asks nothing of ours. legacy is a query from an ordinary resolver
// (not from the mDNS port): its answer echoes the question and is sent to it alone, with short lives and no
// cache-flush, as RFC 6762 §6.7 asks.
func (s *mdnsService) answer(q *dnsMsg, legacy bool) *dnsMsg {
	if q.response {
		return nil
	}
	r := &dnsMsg{response: true}
	add := func(to *[]dnsRecord, rec dnsRecord) {
		for _, have := range append(r.answers, r.extra...) {
			if have.typ == rec.typ && have.name.equal(rec.name) {
				return
			}
		}
		*to = append(*to, rec)
	}
	known := func(rec dnsRecord) bool {
		for _, k := range q.answers {
			if k.typ == typePTR && k.name.equal(rec.name) && k.ptr.equal(rec.ptr) && k.ttl >= rec.ttl/2 {
				return true
			}
		}
		return false
	}
	wants := func(q dnsQuestion, typ uint16) bool { return q.typ == typ || q.typ == typeANY }
	var withService, withHost bool
	for _, qu := range q.questions {
		switch {
		case qu.name.equal(s.serviceName()) && wants(qu, typePTR):
			if !known(s.ptr()) {
				add(&r.answers, s.ptr())
				withService = true
			}
		case qu.name.equal(enumName) && wants(qu, typePTR):
			if !known(s.enum()) {
				add(&r.answers, s.enum())
			}
		case qu.name.equal(s.instanceName()):
			if wants(qu, typeSRV) {
				add(&r.answers, s.srv())
				withHost = true
			}
			if wants(qu, typeTXT) {
				add(&r.answers, s.txtRecord())
			}
		case qu.name.equal(s.hostName()) && wants(qu, typeA):
			add(&r.answers, s.addr())
		}
	}
	if len(r.answers) == 0 {
		return nil
	}
	if withService {
		add(&r.extra, s.srv())
		add(&r.extra, s.txtRecord())
	}
	if withService || withHost {
		add(&r.extra, s.addr())
	}
	if legacy {
		r.id, r.questions = q.id, q.questions
		for _, recs := range [][]dnsRecord{r.answers, r.extra} {
			for i := range recs {
				recs[i].flush, recs[i].ttl = false, min(recs[i].ttl, 10)
			}
		}
	}
	return r
}

// instanceLabel is a RAOP receiver's instance name: its hardware address, "@", the name shown to the listener.
func instanceLabel(mac [6]byte, name string) string {
	label := fmt.Sprintf("%X@%s", mac[:], name)
	for len(label) > 63 { // a label holds 63 bytes: cut whole characters
		_, n := utf8.DecodeLastRuneInString(label)
		label = label[:len(label)-n]
	}
	return label
}

// hostLabel is a host name of our own for the SRV record, so the address advertised is the one we were told to
// serve on whatever this machine's name resolves to.
func hostLabel(mac [6]byte, name string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		switch {
		case c >= 'a' && c <= 'z' || c >= '0' && c <= '9':
			b.WriteRune(c)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	base := strings.Trim(b.String(), "-")
	if base == "" {
		base = "airplay"
	}
	if len(base) > 40 {
		base = strings.Trim(base[:40], "-")
	}
	return fmt.Sprintf("%s-%x", base, mac[3:])
}

// mdnsResponder serves one service on one socket. group is where unsolicited and multicast answers go
// (224.0.0.251:5353 in service); a query from any other port than the group's is a legacy one.
type mdnsResponder struct {
	conn        *net.UDPConn
	group       *net.UDPAddr
	svc         *mdnsService
	logf        func(string, ...any)
	announceGap time.Duration // between the opening announcements: 1 s
	// onLink says whether a question's source is one to answer; nil for the link of the address advertised (linkOf).
	onLink func(net.IP) bool
}

// run announces the service, answers queries until ctx is cancelled, says goodbye and closes the socket.
func (r *mdnsResponder) run(ctx context.Context) error {
	defer r.conn.Close()
	gap := r.announceGap
	if gap == 0 {
		gap = time.Second
	}
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		announce := r.svc.announcement(false).pack()
		for i := 0; i < announceCount; i++ {
			if _, err := r.conn.WriteToUDP(announce, r.group); err != nil && r.logf != nil {
				r.logf("airplay: mDNS announcement: %v", err)
			}
			select {
			case <-time.After(gap):
			case <-ctx.Done():
				i = announceCount
			case <-stopped:
				return
			}
		}
		select {
		case <-ctx.Done():
			r.conn.WriteToUDP(r.svc.announcement(true).pack(), r.group)
			r.conn.SetReadDeadline(time.Unix(1, 0)) // wake the reader
		case <-stopped:
		}
	}()
	onLink := r.onLink
	if onLink == nil {
		onLink = linkOf(net.IP(r.svc.ip[:]))
	}
	var unicast unicastLimiter
	buf := make([]byte, 9000)
	for {
		n, from, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("mDNS: %w", err)
		}
		if !onLink(from.IP) { // not this link's question, wherever it came from (mdns_guard.go)
			continue
		}
		q, err := parseDNS(buf[:n])
		if err != nil {
			continue
		}
		legacy := from.Port != r.group.Port
		if resp := r.svc.answer(q, legacy); resp != nil {
			to := r.group
			if legacy {
				if !unicast.allow(from.IP, time.Now()) {
					continue
				}
				to = from
			}
			r.conn.WriteToUDP(resp.pack(), to)
		}
	}
}

// mdnsLookupSRV asks dst (the mDNS group in service) for name's SRV record and returns its port. The question is
// sent from a socket of our own asking for a direct answer, a few times until ctx ends.
func mdnsLookupSRV(ctx context.Context, local net.IP, dst *net.UDPAddr, name dnsName) (uint16, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: local})
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if dst.IP.IsMulticast() {
		if err := setMulticastInterface(conn, local); err != nil {
			return 0, err
		}
	}
	stop := context.AfterFunc(ctx, func() { conn.SetReadDeadline(time.Unix(1, 0)) })
	defer stop()
	query := (&dnsMsg{questions: []dnsQuestion{{name: name, typ: typeSRV, unicast: true}}}).pack()
	buf := make([]byte, 9000)
	for wait := 250 * time.Millisecond; ctx.Err() == nil; wait *= 2 {
		if _, err := conn.WriteToUDP(query, dst); err != nil {
			return 0, err
		}
		conn.SetReadDeadline(time.Now().Add(wait))
		for ctx.Err() == nil {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				break
			}
			m, err := parseDNS(buf[:n])
			if err != nil || !m.response {
				continue
			}
			for _, r := range append(m.answers, m.extra...) {
				if r.typ == typeSRV && r.name.equal(name) && r.srvPort != 0 {
					return r.srvPort, nil
				}
			}
		}
	}
	return 0, fmt.Errorf("mDNS: nobody answered for %s", name)
}
