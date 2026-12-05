package upnp

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GENA eventing (UPnP Device Architecture 1.0, section 4): a control point subscribes with a callback URL, is sent
// the whole evented state at once (SEQ 0) and each change after it, and renews before its timeout.
//
// A subscription makes the renderer send requests, so it is bounded by who asked: events go only to the address
// the SUBSCRIBE came from, dialled under the guard of netguard.go, and one address holds only so many.

const (
	maxSubscriptions = 32   // per service: a household's control points, with room for ones that never unsubscribe
	maxSubsPerSource = 8    // … of which one address holds this many: a control point has one, or one per window
	maxSubTimeout    = 1800 // seconds granted at most, and for "infinite"
	maxCallbacks     = 4    // callback URLs kept of one subscription
	maxEventFailures = 4    // events in a row a subscriber may fail to take before it is dropped
)

// kv is one state variable's value in an event. channel is RenderingControl's (Volume and Mute are per channel).
type kv struct{ name, value, channel string }

// eventer is one service's subscriptions.
type eventer struct {
	lastChangeNS string      // the LastChange document's namespace; "" for a service that events its variables themselves
	current      func() []kv // the whole evented state, for a new subscriber
	gap          time.Duration
	peers, local *http.Client // events to subscribers elsewhere, and to ones on this machine
	thisMachine  func(net.IP) bool
	logf         func(string, ...any)

	mu     sync.Mutex
	subs   map[string]*subscription
	made   uint64 // subscriptions ever made: their order
	closed bool
	wg     sync.WaitGroup
}

type subscription struct {
	sid       string
	callbacks []string
	source    string // the address that subscribed, and the only one its callbacks name
	local     bool   // … which is this machine
	made      uint64
	stop      chan struct{}
	wake      chan struct{} // buffered 1: something is pending

	// guarded by the eventer's mu
	expires time.Time
	pending []kv
	failing bool      // its last event could not be delivered
	renewed time.Time // when it was made or last renewed
}

