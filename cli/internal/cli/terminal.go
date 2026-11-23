package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/cli/catalog"

	"github.com/coder/websocket"
	"golang.org/x/term"
)

// Terminal limits mirror the panel's (docs/API.md "Terminal").
const (
	termMaxInput = 64 << 10
	termMaxCols  = 500
	termMaxRows  = 200
)

// ErrTerminalExit carries the shell's exit code so main can exit with it.
type ErrTerminalExit struct{ Code int }

func (e *ErrTerminalExit) Error() string { return "shell exited with status " + strconv.Itoa(e.Code) }

// termIO is the local side of a terminal: a raw-mode stdin/stdout pair, its size, and a
// channel that fires when the window is resized. Tests supply a non-TTY pair.
type termIO struct {
	in     io.Reader
	out    io.Writer
	mu     sync.Mutex // guards cols and rows: the resize watcher writes, the resize sender reads
	cols   int
	rows   int
	resize <-chan struct{}
	// raw puts the local terminal into raw mode and returns how to restore it.
	raw func() (func(), error)
}

func (t *termIO) size() (cols, rows int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return clamp(t.cols, 1, termMaxCols), clamp(t.rows, 1, termMaxRows)
}

func (t *termIO) setSize(cols, rows int) {
	t.mu.Lock()
	t.cols, t.rows = cols, rows
	t.mu.Unlock()
}

// stdioTerminal describes the process's own terminal. Without a TTY the session runs cooked:
// input is forwarded line by line and the size falls back to 80x24.
func stdioTerminal() *termIO {
	t := &termIO{in: os.Stdin, out: os.Stdout, cols: 80, rows: 24, raw: func() (func(), error) { return func() {}, nil }}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return t
	}
	if c, r, err := term.GetSize(fd); err == nil && c > 0 && r > 0 {
		t.cols, t.rows = c, r
	}
	ch := make(chan struct{}, 1)
	t.resize = ch
	t.raw = func() (func(), error) {
		state, err := term.MakeRaw(fd)
		if err != nil {
			return nil, err
		}
		stop := watchTerminalResize(func() {
			if c, r, err := term.GetSize(fd); err == nil {
				oldC, oldR := t.size()
				if c == oldC && r == oldR {
					return
				}
				t.setSize(c, r)
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		})
		return func() { stop(); _ = term.Restore(fd, state) }, nil
	}
	return t
}

