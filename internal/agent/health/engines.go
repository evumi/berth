package health

// Engine-aware readiness probes for database services. A database accepts TCP connections
// before it can serve them (Postgres during crash recovery, Redis while it loads its dataset)
// and Docker's port proxy accepts for it before it listens at all, so each probe speaks just
// enough of the engine's protocol to see the server's own answer. No probe needs credentials
// except Redis with requirepass (it answers NOAUTH before LOADING); none runs anything in the
// container.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agent/redact"
)

// maxReply caps what a probe reads from the server.
const maxReply = 64 << 10

func dialProbe(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error) {
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("tcp connect: %w", stripAddr(err))
	}
	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	return conn, nil
}

// readErr turns a read failure into a short detail; EOF right after connecting is the port
// proxy (or a server that is going away).
func readErr(engine string, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return fmt.Errorf("%s: connection closed before the server answered", engine)
	}
	return fmt.Errorf("%s: %w", engine, stripAddr(err))
}

// probePostgres sends a StartupMessage, like pg_isready: the server answers with an
// authentication request when it accepts connections, or SQLSTATE 57P03 (cannot_connect_now)
// while it starts up, recovers or shuts down. Any other error (unknown user, pg_hba) still means
// the server is up. Closing at the authentication request is not logged by Postgres.
func probePostgres(ctx context.Context, addr string, timeout time.Duration, _ string) error {
	conn, err := dialProbe(ctx, addr, timeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	var body bytes.Buffer
	_ = binary.Write(&body, binary.BigEndian, int32(196608)) // protocol 3.0
	for _, kv := range []string{"user", "berth_health", "database", "postgres", "application_name", "berth-health"} {
		body.WriteString(kv)
		body.WriteByte(0)
	}
	body.WriteByte(0)
	msg := binary.BigEndian.AppendUint32(nil, uint32(body.Len()+4))
	if _, err := conn.Write(append(msg, body.Bytes()...)); err != nil {
		return readErr("postgres", err)
	}
	var hdr [5]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return readErr("postgres", err)
	}
	switch hdr[0] {
	case 'R', 'v': // authentication request / protocol negotiation: accepting connections
		drainMessage(conn, hdr)
		return nil
	case 'E':
		n := int(binary.BigEndian.Uint32(hdr[1:])) - 4
		if n < 0 || n > maxReply {
			return errors.New("postgres: malformed error response")
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return readErr("postgres", err)
		}
		code, text := pgErrorFields(buf)
		if code == "57P03" {
			return fmt.Errorf("postgres: not accepting connections yet: %s", text)
		}
		return nil
	}
	return fmt.Errorf("postgres: unexpected reply %q", hdr[0])
}

// drainMessage reads what is left of the message whose 5-byte header is hdr. Closing a socket
// with unread data makes the kernel send RST, and Postgres then logs "could not receive data
// from client: Connection reset by peer" on every probe; a close after everything was read is a
// plain FIN, which it does not log. Best effort: the probe already has its answer.
func drainMessage(conn net.Conn, hdr [5]byte) {
	if n := int64(binary.BigEndian.Uint32(hdr[1:])) - 4; n > 0 && n <= maxReply {
		_, _ = io.CopyN(io.Discard, conn, n)
	}
}

// pgErrorFields extracts the SQLSTATE (C) and message (M) of an ErrorResponse body.
func pgErrorFields(b []byte) (code, msg string) {
	for len(b) > 1 && b[0] != 0 {
		typ := b[0]
		end := bytes.IndexByte(b[1:], 0)
		if end < 0 {
			break
		}
		val := string(b[1 : 1+end])
		switch typ {
		case 'C':
			code = val
		case 'M':
			msg = val
		}
		b = b[2+end:]
	}
	return code, msg
}

