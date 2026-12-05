package roon

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// MOO/1 is Roon's message framing over the websocket (docs/ROON.md; node-roon-api moo.js and moomsg.js): a first
// line "MOO/1 VERB NAME", header lines "Key: value", a blank line, and a body of Content-Length bytes of
// Content-Type. VERB is REQUEST (NAME is "service/method"), CONTINUE (a subscription's update; more follow) or
// COMPLETE (the last answer to that Request-Id). Either side sends requests; each numbers its own.

type message struct {
	verb        string // REQUEST, CONTINUE, COMPLETE
	service     string // REQUEST only: "com.roonlabs.ping:1"
	name        string // REQUEST: the method ("ping"); otherwise the answer ("Success", "Changed")
	id          int64
	contentType string
	body        []byte
}

// encode frames one message as moo.js's send_request and moomsg.js's send_continue/send_complete do.
func encode(verb, name string, id int64, contentType string, body []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "MOO/1 %s %s\nRequest-Id: %d\n", verb, name, id)
	if body != nil {
		fmt.Fprintf(&b, "Content-Length: %d\nContent-Type: %s\n", len(body), contentType)
	}
	b.WriteByte('\n')
	b.Write(body)
	return b.Bytes()
}

var errBadMessage = errors.New("roon: bad MOO message")

// parse reads one message, refusing what moo.js's parse refuses.
func parse(b []byte) (message, error) {
	var m message
	bad := func(why string) (message, error) { return message{}, fmt.Errorf("%w: %s", errBadMessage, why) }
	nl := bytes.IndexByte(b, '\n')
	if nl < 0 {
		return bad("no newline")
	}
	first := string(b[:nl])
	rest, ok := strings.CutPrefix(first, "MOO/")
	if !ok {
		return bad("first line " + strconv.Quote(first))
	}
	f := strings.SplitN(rest, " ", 3)
	if len(f) != 3 || f[0] == "" || f[1] == "" || strings.ToUpper(f[1]) != f[1] {
		return bad("first line " + strconv.Quote(first))
	}
	m.verb = f[1]
	if m.verb == "REQUEST" {
		svc, method, ok := strings.Cut(f[2], "/")
		if !ok || svc == "" {
			return bad("request name " + strconv.Quote(f[2]))
		}
		m.service, m.name = svc, method
	} else {
		m.name = f[2]
	}
	haveID, length := false, -1
	pos := nl + 1
	for {
		e := bytes.IndexByte(b[pos:], '\n')
		if e < 0 {
			return bad("the header does not end")
		}
		line := string(b[pos : pos+e])
		pos += e + 1
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok || k == "" {
			return bad("header line " + strconv.Quote(line))
		}
		v = strings.TrimLeft(v, " ")
		switch k {
		case "Request-Id":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return bad("Request-Id " + strconv.Quote(v))
			}
			m.id, haveID = n, true
		case "Content-Length":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return bad("Content-Length " + strconv.Quote(v))
			}
			length = n
		case "Content-Type":
			m.contentType = v
		}
	}
	if !haveID {
		return bad("no Request-Id")
	}
	body := b[pos:]
	switch {
	case length < 0:
		if m.contentType != "" {
			return bad("Content-Type without Content-Length")
		}
		if len(body) > 0 {
			return bad("data without Content-Length")
		}
	case length > len(body):
		return bad("shorter than its Content-Length")
	case length > 0:
		if m.contentType == "" {
			return bad("Content-Length without Content-Type")
		}
		m.body = body[:length]
	}
	return m, nil
}
