// Package valkey is the agent's minimal RESP2 client for the project's platform-managed Valkey
// (ARCHITECTURE "Project capabilities and Valkey"): the admin pipeline behind ValkeyExec and
// the environment-scoped reads and writes behind /v1/kv. It only writes commands as arrays of
// bulk strings (never inline commands) and bounds every reply it reads.
package valkey

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// Limits on what a reply may carry; the panel's requests stay far below them.
const (
	MaxBulk   = 8 << 20 // one string
	MaxTotal  = 3 << 20 // all strings of one Exec (under the 4 MB gRPC message limit)
	maxArray  = 1 << 16
	maxDepth  = 4
	maxLine   = 64 << 10
	dialLimit = 5 * time.Second
)

// ErrTooLarge is returned when a reply exceeds the limits.
var ErrTooLarge = errors.New("valkey: reply too large")

// ErrNotSent wraps a write failure that left no complete command with the kernel, so the
// server cannot have run any of them and the request may be retried elsewhere.
var ErrNotSent = errors.New("valkey: request not sent")

// Conn is one connection. It is not safe for concurrent use.
type Conn struct {
	c     net.Conn
	r     *bufio.Reader
	total int
	// ElementCost is charged against MaxTotal for every reply element, whatever its type.
	// The default 0 counts string bytes only; a caller that decodes untrusted arrays of
	// tiny elements sets it, because each one costs far more memory than its payload.
	ElementCost int
}

// Dial connects to addr; ctx bounds the connect and every later exchange.
func Dial(ctx context.Context, addr string) (*Conn, error) {
	// Explicit keepalive so a peer or middlebox that vanished is noticed within about a
	// minute instead of the OS default (often hours), even on an idle pooled connection.
	d := net.Dialer{Timeout: dialLimit, KeepAliveConfig: net.KeepAliveConfig{
		Enable: true, Idle: 30 * time.Second, Interval: 10 * time.Second, Count: 3}}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return NewConn(ctx, c), nil
}

// NewConn wraps an open connection; ctx's deadline (else 30 s) bounds it.
func NewConn(ctx context.Context, c net.Conn) *Conn {
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	} else {
		_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	}
	return &Conn{c: c, r: bufio.NewReaderSize(c, 16<<10)}
}

// Close closes the connection.
func (c *Conn) Close() error { return c.c.Close() }

// Reset readies a pooled connection for its next use: ctx's deadline (else 30 s) and a fresh
// reply budget.
func (c *Conn) Reset(ctx context.Context) {
	if dl, ok := ctx.Deadline(); ok {
		_ = c.c.SetDeadline(dl)
	} else {
		_ = c.c.SetDeadline(time.Now().Add(30 * time.Second))
	}
	c.total = 0
}

// quiet reports whether an idle connection is still usable: open, with nothing to read (no
// reply is outstanding, so any byte or an end of stream means it is not).
func (c *Conn) quiet() bool {
	if c.r.Buffered() > 0 {
		return false
	}
	sc, ok := c.c.(syscall.Conn)
	if !ok {
		return true
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return false
	}
	var rerr error
	err = raw.Read(func(fd uintptr) bool {
		var b [1]byte
		_, rerr = syscall.Read(int(fd), b[:]) // the socket is non-blocking
		return true
	})
	return err == nil && (rerr == syscall.EAGAIN || rerr == syscall.EWOULDBLOCK)
}

// Encode appends one command as a RESP array of bulk strings.
func Encode(b []byte, args ...[]byte) []byte {
	b = append(b, '*')
	b = strconv.AppendInt(b, int64(len(args)), 10)
	b = append(b, '\r', '\n')
	for _, a := range args {
		b = append(b, '$')
		b = strconv.AppendInt(b, int64(len(a)), 10)
		b = append(b, '\r', '\n')
		b = append(b, a...)
		b = append(b, '\r', '\n')
	}
	return b
}

// Args converts strings to arguments.
func Args(s ...string) [][]byte {
	out := make([][]byte, len(s))
	for i, v := range s {
		out[i] = []byte(v)
	}
	return out
}

