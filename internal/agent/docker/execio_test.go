package docker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"slices"
	"syscall"
	"testing"

	"github.com/moby/moby/client"
)

// fakeExec runs one exec at a time: it records the request, reads all of stdin, then answers
// with out on stdout, noise on stderr and code.
type fakeExec struct {
	t     *testing.T
	out   []byte
	code  int
	opts  client.ExecCreateOptions
	stdin []byte
}

func (f *fakeExec) ExecCreate(_ context.Context, _ string, o client.ExecCreateOptions) (client.ExecCreateResult, error) {
	f.opts = o
	return client.ExecCreateResult{ID: "ex1"}, nil
}

func (f *fakeExec) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	conn := func(fd int) net.Conn {
		f := os.NewFile(uintptr(fd), "sock")
		defer f.Close() // FileConn holds its own duplicate; this one would keep EOF away
		c, err := net.FileConn(f)
		if err != nil {
			panic(err)
		}
		return c
	}
	mine, theirs := conn(fds[0]), conn(fds[1])
	go func() {
		defer theirs.Close()
		if f.opts.AttachStdin {
			f.stdin, _ = io.ReadAll(theirs) // until the client's CloseWrite
		}
		frame(theirs, 2, []byte("tar: noise with secrets"))
		frame(theirs, 1, f.out)
	}()
	var res client.ExecAttachResult
	res.Conn, res.Reader = mine, bufio.NewReader(mine)
	return res, nil
}

// frame writes b as one stream of Docker's multiplexed attach format.
func frame(w io.Writer, stream byte, b []byte) {
	if len(b) == 0 {
		return
	}
	h := []byte{stream, 0, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(h[4:], uint32(len(b)))
	_, _ = w.Write(append(h, b...))
}

func (f *fakeExec) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	var r client.ExecInspectResult
	r.ExitCode = f.code
	return r, nil
}

func TestExecWriteTarSendsArchiveAsRoot(t *testing.T) {
	f := &fakeExec{t: t}
	if err := ExecWriteTar(context.Background(), f, "c1", "/tmp", bytes.NewReader([]byte("TARBYTES"))); err != nil {
		t.Fatal(err)
	}
	if f.opts.User != "0" || !slices.Equal(f.opts.Cmd, []string{"tar", "-x", "-f", "-", "-C", "/tmp"}) || string(f.stdin) != "TARBYTES" {
		t.Fatalf("exec %+v stdin %q", f.opts, f.stdin)
	}
	f.code = 2
	if err := ExecWriteTar(context.Background(), f, "c1", "/tmp", bytes.NewReader(nil)); err == nil {
		t.Fatal("a failing tar was not an error")
	}
}

func TestExecReadTarNamesLikeTheArchiveAPI(t *testing.T) {
	var arch bytes.Buffer
	tw := tar.NewWriter(&arch)
	_ = tw.WriteHeader(&tar.Header{Name: "key.pem", Mode: 0o600, Size: 3, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("abc"))
	_ = tw.Close()
	f := &fakeExec{t: t, out: arch.Bytes()}
	r, err := ExecReadTar(context.Background(), f, "c1", "/etc/berth-tls/key.pem", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.opts.Cmd, []string{"tar", "-c", "-f", "-", "-C", "/etc/berth-tls", "key.pem"}) || f.opts.AttachStdin || f.opts.User != "0" {
		t.Fatalf("exec %+v", f.opts)
	}
	h, err := tar.NewReader(r).Next()
	if err != nil || h.Name != "key.pem" {
		t.Fatalf("header %v %v", h, err)
	}
	if _, err := ExecReadTar(context.Background(), f, "c1", "/etc/berth-tls/key.pem", 10); err == nil {
		t.Fatal("output over the bound was accepted")
	}
}

func TestExecRuns(t *testing.T) {
	for _, tc := range []struct {
		code int
		want bool
	}{{0, true}, {1, true}, {2, true}, {126, false}, {127, false}} {
		f := &fakeExec{t: t, code: tc.code}
		if got := ExecRuns(context.Background(), f, "c1", []string{"/bin/sh", "-c", ":"}); got != tc.want {
			t.Fatalf("exit %d: runs = %v", tc.code, got)
		}
		if f.opts.User != "" {
			t.Fatal("a shell probe ran as another user")
		}
	}
}
