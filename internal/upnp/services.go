package upnp

import (
	"fmt"
	"strings"
)

// The service descriptions (SCPD) are generated from these tables, and the control handler answers from the same
// tables, so what is advertised and what is answered cannot drift apart. They follow the UPnP Forum's
// AVTransport:1, RenderingControl:1 and ConnectionManager:1 service templates.

const (
	deviceType = "urn:schemas-upnp-org:device:MediaRenderer:1"
	serviceURN = "urn:schemas-upnp-org:service:"
)

// arg is one argument of an action and the state variable it is typed by.
type arg struct{ name, related string }

type action struct {
	name    string
	in, out []arg
}

type stateVar struct {
	name, dataType string
	evented        bool
	allowed        []string
	min, max       string // an allowedValueRange when max is set
	def            string
}

// serviceDef is one service's description.
type serviceDef struct {
	name    string // "AVTransport"
	actions []action
	vars    []stateVar
}

func (s *serviceDef) urn() string { return serviceURN + s.name + ":1" }

func (s *serviceDef) action(name string) *action {
	for i := range s.actions {
		if s.actions[i].name == name {
			return &s.actions[i]
		}
	}
	return nil
}

var instance = arg{"InstanceID", "A_ARG_TYPE_InstanceID"}

var avTransportDef = serviceDef{
	name: "AVTransport",
	actions: []action{
		{"SetAVTransportURI", []arg{instance, {"CurrentURI", "AVTransportURI"}, {"CurrentURIMetaData", "AVTransportURIMetaData"}}, nil},
		{"SetNextAVTransportURI", []arg{instance, {"NextURI", "NextAVTransportURI"}, {"NextURIMetaData", "NextAVTransportURIMetaData"}}, nil},
		{"GetMediaInfo", []arg{instance}, []arg{{"NrTracks", "NumberOfTracks"}, {"MediaDuration", "CurrentMediaDuration"}, {"CurrentURI", "AVTransportURI"},
			{"CurrentURIMetaData", "AVTransportURIMetaData"}, {"NextURI", "NextAVTransportURI"}, {"NextURIMetaData", "NextAVTransportURIMetaData"},
			{"PlayMedium", "PlaybackStorageMedium"}, {"RecordMedium", "RecordStorageMedium"}, {"WriteStatus", "RecordMediumWriteStatus"}}},
		{"GetTransportInfo", []arg{instance}, []arg{{"CurrentTransportState", "TransportState"}, {"CurrentTransportStatus", "TransportStatus"}, {"CurrentSpeed", "TransportPlaySpeed"}}},
		{"GetPositionInfo", []arg{instance}, []arg{{"Track", "CurrentTrack"}, {"TrackDuration", "CurrentTrackDuration"}, {"TrackMetaData", "CurrentTrackMetaData"},
			{"TrackURI", "CurrentTrackURI"}, {"RelTime", "RelativeTimePosition"}, {"AbsTime", "AbsoluteTimePosition"},
			{"RelCount", "RelativeCounterPosition"}, {"AbsCount", "AbsoluteCounterPosition"}}},
		{"GetDeviceCapabilities", []arg{instance}, []arg{{"PlayMedia", "PossiblePlaybackStorageMedia"}, {"RecMedia", "PossibleRecordStorageMedia"}, {"RecQualityModes", "PossibleRecordQualityModes"}}},
		{"GetTransportSettings", []arg{instance}, []arg{{"PlayMode", "CurrentPlayMode"}, {"RecQualityMode", "CurrentRecordQualityMode"}}},
		{"Stop", []arg{instance}, nil},
		{"Play", []arg{instance, {"Speed", "TransportPlaySpeed"}}, nil},
		{"Pause", []arg{instance}, nil},
		{"Seek", []arg{instance, {"Unit", "A_ARG_TYPE_SeekMode"}, {"Target", "A_ARG_TYPE_SeekTarget"}}, nil},
		{"Next", []arg{instance}, nil},
		{"Previous", []arg{instance}, nil},
		{"SetPlayMode", []arg{instance, {"NewPlayMode", "CurrentPlayMode"}}, nil},
		{"GetCurrentTransportActions", []arg{instance}, []arg{{"Actions", "CurrentTransportActions"}}},
	},
	vars: []stateVar{
		{name: "TransportState", dataType: "string", allowed: []string{"STOPPED", "PLAYING", "TRANSITIONING", "PAUSED_PLAYBACK", "NO_MEDIA_PRESENT"}},
		{name: "TransportStatus", dataType: "string", allowed: []string{"OK", "ERROR_OCCURRED"}},
		{name: "PlaybackStorageMedium", dataType: "string", allowed: []string{"NONE", "NETWORK"}},
		{name: "RecordStorageMedium", dataType: "string", allowed: []string{"NOT_IMPLEMENTED"}},
		{name: "PossiblePlaybackStorageMedia", dataType: "string"},
		{name: "PossibleRecordStorageMedia", dataType: "string"},
		{name: "CurrentPlayMode", dataType: "string", allowed: []string{"NORMAL"}, def: "NORMAL"},
		{name: "TransportPlaySpeed", dataType: "string", allowed: []string{"1"}},
		{name: "RecordMediumWriteStatus", dataType: "string", allowed: []string{"NOT_IMPLEMENTED"}},
		{name: "CurrentRecordQualityMode", dataType: "string", allowed: []string{"NOT_IMPLEMENTED"}},
		{name: "PossibleRecordQualityModes", dataType: "string"},
		{name: "NumberOfTracks", dataType: "ui4", min: "0", max: "1"},
		{name: "CurrentTrack", dataType: "ui4", min: "0", max: "1"},
		{name: "CurrentTrackDuration", dataType: "string"},
		{name: "CurrentMediaDuration", dataType: "string"},
		{name: "CurrentTrackMetaData", dataType: "string"},
		{name: "CurrentTrackURI", dataType: "string"},
		{name: "AVTransportURI", dataType: "string"},
		{name: "AVTransportURIMetaData", dataType: "string"},
		{name: "NextAVTransportURI", dataType: "string"},
		{name: "NextAVTransportURIMetaData", dataType: "string"},
		{name: "RelativeTimePosition", dataType: "string"},
		{name: "AbsoluteTimePosition", dataType: "string"},
		{name: "RelativeCounterPosition", dataType: "i4"},
		{name: "AbsoluteCounterPosition", dataType: "i4"},
		{name: "CurrentTransportActions", dataType: "string"},
		{name: "LastChange", dataType: "string", evented: true},
		{name: "A_ARG_TYPE_SeekMode", dataType: "string", allowed: []string{"REL_TIME", "ABS_TIME", "TRACK_NR"}},
		{name: "A_ARG_TYPE_SeekTarget", dataType: "string"},
		{name: "A_ARG_TYPE_InstanceID", dataType: "ui4"},
	},
}