// Auth authenticates; user "" is the default user.
func (c *Conn) Auth(user, password string) error {
	args := Args("AUTH", password)
	if user != "" {
		args = Args("AUTH", user, password)
	}
	r, err := c.Pipeline([][][]byte{args})
	if err != nil {
		return err
	}
	if r[0].Error != "" {
		return fmt.Errorf("valkey: authentication failed: %s", firstWord(r[0].Error))
	}
	return nil
}

// Do runs one command.
func (c *Conn) Do(args ...[]byte) (*agentpb.ValkeyReply, error) {
	r, err := c.Pipeline([][][]byte{args})
	if err != nil {
		return nil, err
	}
	return r[0], nil
}

// Pipeline writes every command, then reads one reply per command.
func (c *Conn) Pipeline(cmds [][][]byte) ([]*agentpb.ValkeyReply, error) {
	var b []byte
	first := 0
	for i, a := range cmds {
		if len(a) == 0 {
			return nil, errors.New("valkey: empty command")
		}
		b = Encode(b, a...)
		if i == 0 {
			first = len(b)
		}
	}
	if n, err := c.c.Write(b); err != nil {
		if n < first {
			return nil, fmt.Errorf("%w: %w", ErrNotSent, err)
		}
		return nil, err
	}
	out := make([]*agentpb.ValkeyReply, 0, len(cmds))
	for range cmds {
		r, err := c.read(0)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (c *Conn) line() ([]byte, error) {
	l, err := c.r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return nil, ErrTooLarge
	}
	if err != nil {
		return nil, err
	}
	if len(l) < 3 || l[len(l)-2] != '\r' || len(l) > maxLine {
		return nil, errors.New("valkey: malformed reply")
	}
	return l[:len(l)-2], nil
}

func (c *Conn) read(depth int) (*agentpb.ValkeyReply, error) {
	if depth > maxDepth {
		return nil, ErrTooLarge
	}
	l, err := c.line()
	if err != nil {
		return nil, err
	}
	if c.total += c.ElementCost; c.total > MaxTotal {
		return nil, ErrTooLarge
	}
	body := string(l[1:])
	switch l[0] {
	case '+':
		return c.str([]byte(body))
	case '-':
		return &agentpb.ValkeyReply{Error: truncate(body)}, nil
	case ':':
		n, err := strconv.ParseInt(body, 10, 64)
		if err != nil {
			return nil, errors.New("valkey: malformed integer")
		}
		return &agentpb.ValkeyReply{IsInt: true, Int: n}, nil
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil || n < -1 {
			return nil, errors.New("valkey: malformed bulk length")
		}
		if n == -1 {
			return &agentpb.ValkeyReply{IsNil: true}, nil
		}
		if n > MaxBulk || c.total+n > MaxTotal {
			return nil, ErrTooLarge
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(c.r, buf); err != nil {
			return nil, err
		}
		return c.str(buf[:n])
	case '*':
		n, err := strconv.Atoi(body)
		if err != nil || n < -1 {
			return nil, errors.New("valkey: malformed array length")
		}
		if n == -1 {
			return &agentpb.ValkeyReply{IsNil: true}, nil
		}
		if n > maxArray {
			return nil, ErrTooLarge
		}
		r := &agentpb.ValkeyReply{IsArray: true, Array: make([]*agentpb.ValkeyReply, 0, min(n, 1024))}
		for range n {
			e, err := c.read(depth + 1)
			if err != nil {
				return nil, err
			}
			r.Array = append(r.Array, e)
		}
		return r, nil
	}
	return nil, fmt.Errorf("valkey: unexpected reply type %q", l[0])
}

func (c *Conn) str(b []byte) (*agentpb.ValkeyReply, error) {
	c.total += len(b)
	if c.total > MaxTotal {
		return nil, ErrTooLarge
	}
	return &agentpb.ValkeyReply{Str: b}, nil
}

func truncate(s string) string {
	if len(s) > 512 {
		return s[:512]
	}
	return s
}

func firstWord(s string) string {
	for i, r := range s {
		if r == ' ' {
			return s[:i]
		}
	}
	return s
}
