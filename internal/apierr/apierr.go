// Package apierr reads the gateway's error answers, {"error": "..."} with a 4xx or 5xx status, for its HTTP
// clients (the CLI and the MCP server).
package apierr

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Error is a non-2xx answer from the gateway: its status and the reason it gave.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

// maxText is how much of a body that is not the gateway's JSON is kept as the message.
const maxText = 500

// Parse reads an error answer: the "error" field of the gateway's JSON, else the body's text (cut at maxText bytes),
// else the status itself.
func Parse(status int, body []byte) *Error {
	var e struct {
		Error string `json:"error"`
	}
	msg := strings.TrimSpace(string(body))
	switch {
	case json.Unmarshal(body, &e) == nil && e.Error != "":
		msg = e.Error
	case msg == "":
		msg = fmt.Sprintf("HTTP %d %s", status, http.StatusText(status))
	case len(msg) > maxText:
		msg = msg[:maxText] + "…"
	}
	return &Error{Status: status, Message: msg}
}

// Read reads resp's body (at most 1 MB) as an error answer.
func Read(resp *http.Response) *Error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return Parse(resp.StatusCode, b)
}
