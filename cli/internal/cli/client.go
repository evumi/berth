package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

// stdin is a variable so tests can feed interactive commands.
var stdin io.Reader = os.Stdin

// client is one command's connection to one panel.
type client struct {
	panel string
	s     store
	h     *http.Client // bounded API calls
	sh    *http.Client // streams and sockets: no overall timeout
	out   io.Writer
	err   io.Writer
	in    io.Reader
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// streamTransport bounds connecting and the response headers but not the body, which a
// followed log or deployment keeps open.
func streamTransport() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: t, CheckRedirect: noRedirect}
}

// apiURL validates a caller-supplied relative path and joins it to the panel's /api/v1.
func apiURL(panel, path string, q url.Values) (string, error) {
	u, err := url.Parse(path)
	if err != nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || u.IsAbs() || u.Host != "" || u.Fragment != "" || strings.ContainsAny(u.Path, "\\\r\n") {
		return "", errors.New("API path must be relative, for example /me")
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == ".." || part == "." {
			return "", errors.New("API path cannot contain dot segments")
		}
	}
	if len(q) > 0 {
		merged := u.Query()
		for k, vs := range q {
			for _, v := range vs {
				if v != "" {
					merged.Add(k, v)
				}
			}
		}
		u.RawQuery = merged.Encode()
	}
	return panel + "/api/v1" + u.String(), nil
}

// do sends an authorized request and returns a 2xx response; anything else becomes an error
// that shows only the panel's JSON error envelope.
func (c *client) do(ctx context.Context, h *http.Client, method, path string, q url.Values, body []byte, accept string) (*http.Response, error) {
	target, err := apiURL(c.panel, path, q)
	if err != nil {
		return nil, err
	}
	token, err := accessToken(ctx, c.s, c.panel, c.h)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "berth-cli")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := h.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errUnreachable
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return res, nil
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	return nil, apiError(res, b, token)
}

var errUnreachable = errors.New("API request failed; check the panel connection")

// retryable reports whether reopening a stream may succeed later: the panel was unreachable,
// overloaded or restarting. Authorization and validation failures are final.
func retryable(err error) bool {
	var s *apiStatusError
	if errors.As(err, &s) {
		return s.Status >= 500 || s.Status == http.StatusTooManyRequests
	}
	return errors.Is(err, errUnreachable)
}

// apiStatusError is a non-2xx answer; Status lets callers tell retryable failures apart.
type apiStatusError struct {
	Status int
	msg    string
}

func (e *apiStatusError) Error() string { return e.msg }

func apiError(res *http.Response, b []byte, token string) error {
	// Only the panel's JSON error envelope is safe to display. Proxy pages and
	// unknown response formats must not become terminal output.
	if detail := panelError(res.Header.Get("Content-Type"), b); detail != "" {
		detail = strings.ReplaceAll(detail, token, "[redacted]")
		return &apiStatusError{res.StatusCode, fmt.Sprintf("API returned HTTP %d: %s", res.StatusCode, detail)}
	}
	switch res.StatusCode {
	case 401:
		return &apiStatusError{401, "API returned 401; run berth logout then berth login to renew authorization"}
	case 403:
		return &apiStatusError{403, "API returned 403; check granted organizations, scopes and role"}
	}
	return &apiStatusError{res.StatusCode, fmt.Sprintf("API returned HTTP %d", res.StatusCode)}
}

// call performs a bounded JSON request and returns the raw body (possibly empty).
func (c *client) call(ctx context.Context, method, path string, q url.Values, body []byte) ([]byte, error) {
	res, err := c.do(ctx, c.h, method, path, q, body, "application/json")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
	if err != nil {
		return nil, errors.New("could not read API response")
	}
	if len(b) > 8<<20 {
		return nil, errors.New("API response exceeds 8 MiB")
	}
	if len(b) > 0 && !json.Valid(b) {
		return nil, errors.New("API did not return JSON")
	}
	return b, nil
}

// callJSON performs a request and decodes the answer into v.
func (c *client) callJSON(ctx context.Context, method, path string, q url.Values, body []byte, v any) error {
	b, err := c.call(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return errors.New("API returned an unexpected JSON shape")
	}
	return nil
}

