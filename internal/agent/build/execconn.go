package build

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

// execDial runs argv in the container with stdin/stdout attached and returns the pair as a
// net.Conn. Docker multiplexes stdout and stderr on a non-TTY exec; stdout is demultiplexed
// into the conn and stderr is kept (bounded) for error messages.
func execDial(ctx context.Context, docker *client.Client, containerName string, argv []string) (net.Conn, error) {
	ex, err := docker.ExecCreate(ctx, containerName, client.ExecCreateOptions{
		Cmd:          argv,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return nil, fmt.Errorf("exec %s in %s: %w", argv[0], containerName, err)
	}
	// The stream outlives the dial context; it ends when the conn is closed.
	att, err := docker.ExecAttach(context.WithoutCancel(ctx), ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("attach %s in %s: %w", argv[0], containerName, err)
	}
	pr, pw := io.Pipe()
	c := &execConn{att: att, r: pr}
	go func() {
		_, err := stdcopy.StdCopy(pw, &limitedBuffer{b: &c.stderr, n: 4096}, att.Reader)
		if err == nil {
			err = io.EOF
		}
		_ = pw.CloseWithError(err)
	}()
	return c, nil
}

type execConn struct {
	att    client.ExecAttachResult
	r      *io.PipeReader
	stderr bytes.Buffer
	once   sync.Once
}

func (c *execConn) Read(b []byte) (int, error)  { return c.r.Read(b) }
func (c *execConn) Write(b []byte) (int, error) { return c.att.Conn.Write(b) }

func (c *execConn) Close() error {
	c.once.Do(func() {
		_ = c.att.CloseWrite()
		c.att.Close()
		_ = c.r.Close()
	})
	return nil
}

func (c *execConn) CloseWrite() error { return c.att.CloseWrite() }

func (c *execConn) LocalAddr() net.Addr  { return execAddr{} }
func (c *execConn) RemoteAddr() net.Addr { return execAddr{} }

func (c *execConn) SetDeadline(t time.Time) error      { return c.att.Conn.SetDeadline(t) }
func (c *execConn) SetReadDeadline(t time.Time) error  { return c.att.Conn.SetReadDeadline(t) }
func (c *execConn) SetWriteDeadline(t time.Time) error { return c.att.Conn.SetWriteDeadline(t) }

type execAddr struct{}

func (execAddr) Network() string { return "docker-exec" }
func (execAddr) String() string  { return "docker-exec" }
