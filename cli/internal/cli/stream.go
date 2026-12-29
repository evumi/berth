package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/cli/catalog"
)

const httpMaxRetries = 3

var httpRetryBase = 150 * time.Millisecond

func isIdempotentMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodPut || method == http.MethodDelete
}

func isRetryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

func retryDelay(attempt int, retryAfter string) time.Duration {
	if retryAfter != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs > 0 {
			return min(time.Duration(secs)*time.Second, 5*time.Second)
		}
	}
	base := httpRetryBase << min(attempt, 4)
	if base > 3*time.Second {
		base = 3 * time.Second
	}
	// Apply +/- 25% jitter to spread retries.
	jitter := time.Duration(rand.Int64N(int64(max(base/2, time.Nanosecond)))) - base/4
	return max(base+jitter, time.Millisecond)
}

// send performs one authenticated API request and returns the response. The caller owns the
// body. Errors from the panel become the same safe messages as request's.
// Idempotent GET/PUT/DELETE requests with replayable bodies retry boundedly on 429/502/503/504
// and connection failures. A DELETE that finds nothing on such a retry succeeded: an earlier
// attempt went through and only its answer was lost.
func send(ctx context.Context, s store, panel string, h *http.Client, method, path string, body io.Reader, size int64, contentType string, accept string) (*http.Response, string, error) {
	if err := checkPath(path); err != nil {
		return nil, "", err
	}
	token, err := accessToken(ctx, s, panel, h)
	if err != nil {
		return nil, "", err
	}

	// Every attempt reads its own section: the transport closes a request body, and may still
	// be reading it when an early answer arrives.
	at, replayable := body.(io.ReaderAt)
	replayable = replayable && size >= 0
	section := func() (io.ReadCloser, error) { return io.NopCloser(io.NewSectionReader(at, 0, size)), nil }
	canRetry := isIdempotentMethod(method) && accept != "text/event-stream" && (body == nil || replayable)
	maxAttempts := 1
	if canRetry {
		maxAttempts = 1 + httpMaxRetries
	}

	var lastErr error  // the panel's latest answer
	maybeDone := false // an earlier attempt may have reached the panel
	for attempt := range maxAttempts {
		reqBody := body
		if replayable {
			reqBody = http.NoBody
			if size > 0 {
				reqBody, _ = section()
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, panel+"/api/v1"+path, reqBody)
		if err != nil {
			return nil, "", err
		}
		if size >= 0 {
			req.ContentLength = size
		}
		if replayable && size > 0 {
			req.GetBody = section
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", accept)
		req.Header.Set("User-Agent", "berth-cli")
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		res, err := h.Do(req)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, "", err
			}
			if attempt+1 < maxAttempts {
				maybeDone = true
				if sleepCtx(ctx, retryDelay(attempt, "")) != nil {
					return nil, "", ctx.Err()
				}
				continue
			}
			if lastErr != nil {
				return nil, "", lastErr
			}
			return nil, "", errors.New("API request failed; check the panel connection")
		}
		if res.StatusCode == http.StatusUnauthorized {
			invalidateTokenCache(s, panel)
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
			res.Body.Close()
			if method == http.MethodDelete && maybeDone && res.StatusCode == http.StatusNotFound {
				res.StatusCode, res.Status, res.Body = http.StatusNoContent, "204 No Content", http.NoBody
				return res, token, nil
			}
			lastErr = apiError(res, b, token)
			if attempt+1 < maxAttempts && isRetryableStatus(res.StatusCode) {
				maybeDone = maybeDone || res.StatusCode != http.StatusTooManyRequests
				if sleepCtx(ctx, retryDelay(attempt, res.Header.Get("Retry-After"))) != nil {
					return nil, "", ctx.Err()
				}
				continue
			}
			return nil, "", lastErr
		}
		return res, token, nil
	}
	return nil, "", errors.New("API request failed; check the panel connection")
}

func checkPath(path string) error {
	u, err := parseRelative(path)
	if err != nil {
		return err
	}
	for part := range strings.SplitSeq(u.Path, "/") {
		if part == ".." || part == "." {
			return errors.New("API path cannot contain dot segments")
		}
	}
	return nil
}

