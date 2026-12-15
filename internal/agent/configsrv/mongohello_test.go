package configsrv

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type bsonField struct {
	key string
	val any
}

func bsonDoc(fields ...bsonField) []byte {
	var b bytes.Buffer
	b.Write([]byte{0, 0, 0, 0})
	for _, f := range fields {
		switch v := f.val.(type) {
		case bool:
			b.WriteByte(0x08)
			b.WriteString(f.key + "\x00")
			if v {
				b.WriteByte(1)
			} else {
				b.WriteByte(0)
			}
		case int32:
			b.WriteByte(0x10)
			b.WriteString(f.key + "\x00")
			_ = binary.Write(&b, binary.LittleEndian, v)
		case float64:
			b.WriteByte(0x01)
			b.WriteString(f.key + "\x00")
			_ = binary.Write(&b, binary.LittleEndian, math.Float64bits(v))
		case string:
			b.WriteByte(0x02)
			b.WriteString(f.key + "\x00")
			_ = binary.Write(&b, binary.LittleEndian, int32(len(v)+1))
			b.WriteString(v + "\x00")
		case []byte: // embedded document
			b.WriteByte(0x03)
			b.WriteString(f.key + "\x00")
			b.Write(v)
		}
	}
	b.WriteByte(0)
	d := b.Bytes()
	binary.LittleEndian.PutUint32(d, uint32(len(d)))
	return d
}

func opMsgReply(doc []byte) []byte {
	msg := make([]byte, 21, 21+len(doc))
	binary.LittleEndian.PutUint32(msg[8:], 1)
	binary.LittleEndian.PutUint32(msg[12:], opMsg)
	msg = append(msg, doc...)
	binary.LittleEndian.PutUint32(msg, uint32(len(msg)))
	return msg
}

// fakeMongoMember answers every OP_MSG with a hello reply; primary can change at any time (an
// election the panel has not seen).
type fakeMongoMember struct {
	ln      net.Listener
	name    string
	primary atomic.Bool
}

func newFakeMongoMember(t *testing.T, name string, primary bool) *fakeMongoMember {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	m := &fakeMongoMember{ln: ln, name: name}
	m.primary.Store(primary)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go m.serve(c)
		}
	}()
	return m
}

func (m *fakeMongoMember) serve(c net.Conn) {
	defer c.Close()
	for {
		var hdr [16]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return
		}
		n := int(binary.LittleEndian.Uint32(hdr[:]))
		if n < 16 || n > 1<<20 {
			return
		}
		if _, err := io.CopyN(io.Discard, c, int64(n-16)); err != nil {
			return
		}
		doc := bsonDoc(
			bsonField{"topologyVersion", bsonDoc(bsonField{"counter", int32(3)})},
			bsonField{"setName", "rs0"},
			bsonField{"me", m.name},
			bsonField{"isWritablePrimary", m.primary.Load()},
			bsonField{"secondary", !m.primary.Load()},
			bsonField{"maxWireVersion", int32(21)},
			bsonField{"ok", 1.0},
		)
		if _, err := c.Write(opMsgReply(doc)); err != nil {
			return
		}
	}
}

func (m *fakeMongoMember) addr() string { return m.ln.Addr().String() }

// helloThrough sends hello through the gateway and returns the answering member's name.
func helloThrough(t *testing.T, port int) string {
	t.Helper()
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	must(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(helloRequest()); err != nil {
		t.Fatal(err)
	}
	var hdr [16]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return "" // closed: no member was forwarded to
	}
	body := make([]byte, int(binary.LittleEndian.Uint32(hdr[:]))-16)
	if _, err := io.ReadFull(c, body); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if bytes.Contains(body, []byte("me\x00\x02\x00\x00\x00"+name+"\x00")) {
			return name
		}
	}
	t.Fatalf("unknown reply %q", body)
	return ""
}

// The gateway follows an election the panel has not seen: it forwards only to the member that
// reports itself the writable primary, never to a former primary that is now a secondary.
func TestDatabaseGatewayMongoPrimaryOnly(t *testing.T) {
	ctx := context.Background()
	a := newFakeMongoMember(t, "a", true)
	b := newFakeMongoMember(t, "b", false)
	s, _ := newDBServer(t, nil)
	var nowNS atomic.Int64
	nowNS.Store(time.Now().UnixNano())
	s.cfg.Now = func() time.Time { return time.Unix(0, nowNS.Load()) }
	port := freePort(t)
	route := dbRouteTo(port, "env_resources_prj", a.addr(), b.addr())
	route.WritablePrimaryOnly = true
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra", route)}}))
	if got := helloThrough(t, port); got != "a" {
		t.Fatalf("forwarded to %q, want the primary a", got)
	}
	// Election: a steps down, b takes over; the panel's config is unchanged.
	a.primary.Store(false)
	b.primary.Store(true)
	nowNS.Add(int64(mongoPrimaryTTL + time.Millisecond))
	if got := helloThrough(t, port); got != "b" {
		t.Fatalf("forwarded to %q after the election, want b", got)
	}
	// No primary (an election under way): nothing is forwarded.
	b.primary.Store(false)
	nowNS.Add(int64(mongoPrimaryTTL + time.Millisecond))
	if got := helloThrough(t, port); got != "" {
		t.Fatalf("forwarded to secondary %q", got)
	}
	// Without the flag (proxies, single copies) the first reachable backend is used as before.
	plain := dbRouteTo(port, "env_resources_prj", a.addr(), b.addr())
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra", plain)}}))
	if got := helloThrough(t, port); got != "a" {
		t.Fatalf("plain route forwarded to %q", got)
	}
}

func TestBSONTrue(t *testing.T) {
	doc := bsonDoc(bsonField{"x", "y"}, bsonField{"n", bsonDoc(bsonField{"isWritablePrimary", true})},
		bsonField{"isWritablePrimary", true}, bsonField{"ok", 1.0})
	if ok, err := bsonTrue(doc, "isWritablePrimary"); !ok || err != nil {
		t.Fatalf("true: %v %v", ok, err)
	}
	// Only the top level counts.
	nested := bsonDoc(bsonField{"n", bsonDoc(bsonField{"isWritablePrimary", true})})
	if ok, err := bsonTrue(nested, "isWritablePrimary"); ok || err != nil {
		t.Fatalf("nested: %v %v", ok, err)
	}
	if ok, _ := bsonTrue(bsonDoc(bsonField{"isWritablePrimary", int32(1)}), "isWritablePrimary"); ok {
		t.Fatal("a non-boolean counted as true")
	}
	// Truncated or lying documents are errors, never true, never a panic.
	for i := range doc {
		if ok, _ := bsonTrue(doc[:i], "isWritablePrimary"); ok && i < len(doc)-1 {
			t.Fatalf("truncated at %d reported true", i)
		}
	}
	bad := append([]byte(nil), doc...)
	binary.LittleEndian.PutUint32(bad[7:], 1<<30) // "x"'s string length: after size, type and "x\0"
	if _, err := bsonTrue(bad, "isWritablePrimary"); err == nil {
		t.Fatal("oversized string accepted")
	}
}