// terminal opens an interactive shell in an instance over the panel's WebSocket. The panel
// checks the Origin header on the handshake, so the CLI sends the panel origin; the double
// submit csrf token is a browser defence and a bearer request carries none.
func terminal(ctx context.Context, s store, panel string, h *http.Client, path, shell string, t *termIO, errOut io.Writer) error {
	if err := checkPath(path); err != nil {
		return err
	}
	switch shell {
	case "", "sh", "bash", "ash":
	default:
		return errors.New("--shell must be sh, bash or ash")
	}
	token, err := accessToken(ctx, s, panel, h)
	if err != nil {
		return err
	}
	q := url.Values{}
	cols, rows := t.size()
	q.Set("cols", strconv.Itoa(cols))
	q.Set("rows", strconv.Itoa(rows))
	if shell != "" {
		q.Set("shell", shell)
	}
	target := strings.Replace(panel, "http", "ws", 1) + "/api/v1" + path + "?" + q.Encode()
	// The dial has a bound; the session itself runs until the shell exits or ctx ends.
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	hc := *h
	hc.Timeout = 0
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+token)
	headers.Set("Origin", panel)
	headers.Set("User-Agent", "berth-cli")
	c, res, err := websocket.Dial(dctx, target, &websocket.DialOptions{HTTPClient: &hc, HTTPHeader: headers})
	if err != nil {
		if res != nil {
			defer res.Body.Close()
			b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
			return terminalHandshakeError(res, b, token)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return errors.New("could not open the terminal; check the panel connection")
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)

	// Raw mode only once the socket is up, so a handshake error is printed on a sane terminal.
	restore, err := t.raw()
	if err != nil {
		return fmt.Errorf("could not switch the terminal to raw mode: %w", err)
	}
	defer restore()

	sctx, stop := context.WithCancel(ctx)
	defer stop()
	// stdin → socket. The reader goroutine outlives a finished session until the next read
	// returns, which is fine: a stopped stdin read just ends with the process.
	go func() {
		buf := make([]byte, 16<<10)
		var last byte = '\n'
		for {
			n, err := t.in.Read(buf)
			if n > 0 {
				last = buf[n-1]
				wctx, cancel := context.WithTimeout(sctx, 10*time.Second)
				werr := c.Write(wctx, websocket.MessageBinary, buf[:n])
				cancel()
				if werr != nil {
					return
				}
			}
			if err != nil {
				if sctx.Err() == nil {
					// A pipe ended. Closing the socket would hang the shell up before it ran
					// the piped input (status -1), and the protocol has no EOF frame, so type
					// Ctrl-D instead and keep reading until the shell reports its exit. A
					// second one is needed when the last line had no newline: the first only
					// flushes it.
					eof := []byte{4}
					if last != '\n' {
						eof = []byte{4, 4}
					}
					wctx, cancel := context.WithTimeout(sctx, 10*time.Second)
					_ = c.Write(wctx, websocket.MessageBinary, eof)
					cancel()
				}
				return
			}
		}
	}()
	if t.resize != nil {
		go func() {
			for {
				select {
				case <-sctx.Done():
					return
				case <-t.resize:
					cols, rows := t.size()
					msg, _ := json.Marshal(map[string]any{"type": "resize", "cols": cols, "rows": rows})
					wctx, cancel := context.WithTimeout(sctx, 10*time.Second)
					_ = c.Write(wctx, websocket.MessageText, msg)
					cancel()
				}
			}
		}()
	}

	// socket → stdout, and the control frames.
	exit := -1
	for {
		typ, b, err := c.Read(sctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			status := websocket.CloseStatus(err)
			switch status {
			case websocket.StatusNormalClosure:
				if exit == 0 {
					return nil
				}
				return &ErrTerminalExit{Code: exit}
			case websocket.StatusMessageTooBig:
				return errors.New("terminal input is limited to 64 KiB per message; paste in smaller pieces")
			case -1:
				return errors.New("terminal connection lost")
			}
			return &ErrTerminalExit{Code: exit}
		}
		switch typ {
		case websocket.MessageBinary:
			if _, err := t.out.Write(b); err != nil {
				return err
			}
		case websocket.MessageText:
			// "code" is an int on exit and a string on error, so the frame is read field by field.
			var raw map[string]json.RawMessage
			if json.Unmarshal(b, &raw) != nil {
				continue
			}
			var typ string
			_ = json.Unmarshal(raw["type"], &typ)
			switch typ {
			case "ready":
				var shell string
				_ = json.Unmarshal(raw["shell"], &shell)
				fmt.Fprintf(errOut, "Connected, running %s. Exit the shell to leave.\r\n", sanitize(shell))
			case "exit":
				var code int
				if json.Unmarshal(raw["code"], &code) == nil {
					exit = code
				}
			case "error":
				var code, message string
				_ = json.Unmarshal(raw["code"], &code)
				_ = json.Unmarshal(raw["message"], &message)
				restore()
				return terminalSessionError(code, message)
			}
		}
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// terminalHandshakeError turns the plain HTTP refusal of the upgrade into a hint.
func terminalHandshakeError(res *http.Response, body []byte, token string) error {
	if detail := catalog.PanelError(res.Header.Get("Content-Type"), body); detail != "" {
		detail = strings.ReplaceAll(detail, token, "[redacted]")
		if res.StatusCode == 403 && strings.Contains(detail, "scope") {
			return fmt.Errorf("API returned HTTP 403: %s (terminal is a high-risk scope: run berth login --scopes terminal, then on the sign-in page choose Customize access, tick it and confirm your password)", detail)
		}
		return fmt.Errorf("API returned HTTP %d: %s", res.StatusCode, detail)
	}
	switch res.StatusCode {
	case 401:
		return errors.New("API returned 401; run berth logout then berth login to renew authorization")
	case 403:
		return errors.New("API returned 403; the terminal needs the terminal scope (run berth login --scopes terminal and tick it under Customize access on the sign-in page) and an owner role or terminal_for_members")
	case 404:
		return errors.New("instance not found; list running instances with berth service instances")
	}
	return fmt.Errorf("API returned HTTP %d", res.StatusCode)
}

// terminalSessionError is a failure the panel reported inside the socket.
func terminalSessionError(code, message string) error {
	message = sanitize(message)
	switch code {
	case "forbidden", "not_found", "invalid", "node_offline", "session_limit", "node_session_limit", "node_share_limit",
		"unavailable", "no_shell", "idle_timeout", "max_duration", "output_overflow", "input_overflow", "node_busy", "revoked", "internal", "too_large":
		return fmt.Errorf("terminal %s: %s", code, message)
	}
	return errors.New("terminal ended with an error")
}

// pickInstance chooses the instance a terminal opens in when only a service is named: the
// newest healthy instance on an online node, else the newest on an online node. The panel
// lists instances newest first.
func pickInstance(ctx context.Context, s store, panel string, h *http.Client, org, service, env string) (string, error) {
	if err := catalog.ValidID(org); err != nil {
		return "", fmt.Errorf("--org: %w", err)
	}
	if err := catalog.ValidID(service); err != nil {
		return "", fmt.Errorf("--service: %w", err)
	}
	path := "/orgs/" + org + "/services/" + service + "/instances"
	if env != "" {
		if err := catalog.ValidID(env); err != nil {
			return "", fmt.Errorf("--env: %w", err)
		}
		path += "?environment=" + url.QueryEscape(env)
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	b, err := callRaw(callCtx, s, panel, h, "GET", path, nil)
	if err != nil {
		return "", err
	}
	var list struct {
		Items []struct {
			ID         string `json:"id"`
			State      string `json:"state"`
			NodeOnline bool   `json:"node_online"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return "", errors.New("API returned an unexpected instance list")
	}
	for _, want := range []string{"healthy", ""} {
		for _, in := range list.Items {
			if in.NodeOnline && (want == "" || in.State == want) && catalog.ValidID(in.ID) == nil {
				return in.ID, nil
			}
		}
	}
	return "", errors.New("the service has no running instance on an online node in that environment")
}
