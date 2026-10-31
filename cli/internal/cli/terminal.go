package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/coder/websocket"
	"golang.org/x/term"
)

// ExitError carries a remote process's exit status to the CLI's own.
type ExitError struct{ Code int }

func (e *ExitError) Error() string {
	return fmt.Sprintf("remote process exited with status %d", e.Code)
}

func terminalFlags(fs *flag.FlagSet, o *opts) {
	withServiceEnv(fs, o)
	fs.StringVar(&o.instance, "instance", "", "Instance ID (default: the newest healthy instance of --service)")
	fs.StringVar(&o.shell, "shell", "", "sh, bash or ash (default: the first one the image has)")
}

type instanceInfo struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	NodeOnline bool   `json:"node_online"`
}

// pickInstance chooses the instance a terminal opens in when only a service is named.
func (c *client) pickInstance(ctx context.Context, o *opts) (string, error) {
	if err := ids("service", o.service); err != nil {
		return "", errors.New("--instance or --service is required")
	}
	if err := optionalID("env", o.env); err != nil {
		return "", err
	}
	var list struct {
		Items []instanceInfo `json:"items"`
	}
	if err := c.callJSON(ctx, "GET", "/orgs/"+o.org+"/services/"+o.service+"/instances", url.Values{"environment": {o.env}}, nil, &list); err != nil {
		return "", err
	}
	// Newest first: the first healthy one on an online node, else any on an online node.
	for _, want := range []string{"healthy", ""} {
		for _, in := range list.Items {
			if in.NodeOnline && (want == "" || in.State == want) && validID(in.ID) == nil {
				return in.ID, nil
			}
		}
	}
	return "", errors.New("the service has no running instance on an online node in that environment")
}

func runTerminal(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org); err != nil {
		return err
	}
	switch o.shell {
	case "", "sh", "bash", "ash":
	default:
		return errors.New("--shell must be sh, bash or ash")
	}
	instance := o.instance
	if instance == "" {
		var err error
		if instance, err = c.pickInstance(ctx, o); err != nil {
			return err
		}
		fmt.Fprintf(c.err, "Opening a terminal in instance %s\n", instance)
	} else if err := ids("instance", instance); err != nil {
		return err
	}

	inFile, _ := c.in.(*os.File)
	outFile, _ := c.out.(*os.File)
	interactive := inFile != nil && term.IsTerminal(int(inFile.Fd()))
	cols, rows := 80, 24
	if outFile != nil && term.IsTerminal(int(outFile.Fd())) {
		if w, h, err := term.GetSize(int(outFile.Fd())); err == nil && w > 0 && h > 0 {
			cols, rows = min(w, 500), min(h, 200)
		}
	}

	q := url.Values{"cols": {strconv.Itoa(cols)}, "rows": {strconv.Itoa(rows)}, "shell": {o.shell}}
	target, err := apiURL(c.panel, "/orgs/"+o.org+"/instances/"+instance+"/terminal", q)
	if err != nil {
		return err
	}
	target = "ws" + strings.TrimPrefix(target, "http") // http→ws, https→wss
	token, err := accessToken(ctx, c.s, c.panel, c.h)
	if err != nil {
		return err
	}
	conn, res, err := websocket.Dial(ctx, target, &websocket.DialOptions{
		HTTPClient: c.sh,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}, "User-Agent": {"berth-cli"}},
	})
	if err != nil {
		if res != nil && res.StatusCode != http.StatusSwitchingProtocols {
			var b []byte
			if res.Body != nil {
				b, _ = io.ReadAll(io.LimitReader(res.Body, 64<<10))
				res.Body.Close()
			}
			return apiError(res, b, token)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("could not open the terminal connection; check the panel connection")
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)

	if interactive {
		state, err := term.MakeRaw(int(inFile.Fd()))
		if err != nil {
			return errors.New("could not switch the terminal to raw mode")
		}
		defer term.Restore(int(inFile.Fd()), state)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var writeMu sync.Mutex
	write := func(typ websocket.MessageType, b []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.Write(ctx, typ, b)
	}
	// Set when sending input failed, so the cancel that follows is not mistaken for Ctrl-C.
	var inputLost atomic.Bool
	go func() {
		// The panel closes sockets with input frames over 64 KiB.
		buf := make([]byte, 32<<10)
		for {
			n, err := c.in.Read(buf)
			if n > 0 {
				if write(websocket.MessageBinary, buf[:n]) != nil {
					inputLost.Store(true)
					cancel()
					return
				}
			}
			if err != nil {
				if !interactive {
					// Piped input ended: send EOF to the shell, then let it finish.
					_ = write(websocket.MessageBinary, []byte{4})
					return
				}
				conn.Close(websocket.StatusNormalClosure, "")
				return
			}
		}
	}()
	if outFile != nil && term.IsTerminal(int(outFile.Fd())) {
		go watchResize(ctx, func() {
			w, h, err := term.GetSize(int(outFile.Fd()))
			if err != nil || w <= 0 || h <= 0 || (w == cols && h == rows) {
				return
			}
			cols, rows = w, h
			b, _ := json.Marshal(map[string]any{"type": "resize", "cols": min(w, 500), "rows": min(h, 200)})
			_ = write(websocket.MessageText, b)
		})
	}

	exitCode := -1
	exited := false
	var failure *struct{ code, message string }
	for {
		typ, b, err := conn.Read(ctx)
		if err != nil {
			status := websocket.CloseStatus(err)
			switch {
			case failure != nil:
				return fmt.Errorf("terminal closed: %s (%s)", cleanText(failure.message), cleanText(failure.code))
			case exited:
				if exitCode != 0 {
					return &ExitError{Code: exitCode}
				}
				return nil
			case inputLost.Load():
				return errors.New("terminal connection lost")
			case status == websocket.StatusNormalClosure || ctx.Err() != nil:
				return nil
			case status == websocket.StatusMessageTooBig:
				return errors.New("terminal closed: an input frame was too large")
			}
			return errors.New("terminal connection lost")
		}
		if typ == websocket.MessageBinary {
			if _, err := c.out.Write(b); err != nil {
				return err
			}
			continue
		}
		var m struct {
			Type    string          `json:"type"`
			Code    json.RawMessage `json:"code"`
			Message string          `json:"message"`
		}
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		switch m.Type {
		case "exit":
			exited = true
			if n, err := strconv.Atoi(string(m.Code)); err == nil {
				exitCode = n
			}
		case "error":
			var code string
			_ = json.Unmarshal(m.Code, &code)
			failure = &struct{ code, message string }{code, m.Message}
		}
	}
}
