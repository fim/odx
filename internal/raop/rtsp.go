package raop

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	maxHeaders = 64
	maxArtBody = 8 << 20  // artwork arrives as a request body: SET_PARAMETER with an image/* type
	maxBody    = 64 << 10 // every other body (SDP, parameters, DMAP text) is a few kilobytes at most
)

// request is one RTSP request from a sender.
type request struct {
	method, uri string
	header      map[string]string // keys in lower case
	body        []byte
}

func (r *request) get(name string) string { return r.header[strings.ToLower(name)] }

var errRequest = errors.New("rtsp: malformed request")

// readLine reads one line of at most the reader's buffer.
func readLine(br *bufio.Reader) (string, error) {
	line, err := br.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			return "", fmt.Errorf("%w: line too long", errRequest)
		}
		return "", err
	}
	return strings.TrimRight(string(line), "\r\n"), nil
}

// readRequest reads one request and its body. io.EOF only when the connection ended between requests.
func readRequest(br *bufio.Reader) (*request, error) {
	r, n, err := readHead(br)
	if err != nil {
		return nil, err
	}
	if r.body, err = readBody(br, n); err != nil {
		return nil, err
	}
	return r, nil
}

// bodyLimit is the longest body r may have.
func bodyLimit(r *request) int {
	if ct := strings.ToLower(strings.TrimSpace(r.get("Content-Type"))); r.method == "SET_PARAMETER" && strings.HasPrefix(ct, "image/") {
		return maxArtBody
	}
	return maxBody
}

// readBody reads a body of n bytes, taking memory as the bytes arrive: the length is only what the sender claims.
func readBody(br *bufio.Reader, n int) ([]byte, error) {
	if n == 0 {
		return nil, nil
	}
	var b bytes.Buffer
	b.Grow(min(n, 16<<10))
	if _, err := io.CopyN(&b, br, int64(n)); err != nil {
		return nil, unexpected(err)
	}
	return b.Bytes(), nil
}

// readHead reads one request up to its body and returns the body's length, which is within bodyLimit. io.EOF only
// when the connection ended between requests.
func readHead(br *bufio.Reader) (*request, int, error) {
	r, err := readHeaders(br)
	if err != nil {
		return nil, 0, err
	}
	cl := r.get("Content-Length")
	if cl == "" {
		return r, 0, nil
	}
	n, err := strconv.Atoi(cl)
	if err != nil || n < 0 || n > bodyLimit(r) {
		return nil, 0, fmt.Errorf("%w: Content-Length %.20q", errRequest, cl)
	}
	return r, n, nil
}

func readHeaders(br *bufio.Reader) (*request, error) {
	line, err := readLine(br)
	if err != nil {
		return nil, err
	}
	parts := strings.Fields(line)
	if len(parts) != 3 || !strings.HasPrefix(parts[2], "RTSP/") && !strings.HasPrefix(parts[2], "HTTP/") {
		return nil, fmt.Errorf("%w: request line %.60q", errRequest, line)
	}
	r := &request{method: parts[0], uri: parts[1], header: map[string]string{}}
	for lines := 0; ; lines++ {
		line, err := readLine(br)
		if err != nil {
			return nil, unexpected(err)
		}
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok || lines >= maxHeaders {
			return nil, fmt.Errorf("%w: header %.60q", errRequest, line)
		}
		r.header[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return r, nil
}

func unexpected(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// response is our answer; headers go out in the order set.
type response struct {
	code   int
	header [][2]string
	body   []byte
}

func (r *response) set(name, value string) { r.header = append(r.header, [2]string{name, value}) }

var reasons = map[int]string{
	200: "OK", 400: "Bad Request", 404: "Not Found", 415: "Unsupported Media Type", 453: "Not Enough Bandwidth",
	455: "Method Not Valid In This State", 461: "Unsupported Transport", 500: "Internal Server Error", 501: "Not Implemented",
}

func (r *response) write(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "RTSP/1.0 %d %s\r\n", r.code, reasons[r.code])
	for _, h := range r.header {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	if len(r.body) > 0 {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(r.body))
	}
	b.WriteString("\r\n")
	b.Write(r.body)
	_, err := io.WriteString(w, b.String())
	return err
}

// param reads one "name=value" from a ;-separated header such as Transport or RTP-Info.
func param(header, name string) (string, bool) {
	for _, f := range strings.Split(header, ";") {
		if k, v, ok := strings.Cut(strings.TrimSpace(f), "="); ok && strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}