// Retain only the fields needed for recovery. The original panel message
// must still pass through the normal terminal sanitization and redaction.
type panelResponseError struct {
	error
	status           int
	requiredScope    string
	liveDeploymentID string
}

// statusError is an answer without the panel's error envelope, such as a proxy page.
type statusError struct {
	error
	status int
}

// responseStatus is the HTTP status behind an error of send, or 0.
func responseStatus(err error) int {
	if e, ok := errors.AsType[*panelResponseError](err); ok {
		return e.status
	}
	if e, ok := errors.AsType[*statusError](err); ok {
		return e.status
	}
	return 0
}

func apiError(res *http.Response, b []byte, token string) error {
	// Only the panel's JSON error envelope is safe to display. Proxy pages and unknown
	// response formats must not become terminal output.
	if e, ok := catalog.ParsePanelError(res.Header.Get("Content-Type"), b); ok {
		// On a 403 the CLI's own hint replaces the generic "sign in again" one. Only a 403's
		// required_scope is a Berth OAuth scope a token lacked; the panel also sets it on a 409
		// for the analytics connection's own authorization (sites:write), where berth login
		// cannot help, so other statuses keep the generic text.
		hint := ""
		requiredScope := e.RequiredScope
		if res.StatusCode == 403 && scopeToken.MatchString(e.RequiredScope) {
			hint = scopeHint(e.RequiredScope)
			e.RequiredScope = ""
		}
		if e.Code == "version_conflict" {
			hint = "; check for pending deployments before retrying"
			if e.LiveDeploymentID != "" {
				id := strings.ReplaceAll(e.LiveDeploymentID, token, "[redacted]")
				hint = "; inspect the live snapshot with berth static files --deployment " + id +
					", then retry with --base-deployment-id " + id + " or use --force to replace it"
			}
		}
		detail := strings.ReplaceAll(catalog.FormatPanelError(e), token, "[redacted]")
		if ra := res.Header.Get("Retry-After"); ra != "" && res.StatusCode == 429 {
			detail += fmt.Sprintf(" (retry after %ss)", ra)
		}
		return &panelResponseError{
			error:  fmt.Errorf("API returned HTTP %d: %s%s", res.StatusCode, detail, hint),
			status: res.StatusCode, requiredScope: requiredScope, liveDeploymentID: e.LiveDeploymentID,
		}
	}
	err := fmt.Errorf("API returned HTTP %d", res.StatusCode)
	switch res.StatusCode {
	case 401:
		err = errors.New("API returned 401; run berth logout then berth login to renew authorization")
	case 403:
		err = errors.New("API returned 403; check granted organizations, scopes and role")
	}
	return &statusError{error: err, status: res.StatusCode}
}

// scopeHint is the CLI's way to get a missing scope: a new login asking for it, ticked on the
// sign-in page (the one-click review never grants extras on its own). "" when none is named.
func scopeHint(scope string) string {
	if !scopeToken.MatchString(scope) {
		return ""
	}
	return fmt.Sprintf("; run berth login --scopes %s and tick it on the sign-in page", scope)
}

// text prints a text/plain answer (a build log, a cron run log, a PEM) as it is.
func text(ctx context.Context, s store, panel string, h *http.Client, method, path string, body []byte, out io.Writer) error {
	var r io.Reader
	ct := ""
	if len(body) > 0 {
		r, ct = bytes.NewReader(body), "application/json"
	}
	res, _, err := send(ctx, s, panel, h, method, path, r, int64(len(body)), ct, "text/plain, application/json")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if _, err := io.Copy(out, io.LimitReader(res.Body, 64<<20)); err != nil {
		return errors.New("could not read API response")
	}
	return nil
}

