package health

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// Fake engine servers: each answers connection n with a scripted reply, so a test can walk a
// server from "starting" to "ready".

func pgServer(replies func(n int) []byte) func(int, net.Conn) {
	return func(n int, c net.Conn) {
		defer c.Close()
		var l [4]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return
		}
		body := make([]byte, binary.BigEndian.Uint32(l[:])-4)
		if _, err := io.ReadFull(c, body); err != nil || binary.BigEndian.Uint32(body) != 196608 {
			return
		}
		if r := replies(n); r != nil {
			c.Write(r)
			hold(c)
		}
	}
}

func pgError(code, msg string) []byte {
	var f bytes.Buffer
	f.WriteString("SFATAL\x00C" + code + "\x00M" + msg + "\x00\x00")
	return append(append([]byte{'E'}, binary.BigEndian.AppendUint32(nil, uint32(f.Len()+4))...), f.Bytes()...)
}

var pgAuthSASL = []byte{'R', 0, 0, 0, 23, 0, 0, 0, 10, 'S', 'C', 'R', 'A', 'M', '-', 'S', 'H', 'A', '-', '2', '5', '6', 0, 0}

func mysqlPacket(payload []byte) []byte {
	n := len(payload)
	return append([]byte{byte(n), byte(n >> 8), byte(n >> 16), 0}, payload...)
}

func mongoReply(doc []byte) []byte {
	body := append([]byte{0, 0, 0, 0, 0}, doc...)
	msg := make([]byte, 16)
	binary.LittleEndian.PutUint32(msg[0:], uint32(16+len(body)))
	binary.LittleEndian.PutUint32(msg[8:], 1)
	binary.LittleEndian.PutUint32(msg[12:], 2013)
	return append(msg, body...)
}

func bsonDouble(b []byte, name string, v float64) []byte {
	b = append(b, 0x01)
	b = append(b, name...)
	b = append(b, 0)
	return binary.LittleEndian.AppendUint64(b, math.Float64bits(v))
}

func mongoServer(t *testing.T, replies func(n int) []byte) func(int, net.Conn) {
	return func(n int, c net.Conn) {
		defer c.Close()
		var hdr [16]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return
		}
		body := make([]byte, binary.LittleEndian.Uint32(hdr[:])-16)
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}
		if binary.LittleEndian.Uint32(hdr[12:]) != 2013 || !bytes.Contains(body, []byte("hello\x00")) || !bytes.Contains(body, []byte("admin")) {
			t.Errorf("unexpected request %q", body)
			return
		}
		if r := replies(n); r != nil {
			c.Write(r)
		}
	}
}

// redisServer answers RESP commands; reply gets the connection number and the command words.
func redisServer(t *testing.T, reply func(n int, cmd []string) string) func(int, net.Conn) {
	return func(n int, c net.Conn) {
		defer c.Close()
		r := bufio.NewReader(c)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if !strings.HasPrefix(line, "*") {
				t.Errorf("inline command %q", line)
				return
			}
			var cmd []string
			for i := 0; i < int(line[1]-'0'); i++ {
				if _, err := r.ReadString('\n'); err != nil { // $len
					return
				}
				arg, err := r.ReadString('\n')
				if err != nil {
					return
				}
				cmd = append(cmd, strings.TrimRight(arg, "\r\n"))
			}
			c.Write([]byte(reply(n, cmd) + "\r\n"))
		}
	}
}

