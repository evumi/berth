package valkey

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/evumi/berth/internal/agentpb"
)

// fakeServer answers each command it reads (an array of bulk strings) with the next canned reply.
func fakeServer(t *testing.T, replies ...string) (net.Conn, <-chan [][]string) {
	t.Helper()
	a, b := net.Pipe()
	got := make(chan [][]string, 1)
	go func() {
		defer b.Close()
		r := bufio.NewReader(b)
		var cmds [][]string
		for _, rep := range replies {
			cmd, err := readCommand(r)
			if err != nil {
				break
			}
			cmds = append(cmds, cmd)
			if _, err := io.WriteString(b, rep); err != nil {
				break
			}
		}
		got <- cmds
	}()
	return a, got
}

func readCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	var n int
	if _, err := fmtSscan(strings.TrimSpace(line[1:]), &n); err != nil {
		return nil, err
	}
	out := make([]string, 0, n)
	for range n {
		l, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		var size int
		if _, err := fmtSscan(strings.TrimSpace(l[1:]), &size); err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		out = append(out, string(buf[:size]))
	}
	return out, nil
}

func TestPipeline(t *testing.T) {
	c, got := fakeServer(t, "+OK\r\n", "$5\r\nhello\r\n", "$-1\r\n", ":42\r\n", "*2\r\n$1\r\n0\r\n*2\r\n$1\r\na\r\n$1\r\nb\r\n", "-NOPERM no\r\n")
	conn := NewConn(context.Background(), c)
	defer conn.Close()
	if err := conn.Auth("u", "p w\r\n"); err != nil {
		t.Fatal(err)
	}
	rs, err := conn.Pipeline([][][]byte{Args("GET", "k"), Args("GET", "missing"), Args("DBSIZE"), Args("SCAN", "0"), Args("KEYS", "*")})
	if err != nil {
		t.Fatal(err)
	}
	if string(rs[0].GetStr()) != "hello" || !rs[1].GetIsNil() || !rs[2].GetIsInt() || rs[2].GetInt() != 42 {
		t.Fatalf("replies %+v", rs)
	}
	if !rs[3].GetIsArray() || len(rs[3].GetArray()[1].GetArray()) != 2 || string(rs[3].GetArray()[1].GetArray()[1].GetStr()) != "b" {
		t.Fatalf("array %+v", rs[3])
	}
	if !strings.HasPrefix(rs[4].GetError(), "NOPERM") {
		t.Fatalf("error %+v", rs[4])
	}
	conn.Close()
	cmds := <-got
	// Arguments travel as bulk strings: a password with spaces and CRLF stays one argument.
	if len(cmds) != 6 || cmds[0][0] != "AUTH" || cmds[0][1] != "u" || cmds[0][2] != "p w\r\n" {
		t.Fatalf("commands %q", cmds)
	}
}

func TestAuthFailureNamesNoPassword(t *testing.T) {
	c, _ := fakeServer(t, "-WRONGPASS invalid username-password pair\r\n")
	conn := NewConn(context.Background(), c)
	defer conn.Close()
	err := conn.Auth("u", "s3cret")
	if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "WRONGPASS") {
		t.Fatalf("err %v", err)
	}
}

func TestReplyLimits(t *testing.T) {
	for name, rep := range map[string]string{
		"bulk too large": "$99999999\r\n",
		"array too long": "*999999\r\n",
		"too deep":       "*1\r\n*1\r\n*1\r\n*1\r\n*1\r\n*1\r\n:1\r\n",
		"bad type":       "?x\r\n",
		"no CR":          "+OK\n",
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := fakeServer(t, rep)
			conn := NewConn(context.Background(), c)
			defer conn.Close()
			if _, err := conn.Do(Args("GET", "k")...); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	// The total across one connection is bounded too.
	big := "$" + itoa(MaxTotal/2+1) + "\r\n" + strings.Repeat("x", MaxTotal/2+1) + "\r\n"
	c, _ := fakeServer(t, big, big)
	conn := NewConn(context.Background(), c)
	defer conn.Close()
	if _, err := conn.Pipeline([][][]byte{Args("GET", "a"), Args("GET", "b")}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err %v", err)
	}
}

func inspect(labels map[string]string, env []string, running bool, bindings ...network.PortBinding) container.InspectResponse {
	port, _ := network.PortFrom(Port, network.TCP)
	return container.InspectResponse{
		Config:          &container.Config{Labels: labels, Env: env},
		State:           &container.State{Running: running},
		NetworkSettings: &container.NetworkSettings{Ports: network.PortMap{port: bindings}},
	}
}

func TestTarget(t *testing.T) {
	ok := map[string]string{LabelInstance: "ins_x", LabelPlatform: Platform}
	env := []string{"A=1", PasswordEnv + "=pw"}
	ext := network.PortBinding{HostIP: netip.IPv4Unspecified(), HostPort: "6380"}
	loop := network.PortBinding{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: "31000"}
	addr, pw, err := Target(inspect(ok, env, true, ext, loop))
	if err != nil || addr != "127.0.0.1:31000" || pw != "pw" {
		t.Fatalf("%q %q %v", addr, pw, err)
	}
	for name, c := range map[string]container.InspectResponse{
		"user redis":     inspect(map[string]string{LabelInstance: "ins_x"}, env, true, loop),
		"unmanaged":      inspect(map[string]string{LabelPlatform: Platform}, env, true, loop),
		"stopped":        inspect(ok, env, false, loop),
		"no password":    inspect(ok, []string{"A=1"}, true, loop),
		"external only":  inspect(ok, env, true, ext),
		"no binding":     inspect(ok, env, true),
		"spoofed prefix": inspect(ok, []string{"XREDIS_PASSWORD=pw"}, true, loop),
	} {
		if _, _, err := Target(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRunNeedsCommands(t *testing.T) {
	r := &Runner{}
	if _, err := r.Exec(context.Background(), &agentpb.ValkeyExec{ContainerId: "x"}); err == nil {
		t.Fatal("empty pipeline accepted")
	}
}

func TestPipelineNotSent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		closeBefore bool // the peer is gone before the write
		want        bool
	}{
		{name: "write fails: not sent", closeBefore: true, want: true},
		{name: "read fails after the write: maybe run", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := net.Pipe()
			defer a.Close()
			if tc.closeBefore {
				b.Close()
			} else {
				go func() { // read the command, then hang up without a reply
					_, _ = readCommand(bufio.NewReader(b))
					b.Close()
				}()
			}
			_, err := NewConn(context.Background(), a).Do(Args("SET", "k", "v")...)
			if err == nil || errors.Is(err, ErrNotSent) != tc.want {
				t.Fatalf("err %v, want ErrNotSent=%t", err, tc.want)
			}
		})
	}
}