// print performs a request and prints the indented JSON answer.
func (c *client) print(ctx context.Context, method, path string, q url.Values, body []byte) error {
	b, err := c.call(ctx, method, path, q, body)
	if err != nil || len(b) == 0 {
		return err
	}
	return printJSON(c.out, b)
}

func printJSON(w io.Writer, b []byte) error {
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, b, "", "  "); err != nil {
		return errors.New("API did not return JSON")
	}
	_, err := fmt.Fprintln(w, pretty.String())
	return err
}

func request(ctx context.Context, s store, panel string, h *http.Client, method, path string, body []byte, out io.Writer) error {
	c := &client{panel: panel, s: s, h: h, sh: h, out: out, err: io.Discard}
	return c.print(ctx, method, path, nil, body)
}

func panelError(contentType string, body []byte) string {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "application/json" {
		return ""
	}
	var envelope struct {
		Error struct {
			Code          string `json:"code"`
			Message       string `json:"message"`
			Field         string `json:"field"`
			RequiredScope string `json:"required_scope"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	e := envelope.Error
	switch e.Code {
	case "not_found", "conflict", "invalid", "forbidden", "unauthorized", "quota_exceeded", "internal", "rate_limited", "unavailable", "not_implemented", "too_large", "durability_unknown",
		"query_timeout", "database_permission", "database_busy", "write_outcome_unknown", "read_only":
	default:
		return ""
	}
	if e.Message == "" {
		return ""
	}
	detail := e.Code + ": " + e.Message
	if e.Field != "" {
		detail += " (field: " + e.Field + ")"
	}
	if e.RequiredScope != "" {
		detail += "; sign in again and grant scope " + e.RequiredScope
	}
	// Quote control characters so an error cannot inject terminal escape sequences.
	return fmt.Sprintf("%q", detail)
}

// sseEvent is one server-sent event.
type sseEvent struct {
	name string
	data []byte
}

// errStop ends readSSE without an error.
var errStop = errors.New("stop")

// readSSE calls fn for each event until the stream ends (io.EOF), fn returns errStop
// (nil) or another error.
func readSSE(r io.Reader, fn func(sseEvent) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var name string
	var data bytes.Buffer
	for {
		line, err := readLine(br, 4<<20)
		if err != nil {
			return err
		}
		switch {
		case line == "":
			if data.Len() > 0 {
				err := fn(sseEvent{name: name, data: bytes.Clone(data.Bytes())})
				if errors.Is(err, errStop) {
					return nil
				}
				if err != nil {
					return err
				}
			}
			name = ""
			data.Reset()
		case strings.HasPrefix(line, ":"):
		default:
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				name = value
			case "data":
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(value)
			}
		}
	}
}

func readLine(br *bufio.Reader, limit int) (string, error) {
	var b []byte
	for {
		chunk, err := br.ReadSlice('\n')
		b = append(b, chunk...)
		if len(b) > limit {
			return "", errors.New("stream line exceeds limit")
		}
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) && len(b) > 0 {
				break
			}
			return "", err
		}
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}

// cleanText makes remote text (logs, SQL cells) safe for a terminal: color (SGR) escape
// sequences stay, every other escape or control character is dropped, so a log line cannot
// retitle the window, rewrite the screen or plant clipboard contents.
func cleanText(s string) string {
	s = strings.ToValidUTF8(s, "�")
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == 0x1b:
			n := escapeLen(s[i:])
			if sgr(s[i : i+n]) {
				b.WriteString(s[i : i+n])
			}
			i += n
			continue
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// escapeLen is the length of the escape sequence at the start of s (which begins with ESC).
func escapeLen(s string) int {
	if len(s) < 2 {
		return len(s)
	}
	switch s[1] {
	case '[': // CSI: parameters and intermediates, then a final byte 0x40–0x7e
		for j := 2; j < len(s); j++ {
			if s[j] >= 0x40 && s[j] <= 0x7e {
				return j + 1
			}
		}
		return len(s)
	case ']', 'P', '^', '_', 'X': // strings end with BEL or ESC \
		for j := 2; j < len(s); j++ {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
		}
		return len(s)
	}
	return 2
}

func sgr(seq string) bool {
	if len(seq) < 3 || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return false
	}
	for _, c := range seq[2 : len(seq)-1] {
		if (c < '0' || c > '9') && c != ';' {
			return false
		}
	}
	return true
}