// probeMySQL reads the server greeting: a protocol 10 handshake packet when mysqld serves
// connections, an error packet otherwise. (The image's first-boot initialisation runs mysqld
// with networking off, so the port proxy hangs up until the real server starts.)
func probeMySQL(ctx context.Context, addr string, timeout time.Duration, _ string) error {
	conn, err := dialProbe(ctx, addr, timeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return readErr("mysql", err)
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	if n == 0 || n > maxReply {
		return errors.New("mysql: malformed greeting")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return readErr("mysql", err)
	}
	switch buf[0] {
	case 0x0a:
		return nil
	case 0xff:
		if len(buf) < 3 {
			return errors.New("mysql: error packet")
		}
		code := binary.LittleEndian.Uint16(buf[1:3])
		text := buf[3:]
		if len(text) > 0 && text[0] == '#' && len(text) >= 6 {
			text = text[6:]
		}
		return fmt.Errorf("mysql: error %d: %s", code, truncate(string(text)))
	}
	return fmt.Errorf("mysql: unexpected greeting (protocol %d)", buf[0])
}

// probeRedis sends PING (after AUTH when a password is known): +PONG is ready, -LOADING and
// other errors are not. Without the password a requirepass server answers NOAUTH, which proves
// only that it serves commands; it counts as ready.
func probeRedis(ctx context.Context, addr string, timeout time.Duration, password string) error {
	err := redisPing(ctx, addr, timeout, password)
	if err != nil && password != "" {
		// a backend that echoes the request must not get the password into the detail
		return errors.New(redact.New([]string{password}).String(err.Error()))
	}
	return err
}

func redisPing(ctx context.Context, addr string, timeout time.Duration, password string) error {
	conn, err := dialProbe(ctx, addr, timeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	var req []byte
	if password != "" {
		req = respCommand(req, "AUTH", password)
	}
	req = respCommand(req, "PING")
	if _, err := conn.Write(req); err != nil {
		return readErr("redis", err)
	}
	r := bufio.NewReaderSize(io.LimitReader(conn, maxReply), 4096)
	if password != "" {
		line, err := respLine(r)
		if err != nil {
			return readErr("redis", err)
		}
		if !strings.HasPrefix(line, "+") {
			// wrong password: the server answers, but loading cannot be told apart
			if _, err := respLine(r); err != nil {
				return readErr("redis", err)
			}
			return nil
		}
	}
	line, err := respLine(r)
	if err != nil {
		return readErr("redis", err)
	}
	switch {
	case line == "+PONG", strings.HasPrefix(line, "-NOAUTH"):
		return nil
	case strings.HasPrefix(line, "-"):
		return fmt.Errorf("redis: %s", truncate(line[1:]))
	}
	return fmt.Errorf("redis: unexpected reply %q", truncate(line))
}

func respCommand(b []byte, args ...string) []byte {
	b = append(b, '*')
	b = strconv.AppendInt(b, int64(len(args)), 10)
	b = append(b, "\r\n"...)
	for _, a := range args {
		b = append(b, '$')
		b = strconv.AppendInt(b, int64(len(a)), 10)
		b = append(b, "\r\n"...)
		b = append(b, a...)
		b = append(b, "\r\n"...)
	}
	return b
}

func respLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// probeMongo runs the hello command (allowed without authentication) over OP_MSG and wants
// ok: 1.
func probeMongo(ctx context.Context, addr string, timeout time.Duration, _ string) error {
	conn, err := dialProbe(ctx, addr, timeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	doc := bsonDoc(func(b []byte) []byte {
		b = bsonInt32(b, "hello", 1)
		return bsonString(b, "$db", "admin")
	})
	body := append([]byte{0, 0, 0, 0, 0}, doc...) // flagBits, section kind 0
	msg := make([]byte, 16, 16+len(body))
	binary.LittleEndian.PutUint32(msg[0:], uint32(16+len(body)))
	binary.LittleEndian.PutUint32(msg[4:], 1)     // requestID
	binary.LittleEndian.PutUint32(msg[12:], 2013) // OP_MSG
	if _, err := conn.Write(append(msg, body...)); err != nil {
		return readErr("mongodb", err)
	}
	var hdr [16]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return readErr("mongodb", err)
	}
	n := int(binary.LittleEndian.Uint32(hdr[0:])) - 16
	if n < 5 || n > maxReply || binary.LittleEndian.Uint32(hdr[12:]) != 2013 {
		return errors.New("mongodb: unexpected reply")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return readErr("mongodb", err)
	}
	if buf[4] != 0 {
		return errors.New("mongodb: unexpected reply section")
	}
	ok, errmsg, err := bsonOK(buf[5:])
	if err != nil {
		return fmt.Errorf("mongodb: %w", err)
	}
	if !ok {
		return fmt.Errorf("mongodb: hello failed: %s", truncate(errmsg))
	}
	return nil
}

func bsonDoc(elems func([]byte) []byte) []byte {
	b := elems(make([]byte, 4))
	b = append(b, 0)
	binary.LittleEndian.PutUint32(b, uint32(len(b)))
	return b
}

func bsonInt32(b []byte, name string, v int32) []byte {
	b = append(b, 0x10)
	b = append(b, name...)
	b = append(b, 0)
	return binary.LittleEndian.AppendUint32(b, uint32(v))
}

func bsonString(b []byte, name, v string) []byte {
	b = append(b, 0x02)
	b = append(b, name...)
	b = append(b, 0)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(v)+1))
	b = append(b, v...)
	return append(b, 0)
}