// download writes a storage object to a file or stdout, streaming.
func download(ctx context.Context, s store, panel string, h *http.Client, method, path string, body []byte, output string, out io.Writer) error {
	var r io.Reader
	size, ct := int64(-1), ""
	if len(body) > 0 {
		r, size, ct = bytes.NewReader(body), int64(len(body)), "application/json"
	}
	res, _, err := send(ctx, s, panel, h, method, path, r, size, ct, "*/*")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	w := out
	if output != "" {
		f, err := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}
	if _, err := io.Copy(w, res.Body); err != nil {
		return errors.New("download interrupted")
	}
	return nil
}

// upload sends a file as the raw request body with its size known up front (the panel
// requires Content-Length).
func upload(ctx context.Context, s store, panel string, h *http.Client, path, file, contentType string, out io.Writer) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New("--file must be a regular file")
	}
	if st.Size() > 256<<20 {
		return errors.New("uploads are limited to 256 MiB")
	}
	res, _, err := send(ctx, s, panel, h, "PUT", path, f, st.Size(), contentType, "application/json")
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	fmt.Fprintf(out, "Uploaded %d bytes\n", st.Size())
	return nil
}

// Reconnect policy for a follow that drops: the wait doubles from streamRetryMin to
// streamRetryMax and resets once events arrive again; streamRetryMax attempts in a row give up.
const (
	streamRetryMax      = 30 * time.Second
	streamRetryAttempts = 10
)

// streamRetryMin is a variable so tests do not wait a second per reconnect.
var streamRetryMin = time.Second

// stream follows a server-sent event stream until it ends or ctx is done. Each event is
// printed as one JSON line {"event", "data"}; with plain, log lines and log chunks are
// printed as text. When the connection breaks before the server ended the stream and
// reconnect is set, it dials again with since= the last log line shown (so nothing is lost
// and, with whole-second since on the node, duplicates are dropped), backing off between
// attempts. A stream the server closes cleanly is over.
func stream(ctx context.Context, s store, panel string, h *http.Client, path string, plain, reconnect bool, out io.Writer, errOut io.Writer) error {
	cursor := &streamCursor{}
	wait := streamRetryMin
	failures := 0
	for {
		ended, err := streamOnce(ctx, s, panel, h, cursor.pathWithSince(path), plain, cursor, out)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Only a connection that broke mid-stream is resumed. A stream the server ended
		// cleanly (a restart, an idle cutoff, a bounded tail) is over; a refusal (a 4xx) or a
		// local write error is final.
		var dropped *streamDropped
		if !reconnect || ended || !errors.As(err, &dropped) {
			return err
		}
		if cursor.progressed {
			wait, failures = streamRetryMin, 0
			cursor.progressed = false
		}
		failures++
		if failures > streamRetryAttempts {
			return errors.New("stream dropped repeatedly; reconnect with --since to continue")
		}
		fmt.Fprintf(errOut, "stream dropped; reconnecting in %s (attempt %d of %d)\n", wait, failures, streamRetryAttempts)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		wait = min(wait*2, streamRetryMax)
	}
}

// streamDropped: the connection ended without the server closing the stream.
type streamDropped struct{}

func (*streamDropped) Error() string { return "stream interrupted; reconnect with --since to continue" }

// streamCursor remembers the newest log line shown, to resume from it.
type streamCursor struct {
	lastAt     time.Time
	seen       map[string]bool // lines at lastAt already shown (since is whole-second on the node)
	progressed bool
}

func (c *streamCursor) pathWithSince(path string) string {
	if c.lastAt.IsZero() {
		return path
	}
	u, err := url.Parse(path)
	if err != nil {
		return path
	}
	q := u.Query()
	q.Set("since", c.lastAt.UTC().Format(time.RFC3339Nano))
	q.Del("tail") // history was shown on the first connection
	u.RawQuery = q.Encode()
	return u.String()
}

