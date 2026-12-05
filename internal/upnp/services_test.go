package upnp

import (
	"encoding/xml"
	"io"
	"net/http"
	"strings"
	"testing"
)

type xmlDevice struct {
	Spec struct {
		Major int `xml:"major"`
		Minor int `xml:"minor"`
	} `xml:"specVersion"`
	Device struct {
		DeviceType   string `xml:"deviceType"`
		FriendlyName string `xml:"friendlyName"`
		UDN          string `xml:"UDN"`
		Services     []struct {
			Type    string `xml:"serviceType"`
			ID      string `xml:"serviceId"`
			SCPD    string `xml:"SCPDURL"`
			Control string `xml:"controlURL"`
			Event   string `xml:"eventSubURL"`
		} `xml:"serviceList>service"`
	} `xml:"device"`
}

type xmlSCPD struct {
	Actions []struct {
		Name string `xml:"name"`
		Args []struct {
			Name      string `xml:"name"`
			Direction string `xml:"direction"`
			Related   string `xml:"relatedStateVariable"`
		} `xml:"argumentList>argument"`
	} `xml:"actionList>action"`
	Vars []struct {
		SendEvents string `xml:"sendEvents,attr"`
		Name       string `xml:"name"`
		DataType   string `xml:"dataType"`
	} `xml:"serviceStateTable>stateVariable"`
}

func get(t *testing.T, url string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func TestDescriptionIsAMediaRendererWithItsThreeServices(t *testing.T) {
	h := newHarness(t)
	resp, raw := get(t, h.base+"/upnp/device.xml")
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/xml") {
		t.Fatalf("%d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(resp.Header.Get("Server"), "UPnP/1.0") {
		t.Fatalf("Server: %q", resp.Header.Get("Server"))
	}
	var d xmlDevice
	if err := xml.Unmarshal(raw, &d); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	if d.Spec.Major != 1 || d.Device.DeviceType != "urn:schemas-upnp-org:device:MediaRenderer:1" ||
		d.Device.FriendlyName != "odx" || d.Device.UDN != "uuid:00000000-0000-4000-8000-000000000001" {
		t.Fatalf("%+v", d)
	}
	// The description says who made the renderer: odx. It never claims the maker of the hardware odx controls.
	if !strings.Contains(string(raw), "<manufacturer>odx</manufacturer>") || strings.Contains(strings.ToUpper(string(raw)), "DEQX") {
		t.Fatalf("the description's maker: %s", raw)
	}
	want := map[string][]string{
		"AVTransport": {"SetAVTransportURI", "SetNextAVTransportURI", "GetMediaInfo", "GetTransportInfo", "GetPositionInfo", "GetDeviceCapabilities",
			"GetTransportSettings", "Stop", "Play", "Pause", "Seek", "Next", "Previous", "GetCurrentTransportActions"},
		"RenderingControl":  {"ListPresets", "SelectPreset", "GetVolume", "SetVolume", "GetMute", "SetMute"},
		"ConnectionManager": {"GetProtocolInfo", "GetCurrentConnectionIDs", "GetCurrentConnectionInfo"},
	}
	if len(d.Device.Services) != len(want) {
		t.Fatalf("%d services", len(d.Device.Services))
	}
	for _, s := range d.Device.Services {
		name := strings.TrimSuffix(strings.TrimPrefix(s.Type, "urn:schemas-upnp-org:service:"), ":1")
		actions, ok := want[name]
		if !ok || s.ID != "urn:upnp-org:serviceId:"+name {
			t.Fatalf("service %+v", s)
		}
		for _, u := range []string{s.SCPD, s.Control, s.Event} {
			if !strings.HasPrefix(u, "/") {
				t.Fatalf("%s: URL %q is not absolute on the device's host", name, u)
			}
		}
		resp, raw := get(t, h.base+s.SCPD)
		var scpd xmlSCPD
		if err := xml.Unmarshal(raw, &scpd); err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s SCPD: %d %v", name, resp.StatusCode, err)
		}
		vars := map[string]bool{}
		evented := 0
		for _, v := range scpd.Vars {
			if v.Name == "" || v.DataType == "" || (v.SendEvents != "yes" && v.SendEvents != "no") {
				t.Errorf("%s: state variable %+v", name, v)
			}
			if v.SendEvents == "yes" {
				evented++
			}
			vars[v.Name] = true
		}
		if evented == 0 {
			t.Errorf("%s: no evented variable", name)
		}
		have := map[string]bool{}
		for _, a := range scpd.Actions {
			have[a.Name] = true
			for _, arg := range a.Args {
				if !vars[arg.Related] || (arg.Direction != "in" && arg.Direction != "out") {
					t.Errorf("%s.%s: argument %+v has no state variable", name, a.Name, arg)
				}
			}
		}
		for _, a := range actions {
			if !have[a] {
				t.Errorf("%s: action %s is not in the SCPD", name, a)
			}
		}
		// Every action the SCPD offers answers: none is advertised and then refused as unknown.
		for a := range have {
			_, err := h.call(name, a, "InstanceID", "0")
			if f, ok := err.(*soapFault); ok && f.Code == 401 {
				t.Errorf("%s.%s is in the SCPD and not implemented", name, a)
			}
		}
	}
}