var channel = arg{"Channel", "A_ARG_TYPE_Channel"}

var renderingControlDef = serviceDef{
	name: "RenderingControl",
	actions: []action{
		{"ListPresets", []arg{instance}, []arg{{"CurrentPresetNameList", "PresetNameList"}}},
		{"SelectPreset", []arg{instance, {"PresetName", "A_ARG_TYPE_PresetName"}}, nil},
		{"GetMute", []arg{instance, channel}, []arg{{"CurrentMute", "Mute"}}},
		{"SetMute", []arg{instance, channel, {"DesiredMute", "Mute"}}, nil},
		{"GetVolume", []arg{instance, channel}, []arg{{"CurrentVolume", "Volume"}}},
		{"SetVolume", []arg{instance, channel, {"DesiredVolume", "Volume"}}, nil},
	},
	vars: []stateVar{
		{name: "PresetNameList", dataType: "string"},
		{name: "LastChange", dataType: "string", evented: true},
		{name: "Mute", dataType: "boolean"},
		{name: "Volume", dataType: "ui2", min: "0", max: "100"},
		{name: "A_ARG_TYPE_Channel", dataType: "string", allowed: []string{"Master"}},
		{name: "A_ARG_TYPE_InstanceID", dataType: "ui4"},
		{name: "A_ARG_TYPE_PresetName", dataType: "string", allowed: []string{"FactoryDefaults"}},
	},
}

var connectionManagerDef = serviceDef{
	name: "ConnectionManager",
	actions: []action{
		{"GetProtocolInfo", nil, []arg{{"Source", "SourceProtocolInfo"}, {"Sink", "SinkProtocolInfo"}}},
		{"GetCurrentConnectionIDs", nil, []arg{{"ConnectionIDs", "CurrentConnectionIDs"}}},
		{"GetCurrentConnectionInfo", []arg{{"ConnectionID", "A_ARG_TYPE_ConnectionID"}}, []arg{{"RcsID", "A_ARG_TYPE_RcsID"},
			{"AVTransportID", "A_ARG_TYPE_AVTransportID"}, {"ProtocolInfo", "A_ARG_TYPE_ProtocolInfo"},
			{"PeerConnectionManager", "A_ARG_TYPE_ConnectionManager"}, {"PeerConnectionID", "A_ARG_TYPE_ConnectionID"},
			{"Direction", "A_ARG_TYPE_Direction"}, {"Status", "A_ARG_TYPE_ConnectionStatus"}}},
	},
	vars: []stateVar{
		{name: "SourceProtocolInfo", dataType: "string", evented: true},
		{name: "SinkProtocolInfo", dataType: "string", evented: true},
		{name: "CurrentConnectionIDs", dataType: "string", evented: true},
		{name: "A_ARG_TYPE_ConnectionStatus", dataType: "string", allowed: []string{"OK", "ContentFormatMismatch", "InsufficientBandwidth", "UnreliableChannel", "Unknown"}},
		{name: "A_ARG_TYPE_ConnectionManager", dataType: "string"},
		{name: "A_ARG_TYPE_Direction", dataType: "string", allowed: []string{"Input", "Output"}},
		{name: "A_ARG_TYPE_ProtocolInfo", dataType: "string"},
		{name: "A_ARG_TYPE_ConnectionID", dataType: "i4"},
		{name: "A_ARG_TYPE_AVTransportID", dataType: "i4"},
		{name: "A_ARG_TYPE_RcsID", dataType: "i4"},
	},
}