// note records a log event; it returns false when the line was shown before the drop.
func (c *streamCursor) note(data []byte) bool {
	var v struct {
		InstanceID string    `json:"instance_id"`
		At         time.Time `json:"at"`
		Line       *string   `json:"line"`
	}
	if json.Unmarshal(data, &v) != nil || v.Line == nil || v.At.IsZero() {
		return true
	}
	key := v.At.Format(time.RFC3339Nano) + "\x00" + v.InstanceID + "\x00" + *v.Line
	switch {
	case v.At.After(c.lastAt):
		c.lastAt = v.At
		c.seen = map[string]bool{key: true}
	case v.At.Equal(c.lastAt):
		if c.seen[key] {
			return false
		}
		c.seen[key] = true
	default:
		// Older than the cursor: the node resent the rest of the cursor's second.
		return false
	}
	c.progressed = true
	return true
}

// streamOnce runs one connection. ended is true when the server closed the stream itself.
func streamOnce(ctx context.Context, s store, panel string, h *http.Client, path string, plain bool, cursor *streamCursor, out io.Writer) (ended bool, err error) {
	// A follow has no natural end: drop the client timeout but keep ctx (Ctrl-C).
	sh := *h
	sh.Timeout = 0
	res, _, err := send(ctx, s, panel, &sh, "GET", path, nil, -1, "", "text/event-stream")
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		// A non-stream answer (an older panel, a proxy): show it like any JSON reply.
		b, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
		return true, printJSON(b, out)
	}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	event, data := "", []byte(nil)
	flush := func() error {
		if event == "" && data == nil {
			return nil
		}
		defer func() { event, data = "", nil }()
		if event == "log" && !cursor.note(data) {
			return nil
		}
		if plain {
			return printPlain(event, data, out)
		}
		line, err := json.Marshal(struct {
			Event string          `json:"event"`
			Data  json.RawMessage `json:"data"`
		}{event, normalizeRaw(data)})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(line))
		return err
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if err := flush(); err != nil {
				return false, err
			}
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")...)
		}
	}
	if err := flush(); err != nil {
		return false, err
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return false, &streamDropped{}
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	// The body ended cleanly: the server closed the stream (a terminal deployment status, a
	// bounded tail, a server that shut down politely).
	return true, nil
}

func normalizeRaw(data []byte) json.RawMessage {
	if json.Valid(data) {
		return json.RawMessage(data)
	}
	b, _ := json.Marshal(string(data))
	return b
}

// printPlain renders a log event as "<time> <instance> <line>", a deployment log chunk as
// its text and anything else as "<event> <json>".
func printPlain(event string, data []byte, out io.Writer) error {
	var v struct {
		InstanceID string    `json:"instance_id"`
		At         time.Time `json:"at"`
		Stderr     bool      `json:"stderr"`
		Line       *string   `json:"line"`
		Chunk      *string   `json:"chunk"`
		Status     string    `json:"status"`
		Error      string    `json:"error"`
		Message    string    `json:"message"`
	}
	if json.Unmarshal(data, &v) == nil {
		switch {
		case v.Line != nil:
			mark := " "
			if v.Stderr {
				mark = "!"
			}
			_, err := fmt.Fprintf(out, "%s %s%s %s\n", v.At.Format(time.RFC3339), short(v.InstanceID), mark, sanitize(*v.Line))
			return err
		case v.Chunk != nil:
			_, err := io.WriteString(out, sanitize(*v.Chunk))
			return err
		case event == "status":
			if v.Error != "" {
				_, err := fmt.Fprintf(out, "==> %s: %s\n", v.Status, sanitize(v.Error))
				return err
			}
			_, err := fmt.Fprintf(out, "==> %s\n", v.Status)
			return err
		case event == "event" && v.Message != "":
			_, err := fmt.Fprintf(out, "--- %s\n", sanitize(v.Message))
			return err
		}
	}
	_, err := fmt.Fprintf(out, "%s %s\n", event, sanitize(string(data)))
	return err
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// sanitize keeps terminal escape sequences out of streamed text (log lines are redacted by
// the agent, but they are still what a container printed).
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7f && (r < 0x80 || r > 0x9f)) {
			return r
		}
		return '?'
	}, s)
}

func printJSON(b []byte, out io.Writer) error {
	if len(b) == 0 {
		return nil
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, b, "", "  "); err != nil {
		return errors.New("API did not return JSON")
	}
	_, err := fmt.Fprintln(out, pretty.String())
	return err
}
