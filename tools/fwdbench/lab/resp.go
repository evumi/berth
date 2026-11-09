package lab

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

// Value is one RESP2 reply.
type Value struct {
	Kind byte // '+', '-', ':', '$', '*'
	Str  string
	Int  int64
	Arr  []Value
	Nil  bool
}

// Err is the reply as an error when it is a RESP error.
func (v Value) Err() error {
	if v.Kind == '-' {
		return errors.New(v.Str)
	}
	return nil
}

// Conn is a minimal RESP2 client: enough for AUTH, PING, ROLE, SUBSCRIBE and friends.
type Conn struct {
	C net.Conn
	r *bufio.Reader
}

// Dial connects to addr within timeout.
func Dial(ctx context.Context, addr string, timeout time.Duration) (*Conn, error) {
	d := net.Dialer{Timeout: timeout}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return NewConn(c), nil
}

// NewConn wraps an established connection.
func NewConn(c net.Conn) *Conn { return &Conn{C: c, r: bufio.NewReaderSize(c, 16<<10)} }

// DialAuth connects and authenticates with the default user's password.
func DialAuth(ctx context.Context, addr, password string, timeout time.Duration) (*Conn, error) {
	c, err := Dial(ctx, addr, timeout)
	if err != nil {
		return nil, err
	}
	if password != "" {
		_ = c.C.SetDeadline(time.Now().Add(timeout))
		v, err := c.Do("AUTH", password)
		if err == nil {
			err = v.Err()
		}
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("auth %s: %w", addr, err)
		}
		_ = c.C.SetDeadline(time.Time{})
	}
	return c, nil
}

// Close closes the connection.
func (c *Conn) Close() error { return c.C.Close() }

// Send writes one command.
func (c *Conn) Send(args ...string) error {
	b := make([]byte, 0, 64)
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
	_, err := c.C.Write(b)
	return err
}

// Do sends one command and reads its reply.
func (c *Conn) Do(args ...string) (Value, error) {
	if err := c.Send(args...); err != nil {
		return Value{}, err
	}
	return c.Read()
}

// Read reads one reply.
func (c *Conn) Read() (Value, error) {
	line, err := c.line()
	if err != nil {
		return Value{}, err
	}
	if len(line) == 0 {
		return Value{}, errors.New("resp: empty line")
	}
	v := Value{Kind: line[0]}
	rest := string(line[1:])
	switch v.Kind {
	case '+', '-':
		v.Str = rest
	case ':':
		v.Int, err = strconv.ParseInt(rest, 10, 64)
	case '$':
		n, perr := strconv.Atoi(rest)
		if perr != nil {
			return Value{}, perr
		}
		if n < 0 {
			v.Nil = true
			return v, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(c.r, buf); err != nil {
			return Value{}, err
		}
		v.Str = string(buf[:n])
	case '*':
		n, perr := strconv.Atoi(rest)
		if perr != nil {
			return Value{}, perr
		}
		if n < 0 {
			v.Nil = true
			return v, nil
		}
		v.Arr = make([]Value, n)
		for i := range v.Arr {
			if v.Arr[i], err = c.Read(); err != nil {
				return Value{}, err
			}
		}
	default:
		return Value{}, fmt.Errorf("resp: unexpected type %q", v.Kind)
	}
	return v, err
}

func (c *Conn) line() ([]byte, error) {
	l, err := c.r.ReadSlice('\n')
	if err != nil {
		return nil, err
	}
	if len(l) < 2 || l[len(l)-2] != '\r' {
		return nil, errors.New("resp: bad line ending")
	}
	return l[:len(l)-2], nil
}