// scpd writes the service's description document.
func (s *serviceDef) scpd() []byte {
	var b strings.Builder
	b.WriteString(xmlDecl + `<scpd xmlns="urn:schemas-upnp-org:service-1-0"><specVersion><major>1</major><minor>0</minor></specVersion><actionList>`)
	for _, a := range s.actions {
		b.WriteString("<action><name>" + a.name + "</name><argumentList>")
		for _, dir := range []struct {
			name string
			args []arg
		}{{"in", a.in}, {"out", a.out}} {
			for _, g := range dir.args {
				fmt.Fprintf(&b, "<argument><name>%s</name><direction>%s</direction><relatedStateVariable>%s</relatedStateVariable></argument>", g.name, dir.name, g.related)
			}
		}
		b.WriteString("</argumentList></action>")
	}
	b.WriteString("</actionList><serviceStateTable>")
	for _, v := range s.vars {
		send := "no"
		if v.evented {
			send = "yes"
		}
		fmt.Fprintf(&b, `<stateVariable sendEvents="%s"><name>%s</name><dataType>%s</dataType>`, send, v.name, v.dataType)
		if v.def != "" {
			b.WriteString("<defaultValue>" + v.def + "</defaultValue>")
		}
		if len(v.allowed) > 0 {
			b.WriteString("<allowedValueList>")
			for _, a := range v.allowed {
				b.WriteString("<allowedValue>" + a + "</allowedValue>")
			}
			b.WriteString("</allowedValueList>")
		}
		if v.max != "" {
			b.WriteString("<allowedValueRange><minimum>" + v.min + "</minimum><maximum>" + v.max + "</maximum><step>1</step></allowedValueRange>")
		}
		b.WriteString("</stateVariable>")
	}
	b.WriteString("</serviceStateTable></scpd>")
	return []byte(b.String())
}

const xmlDecl = `<?xml version="1.0" encoding="utf-8"?>` + "\n"

// The URLs the description gives each service, all absolute paths on the device's own server.
const (
	pathDevice  = "/upnp/device.xml"
	pathSCPD    = "/upnp/scpd/"    // + name + ".xml"
	pathControl = "/upnp/control/" // + name
	pathEvent   = "/upnp/event/"   // + name
)

// deviceDescription writes the root device's description: a MediaRenderer with its three services.
func deviceDescription(friendlyName, udn string, services []*serviceDef) []byte {
	var b strings.Builder
	b.WriteString(xmlDecl + `<root xmlns="urn:schemas-upnp-org:device-1-0" xmlns:dlna="urn:schemas-dlna-org:device-1-0"><specVersion><major>1</major><minor>0</minor></specVersion><device>`)
	b.WriteString("<deviceType>" + deviceType + "</deviceType>")
	b.WriteString("<friendlyName>" + xmlText(friendlyName) + "</friendlyName>")
	b.WriteString("<manufacturer>odx</manufacturer><modelDescription>odx as a network player</modelDescription>")
	b.WriteString("<modelName>odx streamer</modelName><modelNumber>1</modelNumber>")
	b.WriteString("<UDN>" + xmlText(udn) + "</UDN><dlna:X_DLNADOC>DMR-1.50</dlna:X_DLNADOC><serviceList>")
	for _, s := range services {
		fmt.Fprintf(&b, "<service><serviceType>%s</serviceType><serviceId>urn:upnp-org:serviceId:%s</serviceId><SCPDURL>%s%s.xml</SCPDURL><controlURL>%s%s</controlURL><eventSubURL>%s%s</eventSubURL></service>",
			s.urn(), s.name, pathSCPD, s.name, pathControl, s.name, pathEvent, s.name)
	}
	b.WriteString("</serviceList></device></root>")
	return []byte(b.String())
}

// xmlText escapes s as element text. Quotes are left alone: a LastChange document is escaped as a whole into its
// property, and control points expect to read it back with plain quotes around its attributes.
var xmlTextEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func xmlText(s string) string { return xmlTextEscaper.Replace(sanitize(s)) }

// xmlAttr escapes s as a double-quoted attribute value.
var xmlAttrEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "\n", "&#10;", "\r", "&#13;", "\t", "&#9;")

func xmlAttr(s string) string { return xmlAttrEscaper.Replace(sanitize(s)) }

// sanitize drops the characters XML 1.0 cannot carry (control characters, invalid UTF-8): a control point's
// metadata is echoed back to every other control point, and one bad byte would make the whole document unreadable.
func sanitize(s string) string {
	clean := true
	for _, r := range s {
		if !xmlChar(r) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	return strings.Map(func(r rune) rune {
		if !xmlChar(r) {
			return -1
		}
		return r
	}, s)
}

func xmlChar(r rune) bool {
	return r == '\t' || r == '\n' || r == '\r' || (r >= 0x20 && r <= 0xD7FF) || (r >= 0xE000 && r <= 0xFFFD && r != 0xFFFD) || r >= 0x10000
}
