package health

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type secretState struct {
	*fakeState
	secrets []string
}

func (s secretState) ContainerSecrets(context.Context, string) ([]string, error) {
	return s.secrets, nil
}

// Probe details are redacted with the container's secret values before they leave the agent:
// an engine error message can quote anything the app was configured with.
func TestCheckDetailRedactsContainerSecrets(t *testing.T) {
	const secret = "s3cret-db-password"
	addr, stop := rawServer(t, mysqlPacket(append([]byte{0xff, 0x15, 0x04, '#', '2', '8', '0', '0', '0'}, "Access denied for "+secret...)))
	defer stop()
	c := &Checker{State: secretState{running(), []string{secret}}, Unit: 10 * time.Millisecond}
	res := c.Check(context.Background(), &agentpb.CheckHealth{BackendAddr: addr, Probe: "mysql", ContainerId: "c1", StartTimeoutSeconds: 5})
	if res.Healthy || strings.Contains(res.Detail, secret) || !strings.Contains(res.Detail, "***") {
		t.Fatalf("detail %q", res.Detail)
	}
}

// hostile-server fuzzing of the engine probe parsers.

// rawServer answers every connection with reply after draining what the probe sends.
func rawServer(t testing.TB, reply []byte) (string, func()) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(time.Second))
				go io.Copy(io.Discard, c)
				_, _ = c.Write(reply)
				time.Sleep(20 * time.Millisecond)
			}(c)
		}
	}()
	return ln.Addr().String(), func() { ln.Close() }
}

func callNoPanic(t *testing.T, name string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s panicked: %v", name, r)
		}
	}()
	f()
}

// A document whose declared length is shorter than a document (0..4) is malformed, never a
// slice panic. Reachable from probeMongo with any OP_MSG reply declaring such a length.
func TestBSONShortDeclaredLength(t *testing.T) {
	for _, n := range []uint32{0, 1, 2, 3, 4} {
		doc := []byte{0, 0, 0, 0, 0}
		binary.LittleEndian.PutUint32(doc, n)
		callNoPanic(t, "bsonOK", func() {
			if _, _, err := bsonOK(doc); err == nil {
				t.Errorf("declared length %d accepted", n)
			}
		})
	}
}

// TestMongoProbeHostileReply drives the full probe against a server sending that reply.
func TestMongoProbeHostileReply(t *testing.T) {
	addr, stop := rawServer(t, mongoReply([]byte{0, 0, 0, 0, 0}))
	defer stop()
	callNoPanic(t, "probeMongo", func() { _ = probeMongo(context.Background(), addr, time.Second, "") })
}

func FuzzBSONOK(f *testing.F) {
	f.Add([]byte{5, 0, 0, 0, 0})
	f.Add(bsonDoc(func(b []byte) []byte { return bsonDouble(b, "ok", 1) }))
	f.Add(bsonDoc(func(b []byte) []byte { return bsonString(bsonInt32(b, "ok", 0), "errmsg", "x") }))
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _, _ = bsonOK(b)
	})
}

func FuzzPgErrorFields(f *testing.F) {
	f.Add([]byte("SFATAL\x00C57P03\x00Mx\x00\x00"))
	f.Fuzz(func(t *testing.T, b []byte) { _, _ = pgErrorFields(b) })
}

// fuzzProbe runs probe against one listener whose reply changes per input. Under plain
// `go test` only the seeds run.
func fuzzProbe(f *testing.F, seeds [][]byte, probe func(ctx context.Context, addr string, timeout time.Duration, pw string) error, pw string) {
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		addr, stop := rawServer(t, b)
		defer stop()
		_ = probe(context.Background(), addr, 300*time.Millisecond, pw)
	})
}

func FuzzMongoProbe(f *testing.F) {
	fuzzProbe(f, [][]byte{
		mongoReply(bsonDoc(func(b []byte) []byte { return bsonDouble(b, "ok", 1) })),
		mongoReply([]byte{0, 0, 0, 0, 0}),
		mongoReply([]byte{4, 0, 0, 0, 0}),
	}, probeMongo, "")
}

func FuzzPostgresProbe(f *testing.F) {
	fuzzProbe(f, [][]byte{pgError("57P03", "starting"), pgAuthSASL}, probePostgres, "")
}

func FuzzMySQLProbe(f *testing.F) {
	fuzzProbe(f, [][]byte{mysqlPacket([]byte{0x0a, '8', 0}), mysqlPacket([]byte{0xff, 1, 2, '#', 'H', 'Y', '0', '0', '0', 'x'})}, probeMySQL, "")
}

func FuzzRedisProbe(f *testing.F) {
	fuzzProbe(f, [][]byte{[]byte("+OK\r\n+PONG\r\n"), []byte("-LOADING x\r\n")}, probeRedis, "s3cret-pw")
}

// TestRedisErrorNeverEchoesPassword: a backend that echoes the request must not get the
// password into the detail (the detail is shown on the deployment timeline unredacted).
func TestRedisErrorNeverEchoesPassword(t *testing.T) {
	const pw = "hunter2-very-secret"
	for _, reply := range []string{
		"+OK\r\n-ERR AUTH " + pw + "\r\n", // error line carrying the password
		"+OK\r\n" + pw + "\r\n",
	} {
		addr, stop := rawServer(t, []byte(reply))
		err := probeRedis(context.Background(), addr, time.Second, pw)
		stop()
		if err != nil && strings.Contains(err.Error(), pw) {
			t.Errorf("probe detail leaks the password: %v", err)
		}
	}
}