func TestSOAPRefusals(t *testing.T) {
	h := newHarness(t)
	_, err := h.call("AVTransport", "Record", "InstanceID", "0")
	wantFault(t, err, 401)
	_, err = h.call("AVTransport", "GetTransportInfo", "InstanceID", "7")
	wantFault(t, err, 718)
	_, err = h.call("RenderingControl", "GetVolume", "InstanceID", "7", "Channel", "Master")
	wantFault(t, err, 702)

	for name, tc := range map[string]struct {
		method, path, body string
		want               int
	}{
		"a GET of a control URL": {"GET", "/upnp/control/AVTransport", "", 405},
		"an unknown service":     {"POST", "/upnp/control/Tuner", envelope("Tuner", "X"), 404},
		"not XML":                {"POST", "/upnp/control/AVTransport", "Play", 400},
		"no body":                {"POST", "/upnp/control/AVTransport", "", 400},
		"an envelope cut short":  {"POST", "/upnp/control/AVTransport", envelope("AVTransport", "Play")[:120], 400},
		"too large":              {"POST", "/upnp/control/AVTransport", envelope("AVTransport", "SetAVTransportURI", "InstanceID", "0", "CurrentURI", strings.Repeat("x", maxSOAPBody)), 413},
		"an unknown page":        {"GET", "/etc/passwd", "", 404},
	} {
		req, _ := http.NewRequest(tc.method, h.base+tc.path, strings.NewReader(tc.body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s: HTTP %d, want %d", name, resp.StatusCode, tc.want)
		}
	}
	if h.sink.count() != 0 {
		t.Fatal("a refused request opened a session")
	}
}

// Control points differ in how they write the same request. These are in the style of the stacks they are built on
// (not captures): Cling-like (BubbleUPnP) and a terser one with other prefixes, CRLFs, typed arguments, a
// SOAPACTION without quotes and chunked transfer.
func TestSOAPShapesControlPointsSend(t *testing.T) {
	h := newHarness(t)
	for name, tc := range map[string]struct {
		body   string
		header map[string]string
	}{
		"cling": {
			body: `<?xml version="1.0" encoding="utf-8" standalone="yes"?><s:Envelope s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/" xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfo xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID>0</InstanceID></u:GetTransportInfo></s:Body></s:Envelope>`,
		},
		"other prefixes, CRLF, typed argument": {
			body: "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\r\n<SOAP-ENV:Envelope xmlns:SOAP-ENV=\"http://schemas.xmlsoap.org/soap/envelope/\" SOAP-ENV:encodingStyle=\"http://schemas.xmlsoap.org/soap/encoding/\">\r\n  <SOAP-ENV:Body>\r\n    <m:GetTransportInfo xmlns:m=\"urn:schemas-upnp-org:service:AVTransport:1\">\r\n      <InstanceID xmlns:dt=\"urn:schemas-microsoft-com:datatypes\" dt:dt=\"ui4\">0</InstanceID>\r\n    </m:GetTransportInfo>\r\n  </SOAP-ENV:Body>\r\n</SOAP-ENV:Envelope>\r\n",
			header: map[string]string{
				"SOAPACTION":   "urn:schemas-upnp-org:service:AVTransport:1#GetTransportInfo",
				"Content-Type": "text/xml",
				"User-Agent":   "mconnect",
			},
		},
		"no SOAPACTION, a header element, no declaration": {
			body:   `<Envelope xmlns="http://schemas.xmlsoap.org/soap/envelope/"><Header/><Body><GetTransportInfo xmlns="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID> 0 </InstanceID></GetTransportInfo></Body></Envelope>`,
			header: map[string]string{"SOAPACTION": ""},
		},
		"no InstanceID at all": {
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfo xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/></s:Body></s:Envelope>`,
		},
	} {
		out, err := h.post("AVTransport", "GetTransportInfo", tc.body, tc.header)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if out["CurrentTransportState"] != "NO_MEDIA_PRESENT" || out["CurrentTransportStatus"] != "OK" || out["CurrentSpeed"] != "1" {
			t.Errorf("%s: %v", name, out)
		}
	}
}

func TestSOAPResponseNamesTheActionInTheServicesNamespace(t *testing.T) {
	h := newHarness(t)
	resp, err := http.Post(h.base+"/upnp/control/AVTransport", "text/xml", strings.NewReader(envelope("AVTransport", "GetTransportInfo", "InstanceID", "0")))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	d := xml.NewDecoder(strings.NewReader(string(raw)))
	var order []string
	for {
		tok, err := d.Token()
		if err != nil {
			break
		}
		if e, ok := tok.(xml.StartElement); ok {
			order = append(order, e.Name.Space+" "+e.Name.Local)
		}
	}
	want := []string{
		"http://schemas.xmlsoap.org/soap/envelope/ Envelope", "http://schemas.xmlsoap.org/soap/envelope/ Body",
		"urn:schemas-upnp-org:service:AVTransport:1 GetTransportInfoResponse",
		" CurrentTransportState", " CurrentTransportStatus", " CurrentSpeed", // in the SCPD's order
	}
	if strings.Join(order, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q", order)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/xml") || !strings.Contains(ct, "utf-8") {
		t.Fatalf("Content-Type %q", ct)
	}
	if _, ok := resp.Header["Ext"]; !ok {
		t.Fatal("no EXT header")
	}
}

func TestConnectionManager(t *testing.T) {
	h := newHarness(t)
	out := h.must("ConnectionManager", "GetProtocolInfo")
	if out["Source"] != "" {
		t.Fatalf("a renderer has no source protocols: %q", out["Source"])
	}
	sink := "," + out["Sink"] + ","
	for _, want := range []string{
		"http-get:*:audio/flac:*", "http-get:*:audio/x-flac:*", "http-get:*:audio/wav:*", "http-get:*:audio/x-wav:*",
		"http-get:*:audio/mpeg:*", "http-get:*:audio/mp4:*", "http-get:*:audio/x-m4a:*", "http-get:*:audio/aac:*",
		"http-get:*:audio/ogg:*", "http-get:*:audio/x-aiff:*",
		"http-get:*:audio/L16;rate=44100;channels=2:*", "http-get:*:audio/L16;rate=48000;channels=1:*",
		"http-get:*:audio/L24;rate=96000;channels=2:*", "http-get:*:audio/L24;rate=192000;channels=2:*",
	} {
		if !strings.Contains(sink, ","+want+",") {
			t.Errorf("the sink list lacks %s", want)
		}
	}
	for _, p := range strings.Split(out["Sink"], ",") {
		if f := strings.Split(p, ":"); len(f) != 4 || f[0] != "http-get" {
			t.Errorf("not a protocolInfo: %q", p)
		}
	}
	if got := h.must("ConnectionManager", "GetCurrentConnectionIDs")["ConnectionIDs"]; got != "0" {
		t.Fatalf("ConnectionIDs %q", got)
	}
	info := h.must("ConnectionManager", "GetCurrentConnectionInfo", "ConnectionID", "0")
	if info["RcsID"] != "0" || info["AVTransportID"] != "0" || info["Direction"] != "Input" || info["Status"] != "OK" || info["PeerConnectionID"] != "-1" {
		t.Fatalf("%v", info)
	}
	_, err := h.call("ConnectionManager", "GetCurrentConnectionInfo", "ConnectionID", "4")
	wantFault(t, err, 706)
}

func TestVolumeIsReportedBackAndPassedToTheSession(t *testing.T) {
	h := newHarness(t)
	rc := func(action string, args ...string) map[string]string {
		t.Helper()
		return h.must("RenderingControl", action, append([]string{"InstanceID", "0", "Channel", "Master"}, args...)...)
	}
	if v := rc("GetVolume")["CurrentVolume"]; v != "100" {
		t.Fatalf("volume before anyone set it: %q", v)
	}
	if m := rc("GetMute")["CurrentMute"]; m != "0" {
		t.Fatalf("mute %q", m)
	}
	rc("SetVolume", "DesiredVolume", "40")
	if v := rc("GetVolume")["CurrentVolume"]; v != "40" {
		t.Fatalf("volume %q", v)
	}

	// The session a later Play opens starts at the level the control point last asked for.
	h.sink.budget = 0
	url := h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 800))
	h.avt("SetAVTransportURI", "CurrentURI", url, "CurrentURIMetaData", "")
	h.avt("Play", "Speed", "1")
	h.waitState("PLAYING")
	s := h.sink.last()
	if v, ok := s.lastVolume(); !ok || v != 0.4 {
		t.Fatalf("the session opened at %v (%v)", v, ok)
	}
	rc("SetVolume", "DesiredVolume", "25")
	if v, _ := s.lastVolume(); v != 0.25 {
		t.Fatalf("session level %v", v)
	}
	rc("SetMute", "DesiredMute", "1")
	if v, _ := s.lastVolume(); v != 0 {
		t.Fatalf("muted, session level %v", v)
	}
	if m := rc("GetMute")["CurrentMute"]; m != "1" {
		t.Fatalf("mute %q", m)
	}
	rc("SetVolume", "DesiredVolume", "60") // while muted: remembered, not heard
	if v, _ := s.lastVolume(); v != 0 {
		t.Fatalf("a volume change while muted reached the session: %v", v)
	}
	rc("SetMute", "DesiredMute", "false")
	if v, _ := s.lastVolume(); v != 0.6 {
		t.Fatalf("unmuted, session level %v", v)
	}
	// No request can ask for more than unity.
	for _, v := range []string{"101", "-1", "loud", ""} {
		_, err := h.call("RenderingControl", "SetVolume", "InstanceID", "0", "Channel", "Master", "DesiredVolume", v)
		if err == nil {
			t.Fatalf("SetVolume(%q) was accepted", v)
		}
	}
	if v, _ := s.lastVolume(); v != 0.6 {
		t.Fatalf("a refused volume reached the session: %v", v)
	}
	_, err := h.call("RenderingControl", "SetVolume", "InstanceID", "0", "Channel", "LF", "DesiredVolume", "10")
	wantFault(t, err, 402)
	if got := h.must("RenderingControl", "ListPresets", "InstanceID", "0")["CurrentPresetNameList"]; got != "FactoryDefaults" {
		t.Fatalf("presets %q", got)
	}
	h.must("RenderingControl", "SelectPreset", "InstanceID", "0", "PresetName", "FactoryDefaults")
	if v := rc("GetVolume")["CurrentVolume"]; v != "60" {
		t.Fatalf("selecting the preset changed the volume to %q", v)
	}
	_, err = h.call("RenderingControl", "SelectPreset", "InstanceID", "0", "PresetName", "Loud")
	wantFault(t, err, 701)
}
