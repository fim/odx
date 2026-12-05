// Package status reads the unit's DeqxStatus service (ws :4320): identity, audio settings and board health.
// Only getters are used; the service's setters (factory reset, persistent-data erase) are never called.
package status

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/fim/odx/internal/jrpc"
)

// Screensaver is the front-panel screensaver configuration.
type Screensaver struct {
	Type          string `json:"type"`
	DelaySeconds  int    `json:"delaySeconds"`
	BrightnessPct int    `json:"brightnessPct"`
}

// Status is a snapshot of the unit's status service.
type Status struct {
	Model         string             `json:"model"`
	OSRevision    string             `json:"osRevision"`
	FWRevision    string             `json:"fwRevision"`
	IP            string             `json:"ip"`
	SampleRateKHz int                `json:"sampleRateKHz"`
	DACFilter     string             `json:"dacFilter"`
	CloudEnv      string             `json:"cloudEnv"`
	SourceNames   map[string]string  `json:"sourceNames"`
	SourceGains   map[string]float64 `json:"sourceGains"`
	DigitalBoard  map[string]float64 `json:"digitalBoard"`
	AnalogueBoard map[string]float64 `json:"analogueBoard"`
	FanRPM        float64            `json:"fanRpm"`
	MeasuringRoom bool               `json:"measuringRoom"`
	DiskUsedPct   int                `json:"diskUsedPct"`
	Screensaver   Screensaver        `json:"screensaver"`
	// Errors lists getters that failed; the corresponding fields are zero. One missing getter (e.g. on other
	// firmware) must not hide everything else.
	Errors []string `json:"errors,omitempty"`
}

// Unwrap strips the ",<stdout>," envelope DeqxStatus puts around shell-command results.
func Unwrap(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, ",") && strings.HasSuffix(s, ",") && len(s) >= 2 {
		s = s[1 : len(s)-1]
	}
	return strings.TrimSpace(s)
}

var dfUse = regexp.MustCompile(`(\d+)%\s+/\s*$`)

// Fetch connects to the status service at url, reads every getter and disconnects.
func Fetch(ctx context.Context, url string) (*Status, error) {
	c, err := jrpc.Dial(ctx, url, nil)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	get := func(method string) (string, error) {
		raw, err := c.Call(ctx, "DeqxStatus."+method)
		if err != nil {
			return "", err
		}
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return Unwrap(string(raw)), nil // non-string results (the voltage readers) arrive as JSON objects
		}
		return Unwrap(s), nil
	}
	var errs []string
	str := func(method string) string {
		s, err := get(method)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", method, err))
		}
		return s
	}

	s := &Status{
		Model:      str("getModelNumber"),
		OSRevision: str("getOSRevision"),
		FWRevision: str("getFWRevision"),
		IP:         str("readIPAddress"),
		DACFilter:  str("getOutputFilter"),
		CloudEnv:   str("getCloudServerEnv"),
	}
	s.SampleRateKHz, _ = strconv.Atoi(str("getOutputSampleRate"))
	s.MeasuringRoom = str("getMeasuringRoom") == "1"
	s.Screensaver.Type = str("getScreensaverType")
	s.Screensaver.DelaySeconds, _ = strconv.Atoi(str("getScreensaverDelay"))
	s.Screensaver.BrightnessPct, _ = strconv.Atoi(str("getScreensaverBrightness"))
	_ = json.Unmarshal([]byte(str("getSourceButtonNames")), &s.SourceNames)

	s.SourceGains = map[string]float64{}
	for _, line := range strings.Split(str("getSourceGains"), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				s.SourceGains[k] = f
			}
		}
	}
	s.DigitalBoard = numbers(str("readDigiBoardVoltage"))
	s.AnalogueBoard = numbers(str("readAnaBoardVoltage"))
	s.FanRPM = s.DigitalBoard["FANTACH"]
	delete(s.DigitalBoard, "FANTACH")
	if m := dfUse.FindStringSubmatch(str("getFreeSpace")); m != nil {
		s.DiskUsedPct, _ = strconv.Atoi(m[1])
	}
	s.Errors = errs
	return s, nil
}

// numbers keeps the numeric fields of a voltage reading such as {"stdErr":false,"SV5D":5.07,…}.
func numbers(doc string) map[string]float64 {
	var m map[string]any
	out := map[string]float64{}
	if json.Unmarshal([]byte(doc), &m) != nil {
		return out
	}
	for k, v := range m {
		if f, ok := v.(float64); ok {
			out[k] = f
		}
	}
	return out
}