func TestEngineProbes(t *testing.T) {
	ok := func(doc func([]byte) []byte) []byte { return mongoReply(bsonDoc(doc)) }
	tests := []struct {
		name    string
		probe   string
		handle  func(t *testing.T) func(int, net.Conn)
		env     map[string]string
		pwEnv   string
		healthy bool
		detail  string
	}{
		{name: "postgres starting then ready", probe: "postgres", handle: func(*testing.T) func(int, net.Conn) {
			return pgServer(func(n int) []byte {
				if n < 2 {
					return pgError("57P03", "the database system is starting up")
				}
				return pgAuthSASL
			})
		}, healthy: true, detail: "healthy after 4 probes"},
		{name: "postgres recovering", probe: "postgres", handle: func(*testing.T) func(int, net.Conn) {
			return pgServer(func(int) []byte { return pgError("57P03", "the database system is not yet accepting connections") })
		}, detail: "not yet accepting connections"},
		{name: "postgres rejects the user: up", probe: "postgres", handle: func(*testing.T) func(int, net.Conn) {
			return pgServer(func(int) []byte { return pgError("28000", "no pg_hba.conf entry") })
		}, healthy: true},
		{name: "postgres behind a proxy without backend", probe: "postgres", handle: func(*testing.T) func(int, net.Conn) {
			return func(_ int, c net.Conn) { c.Close() }
		}, detail: "connection closed before the server answered"},

		{name: "mysql init then ready", probe: "mysql", handle: func(*testing.T) func(int, net.Conn) {
			return func(n int, c net.Conn) {
				if n < 2 {
					c.Close() // init runs with networking off: only the port proxy answers
					return
				}
				c.Write(mysqlPacket(append([]byte{0x0a}, "8.4.13\x00"...)))
				hold(c)
			}
		}, healthy: true, detail: "healthy after 4 probes"},
		{name: "mysql error greeting", probe: "mysql", handle: func(*testing.T) func(int, net.Conn) {
			return func(_ int, c net.Conn) {
				c.Write(mysqlPacket(append([]byte{0xff, 0x69, 0x04}, "Host is blocked"...)))
				c.Close()
			}
		}, detail: "mysql: error 1129: Host is blocked"},

		{name: "redis loading then ready, with AUTH", probe: "redis", env: map[string]string{"REDIS_PASSWORD": "s3cret"}, pwEnv: "REDIS_PASSWORD",
			handle: func(t *testing.T) func(int, net.Conn) {
				return redisServer(t, func(n int, cmd []string) string {
					switch {
					case cmd[0] == "AUTH" && len(cmd) == 2 && cmd[1] == "s3cret":
						return "+OK"
					case cmd[0] == "AUTH":
						t.Errorf("auth %q", cmd)
						return "-WRONGPASS invalid username-password pair"
					case cmd[0] == "PING" && n < 2:
						return "-LOADING Redis is loading the dataset in memory"
					case cmd[0] == "PING":
						return "+PONG"
					}
					return "-ERR unknown"
				})
			}, healthy: true, detail: "healthy after 4 probes"},
		{name: "redis loading", probe: "redis", env: map[string]string{"REDIS_PASSWORD": "s3cret"}, pwEnv: "REDIS_PASSWORD",
			handle: func(t *testing.T) func(int, net.Conn) {
				return redisServer(t, func(_ int, cmd []string) string {
					if cmd[0] == "AUTH" {
						return "+OK"
					}
					return "-LOADING Redis is loading the dataset in memory"
				})
			}, detail: "redis: LOADING"},
		{name: "redis requirepass without a password: NOAUTH counts", probe: "redis", handle: func(t *testing.T) func(int, net.Conn) {
			return redisServer(t, func(_ int, cmd []string) string {
				if cmd[0] != "PING" {
					t.Errorf("command %q without a password", cmd)
				}
				return "-NOAUTH Authentication required."
			})
		}, healthy: true},

		{name: "mongodb not ok then ok", probe: "mongodb", handle: func(t *testing.T) func(int, net.Conn) {
			return mongoServer(t, func(n int) []byte {
				if n < 2 {
					return ok(func(b []byte) []byte {
						b = bsonString(b, "errmsg", "node is recovering")
						return bsonDouble(b, "ok", 0)
					})
				}
				return ok(func(b []byte) []byte {
					b = append(b, 0x08)
					b = append(b, "isWritablePrimary\x00"...)
					b = append(b, 1)
					b = bsonInt32(b, "maxWireVersion", 25)
					return bsonDouble(b, "ok", 1)
				})
			})
		}, healthy: true, detail: "healthy after 4 probes"},
		{name: "mongodb recovering", probe: "mongodb", handle: func(t *testing.T) func(int, net.Conn) {
			return mongoServer(t, func(int) []byte {
				return ok(func(b []byte) []byte {
					b = bsonDouble(b, "ok", 0)
					return bsonString(b, "errmsg", "node is recovering")
				})
			})
		}, detail: "hello failed: node is recovering"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr := serve(t, tt.handle(t))
			st := running()
			st.env = tt.env
			res := (&Checker{State: st, Unit: 10 * time.Millisecond}).Check(context.Background(), &agentpb.CheckHealth{
				BackendAddr: addr, Probe: tt.probe, ProbePasswordEnv: tt.pwEnv, ContainerId: "c1",
				IntervalSeconds: 1, TimeoutSeconds: 100, HealthyThreshold: 2, StartTimeoutSeconds: 100,
			})
			if res.Healthy != tt.healthy || !strings.Contains(res.Detail, tt.detail) {
				t.Fatalf("got %+v", res)
			}
			if strings.Contains(res.Detail, "s3cret") {
				t.Fatal("password in the detail")
			}
		})
	}
}

func TestBSONOK(t *testing.T) {
	tests := []struct {
		name string
		doc  []byte
		ok   bool
		err  bool
	}{
		{"double 1", bsonDoc(func(b []byte) []byte { return bsonDouble(b, "ok", 1) }), true, false},
		{"int32 1 after nested doc", bsonDoc(func(b []byte) []byte {
			b = append(b, 0x03)
			b = append(b, "topologyVersion\x00"...)
			b = append(b, bsonDoc(func(b []byte) []byte { return bsonInt32(b, "counter", 0) })...)
			return bsonInt32(b, "ok", 1)
		}), true, false},
		{"double 0", bsonDoc(func(b []byte) []byte { return bsonDouble(b, "ok", 0) }), false, false},
		{"no ok", bsonDoc(func(b []byte) []byte { return bsonInt32(b, "n", 1) }), false, true},
		{"truncated", []byte{50, 0, 0, 0, 0x10, 'o'}, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, _, err := bsonOK(tt.doc)
			if ok != tt.ok || (err != nil) != tt.err {
				t.Fatalf("ok=%v err=%v", ok, err)
			}
		})
	}
}

// The probe reads the whole authentication request before it closes. Closing with unread data
// is an RST, which Postgres logs ("could not receive data from client: Connection reset by
// peer") on every probe; a FIN reads as a plain EOF.
func TestProbePostgresClosesWithoutReset(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- err
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		var l [4]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			got <- err
			return
		}
		_, _ = io.CopyN(io.Discard, c, int64(binary.BigEndian.Uint32(l[:]))-4)
		// AuthenticationSASL: 'R', length 23, mechanism 10, "SCRAM-SHA-256", two NULs.
		msg := append([]byte{'R', 0, 0, 0, 23, 0, 0, 0, 10}, "SCRAM-SHA-256\x00\x00"...)
		_, _ = c.Write(msg)
		_, err = c.Read(make([]byte, 1))
		got <- err
	}()
	if err := probePostgres(context.Background(), ln.Addr().String(), 2*time.Second, ""); err != nil {
		t.Fatal(err)
	}
	if err := <-got; err != io.EOF {
		t.Fatalf("server saw %v after the probe, want a clean EOF", err)
	}
}