// bsonOK reads the top-level "ok" (and "errmsg") of a BSON document.
func bsonOK(doc []byte) (ok bool, errmsg string, err error) {
	if len(doc) < 5 {
		return false, "", errors.New("malformed document")
	}
	// a document is at least its length and its terminating zero
	if n := binary.LittleEndian.Uint32(doc); n < 5 || uint64(n) > uint64(len(doc)) {
		return false, "", errors.New("malformed document")
	}
	doc = doc[4:binary.LittleEndian.Uint32(doc)]
	seen := false
	for len(doc) > 0 && doc[0] != 0 {
		typ := doc[0]
		end := bytes.IndexByte(doc[1:], 0)
		if end < 0 {
			return false, "", errors.New("malformed document")
		}
		name := string(doc[1 : 1+end])
		v := doc[2+end:]
		size := -1
		switch typ {
		case 0x01, 0x09, 0x11, 0x12: // double, datetime, timestamp, int64
			size = 8
		case 0x02, 0x0D, 0x0E: // string, code, symbol
			if len(v) >= 4 {
				size = 4 + int(binary.LittleEndian.Uint32(v))
			}
		case 0x03, 0x04: // document, array
			if len(v) >= 4 {
				size = int(binary.LittleEndian.Uint32(v))
			}
		case 0x05: // binary
			if len(v) >= 4 {
				size = 5 + int(binary.LittleEndian.Uint32(v))
			}
		case 0x07: // object id
			size = 12
		case 0x08: // bool
			size = 1
		case 0x0A, 0x06, 0xFF, 0x7F: // null, undefined, min/max key
			size = 0
		case 0x10: // int32
			size = 4
		case 0x13: // decimal128
			size = 16
		}
		if size < 0 || size > len(v) {
			return false, "", fmt.Errorf("unsupported or malformed field %q", name)
		}
		val := v[:size]
		switch name {
		case "ok":
			seen = true
			switch typ {
			case 0x01:
				ok = math.Float64frombits(binary.LittleEndian.Uint64(val)) == 1
			case 0x10:
				ok = binary.LittleEndian.Uint32(val) == 1
			case 0x12:
				ok = binary.LittleEndian.Uint64(val) == 1
			case 0x08:
				ok = val[0] == 1
			}
		case "errmsg":
			if typ == 0x02 && size > 5 {
				errmsg = string(val[4 : size-1])
			}
		}
		doc = v[size:]
	}
	if !seen {
		return false, "", errors.New("reply has no ok field")
	}
	return ok, errmsg, nil
}

func truncate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}