func newEventer(lastChangeNS string, opt options, logf func(string, ...any), current func() []kv) *eventer {
	// A control point that has gone away must not hold a subscriber's queue for long; its events are dropped.
	// A redirect is not followed: an event goes where its subscriber is, or nowhere.
	client := func(local bool) *http.Client {
		return &http.Client{Timeout: 5 * time.Second,
			Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 1, IdleConnTimeout: 30 * time.Second,
				DialContext: (&net.Dialer{Timeout: 5 * time.Second, Control: dialControl(local)}).DialContext},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	thisMachine := opt.thisMachine
	if thisMachine == nil {
		thisMachine = ownAddress
	}
	return &eventer{
		lastChangeNS: lastChangeNS, current: current, gap: opt.eventGap, logf: logf, subs: map[string]*subscription{},
		peers: client(false), local: client(true), thisMachine: thisMachine,
	}
}

// notify queues changes for every subscriber. Changes to a variable not yet sent replace each other, which is what
// moderates a burst: a subscriber gets the latest values, at most one event per gap.
func (e *eventer) notify(changes []kv) {
	if len(changes) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	for sid, s := range e.subs {
		if now.After(s.expires) {
			e.dropLocked(sid)
			continue
		}
		s.pending = merge(s.pending, changes)
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func merge(pending, changes []kv) []kv {
next:
	for _, c := range changes {
		for i := range pending {
			if pending[i].name == c.name && pending[i].channel == c.channel {
				pending[i].value = c.value
				continue next
			}
		}
		pending = append(pending, c)
	}
	return pending
}

func (e *eventer) dropLocked(sid string) {
	if s, ok := e.subs[sid]; ok {
		close(s.stop)
		delete(e.subs, sid)
	}
}

// close ends every subscription and waits for their senders.
func (e *eventer) close() {
	e.mu.Lock()
	e.closed = true
	for sid := range e.subs {
		e.dropLocked(sid)
	}
	e.mu.Unlock()
	e.wg.Wait()
	e.peers.CloseIdleConnections()
	e.local.CloseIdleConnections()
}

// send delivers one subscription's events, in order, until it is dropped.
func (e *eventer) send(s *subscription) {
	defer e.wg.Done()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-s.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	failures := 0
	for seq := uint32(0); ; {
		var changes []kv
		e.mu.Lock()
		if seq == 0 {
			// The first event is the whole state. What was queued before it is read is part of it; what changes
			// after is queued again, so nothing is lost and at worst a value is sent twice.
			s.pending = nil
		} else {
			changes, s.pending = s.pending, nil
		}
		expires := s.expires
		e.mu.Unlock()
		if seq == 0 {
			changes = e.current()
		}
		if len(changes) > 0 {
			err := e.deliver(ctx, s, seq, e.encode(changes))
			if ctx.Err() == nil {
				e.mu.Lock()
				s.failing = err != nil
				e.mu.Unlock()
			}
			switch {
			case err == nil:
				failures = 0
			case ctx.Err() != nil:
			default:
				e.logf("upnp: event %d to %s: %v", seq, s.callbacks[0], err)
				if failures++; failures >= maxEventFailures { // a control point that left without unsubscribing
					e.mu.Lock()
					if e.subs[s.sid] == s {
						e.dropLocked(s.sid)
					}
					e.mu.Unlock()
					return
				}
			}
			if seq++; seq == 0 {
				seq = 1 // the key wraps to 1, never back to the initial event's 0
			}
		}
		gap := time.NewTimer(e.gap)
		select {
		case <-s.stop:
			gap.Stop()
			return
		case <-gap.C:
		}
		expiry := time.NewTimer(time.Until(expires))
		select {
		case <-s.stop:
			expiry.Stop()
			return
		case <-s.wake:
			expiry.Stop()
		case <-expiry.C:
			e.mu.Lock()
			if time.Now().After(s.expires) { // not renewed meanwhile
				if e.subs[s.sid] == s {
					e.dropLocked(s.sid)
				}
				e.mu.Unlock()
				return
			}
			e.mu.Unlock()
		}
	}
}

// deliver sends one NOTIFY to the first of the subscription's callbacks that takes it.
func (e *eventer) deliver(ctx context.Context, s *subscription, seq uint32, body []byte) error {
	var last error
	client := e.peers
	if s.local {
		client = e.local
	}
	for _, cb := range s.callbacks {
		req, err := http.NewRequestWithContext(ctx, "NOTIFY", cb, bytes.NewReader(body))
		if err != nil {
			last = err
			continue
		}
		req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
		req.Header.Set("NT", "upnp:event")
		req.Header.Set("NTS", "upnp:propchange")
		req.Header.Set("SID", s.sid)
		req.Header.Set("SEQ", strconv.FormatUint(uint64(seq), 10))
		resp, err := client.Do(req)
		if err != nil {
			last = err
			continue
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			return nil
		}
		last = fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return last
}

// encode writes changes as a GENA property set: one LastChange property holding an event document for
// AVTransport and RenderingControl, a property per variable otherwise.
func (e *eventer) encode(changes []kv) []byte {
	var b strings.Builder
	b.WriteString(xmlDecl + `<e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">`)
	if e.lastChangeNS == "" {
		for _, c := range changes {
			b.WriteString("<e:property><" + c.name + ">" + xmlText(c.value) + "</" + c.name + "></e:property>")
		}
	} else {
		var doc strings.Builder
		doc.WriteString(`<Event xmlns="` + e.lastChangeNS + `"><InstanceID val="0">`)
		for _, c := range changes {
			doc.WriteString("<" + c.name)
			if c.channel != "" {
				doc.WriteString(` channel="` + xmlAttr(c.channel) + `"`)
			}
			doc.WriteString(` val="` + xmlAttr(c.value) + `"/>`)
		}
		doc.WriteString("</InstanceID></Event>")
		b.WriteString("<e:property><LastChange>" + xmlText(doc.String()) + "</LastChange></e:property>")
	}
	b.WriteString("</e:propertyset>")
	return []byte(b.String())
}

// serveHTTP answers SUBSCRIBE and UNSUBSCRIBE.
func (e *eventer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	sid, nt, cb := r.Header.Get("SID"), r.Header.Get("NT"), r.Header.Get("CALLBACK")
	switch r.Method {
	case "SUBSCRIBE":
		timeout := parseTimeout(r.Header.Get("TIMEOUT"))
		switch {
		case sid != "" && (nt != "" || cb != ""):
			http.Error(w, "a renewal names no callback", http.StatusBadRequest)
			return
		case sid != "":
			if !e.renew(sid, timeout) {
				http.Error(w, "no such subscription", http.StatusPreconditionFailed)
				return
			}
		default:
			from := remoteIP(r)
			callbacks := parseCallbacks(cb, from)
			if nt != "upnp:event" || len(callbacks) == 0 {
				http.Error(w, "a subscription needs NT: upnp:event and an http CALLBACK at the subscriber's own address", http.StatusPreconditionFailed)
				return
			}
			if sid = e.subscribe(callbacks, timeout, from.String(), e.thisMachine(from)); sid == "" {
				http.Error(w, "too many subscriptions", http.StatusServiceUnavailable)
				return
			}
		}
		w.Header().Set("SID", sid)
		w.Header().Set("TIMEOUT", "Second-"+strconv.Itoa(timeout))
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	case "UNSUBSCRIBE":
		switch {
		case nt != "" || cb != "":
			http.Error(w, "an UNSUBSCRIBE names no callback", http.StatusBadRequest)
		case sid == "" || !e.unsubscribe(sid):
			http.Error(w, "no such subscription", http.StatusPreconditionFailed)
		default:
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		}
	default:
		w.Header().Set("Allow", "SUBSCRIBE, UNSUBSCRIBE")
		http.Error(w, "event URLs take SUBSCRIBE and UNSUBSCRIBE", http.StatusMethodNotAllowed)
	}
}

// subscribe makes a subscription for the control point at source. It is never refused for want of room, so that
// subscriptions nobody listens for (they last up to half an hour) lock no control point out: an address that holds
// its share gives up its own oldest, and when the service is full one subscription goes, chosen so that it is not a
// living control point's only one while there is another to take (fullEvictLocked).
func (e *eventer) subscribe(callbacks []string, timeout int, source string, local bool) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	for sid, s := range e.subs {
		if now.After(s.expires) {
			e.dropLocked(sid)
		}
	}
	if e.closed {
		return ""
	}
	held := map[string]int{}
	var own *subscription // the oldest of source's
	for _, s := range e.subs {
		held[s.source]++
		if s.source == source && (own == nil || s.made < own.made) {
			own = s
		}
	}
	var evict *subscription
	if held[source] >= maxSubsPerSource {
		evict = own
	} else if len(e.subs) >= maxSubscriptions {
		evict = e.fullEvictLocked(held)
	}
	if evict != nil {
		e.logf("upnp: %d event subscriptions are held (%d by %s); one of %s makes room for one from %s", len(e.subs), held[evict.source], evict.source, evict.source, source)
		e.dropLocked(evict.sid)
	}
	e.made++
	s := &subscription{sid: "uuid:" + randomUUID(), callbacks: callbacks, source: source, local: local, made: e.made,
		stop: make(chan struct{}), wake: make(chan struct{}, 1), expires: now.Add(time.Duration(timeout) * time.Second), renewed: now}
	e.subs[s.sid] = s
	e.wg.Add(1)
	go e.send(s)
	return s.sid
}

// fullEvictLocked chooses the subscription that makes room in a full service; held is how many each address has.
//   - Among addresses holding more than one, the oldest subscription of them all: an address loses a spare, never
//     its only one, and no address is singled out for holding the most.
//   - When every address holds exactly one (some thirty of them: a household does not have that many control
//     points, so most are dead or made to crowd), one whose last event could not be delivered, the oldest of
//     those: nobody is listening there.
//   - Failing that, the one that has gone longest without being renewed: a control point that is there renews.
func (e *eventer) fullEvictLocked(held map[string]int) *subscription {
	var spare, failing, stale *subscription
	for _, s := range e.subs {
		if held[s.source] > 1 && (spare == nil || s.made < spare.made) {
			spare = s
		}
		if s.failing && (failing == nil || s.made < failing.made) {
			failing = s
		}
		if stale == nil || s.renewed.Before(stale.renewed) || (s.renewed.Equal(stale.renewed) && s.made < stale.made) {
			stale = s
		}
	}
	switch {
	case spare != nil:
		return spare
	case failing != nil:
		return failing
	}
	return stale
}

func (e *eventer) renew(sid string, timeout int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, ok := e.subs[sid]
	if !ok {
		return false
	}
	if time.Now().After(s.expires) {
		e.dropLocked(sid)
		return false
	}
	s.renewed = time.Now()
	s.expires = s.renewed.Add(time.Duration(timeout) * time.Second)
	return true
}

func (e *eventer) unsubscribe(sid string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.subs[sid]; !ok {
		return false
	}
	e.dropLocked(sid)
	return true
}

// parseTimeout reads a TIMEOUT header ("Second-1800", "Second-infinite") as the seconds to grant.
func parseTimeout(v string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(v), "Second-"))
	if err != nil || n < 1 || n > maxSubTimeout {
		return maxSubTimeout
	}
	return n
}

// parseCallbacks reads a CALLBACK header: one or more <URL>, of which those are kept that are http and name the
// address the SUBSCRIBE came from, as an address (a name could resolve to anything by the time it is dialled).
func parseCallbacks(v string, from net.IP) []string {
	var out []string
	for len(out) < maxCallbacks {
		i := strings.IndexByte(v, '<')
		if i < 0 {
			break
		}
		j := strings.IndexByte(v[i:], '>')
		if j < 0 {
			break
		}
		raw := v[i+1 : i+j]
		v = v[i+j+1:]
		if u, err := url.Parse(raw); err == nil && u.Scheme == "http" && from != nil && from.Equal(net.ParseIP(u.Hostname())) {
			out = append(out, u.String())
		}
	}
	return out
}

// randomUUID is a version 4 UUID.
func randomUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
