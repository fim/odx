package upnp

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// maxSOAPBody bounds a control request. The largest honest one is SetAVTransportURI with a track's DIDL-Lite, a few
// kilobytes; artwork embedded as a data: URL can push that to tens.
const maxSOAPBody = 512 << 10

// upnpError is a UPnP action error, sent to the control point as a SOAP fault.
type upnpError struct {
	code int
	desc string
}

func (e *upnpError) Error() string { return fmt.Sprintf("UPnP error %d: %s", e.code, e.desc) }

func errUPnP(code int, desc string) error { return &upnpError{code, desc} }

var (
	errInvalidAction = errUPnP(401, "Invalid Action")
	errInvalidArgs   = errUPnP(402, "Invalid Args")
)

// call is one action invocation: the arguments received and those to send back.
type call struct {
	action string
	in     map[string]string
	out    map[string]string
	req    *http.Request
}

// arg is an input argument with the white space around it removed; "" when the control point left it out.
func (c *call) arg(name string) string { return strings.TrimSpace(c.in[name]) }

var errNoAction = errors.New("no action in the SOAP body")

// parseSOAP reads the action and its arguments from a SOAP envelope. Control points differ in prefixes, white
// space and how they carry metadata (escaped text, CDATA, or the DIDL-Lite document itself, unescaped), so the
// envelope is read for its shape rather than validated: the action is the first element inside Body, the arguments
// are its children.
func parseSOAP(body []byte) (action string, args map[string]string, err error) {
	d := xml.NewDecoder(bytes.NewReader(body))
	d.Strict = false
	d.Entity = xml.HTMLEntity
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	args = map[string]string{}
	const (
		outside = iota
		inBody
		inAction
		inArg
	)
	var (
		where    = outside
		depth    int // of the element being read, within its level
		name     string
		text     strings.Builder
		start    int64
		nested   bool
		complete bool
	)
	for {
		before := d.InputOffset()
		tok, terr := d.Token()
		if terr != nil {
			break
		}
		switch e := tok.(type) {
		case xml.StartElement:
			switch where {
			case outside:
				if e.Name.Local == "Body" {
					where = inBody
				}
			case inBody:
				action, where = e.Name.Local, inAction
			case inAction:
				name, where, depth, nested, start = e.Name.Local, inArg, 0, false, d.InputOffset()
				text.Reset()
			case inArg:
				depth++
				nested = true
			}
		case xml.CharData:
			if where == inArg {
				text.Write(e)
			}
		case xml.EndElement:
			switch where {
			case inArg:
				if depth > 0 {
					depth--
					continue
				}
				v := text.String()
				if nested { // an XML document where its escaped text belongs: take it as written
					v = string(body[start:before])
				}
				if _, dup := args[name]; !dup {
					args[name] = v
				}
				where = inAction
			case inAction:
				complete = true
				where = outside
			case inBody:
				where = outside
			}
		}
		if complete {
			break
		}
	}
	if action == "" || !complete {
		return "", nil, errNoAction
	}
	return action, args, nil
}

// serveControl answers a SOAP action for def by calling invoke.
func serveControl(w http.ResponseWriter, r *http.Request, def *serviceDef, invoke func(*call) error) {
	if r.Method != http.MethodPost && r.Method != "M-POST" {
		w.Header().Set("Allow", "POST")
		http.Error(w, "control requests are POSTs", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSOAPBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "unreadable request", http.StatusBadRequest)
		return
	}
	name, args, err := parseSOAP(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	a := def.action(name)
	if a == nil {
		writeFault(w, errInvalidAction)
		return
	}
	c := &call{action: name, in: args, out: map[string]string{}, req: r}
	if err := invoke(c); err != nil {
		writeFault(w, err)
		return
	}
	var b strings.Builder
	b.WriteString(xmlDecl + soapOpen)
	fmt.Fprintf(&b, `<u:%sResponse xmlns:u="%s">`, name, def.urn())
	for _, o := range a.out {
		b.WriteString("<" + o.name + ">" + xmlText(c.out[o.name]) + "</" + o.name + ">")
	}
	fmt.Fprintf(&b, "</u:%sResponse>%s", name, soapClose)
	writeXML(w, http.StatusOK, b.String())
}

const (
	soapOpen  = `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`
	soapClose = `</s:Body></s:Envelope>`
)

// writeFault sends err as a UPnP error; an error that is none is 501 Action Failed.
func writeFault(w http.ResponseWriter, err error) {
	var ue *upnpError
	if !errors.As(err, &ue) {
		ue = &upnpError{501, "Action Failed: " + err.Error()}
	}
	writeXML(w, http.StatusInternalServerError, xmlDecl+soapOpen+
		`<s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0">`+
		fmt.Sprintf("<errorCode>%d</errorCode><errorDescription>%s</errorDescription>", ue.code, xmlText(ue.desc))+
		`</UPnPError></detail></s:Fault>`+soapClose)
}

func writeXML(w http.ResponseWriter, status int, doc string) {
	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.Header()["EXT"] = []string{""}
	w.Header().Set("Content-Length", fmt.Sprint(len(doc)))
	w.WriteHeader(status)
	io.WriteString(w, doc)
}
