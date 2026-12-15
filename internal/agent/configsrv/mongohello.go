package configsrv

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"time"
)

// A minimal MongoDB OP_MSG hello: enough to ask a member whether it is the writable primary
// without a driver. hello needs no authentication. It runs on its own connection: a driver's
// first hello carries client metadata, which a second hello on the same connection may not.

const (
	opMsg          = 2013
	maxHelloReply  = 1 << 20
	mongoProbeWait = 2 * time.Second
)

var (
	errBSON        = errors.New("mongodb hello: malformed reply")
	helloReqBytes  = buildHelloRequest()
	bsonFixedSizes = initBSONFixedSizes()
)

func initBSONFixedSizes() [256]int8 {
	var t [256]int8
	for i := range t {
		t[i] = -1
	}
	t[0x01] = 8
	t[0x07] = 12
	t[0x08] = 1
	t[0x09] = 8
	t[0x0A] = 0
	t[0x10] = 4
	t[0x11] = 8
	t[0x12] = 8
	t[0x13] = 16
	t[0x7F] = 0
	t[0xFF] = 0
	return t
}

func helloRequest() []byte { return helloReqBytes }

func buildHelloRequest() []byte {
	var doc bytes.Buffer
	doc.Write([]byte{0, 0, 0, 0})
	doc.WriteByte(0x10) // int32
	doc.WriteString("hello\x00")
	_ = binary.Write(&doc, binary.LittleEndian, int32(1))
	doc.WriteByte(0x02) // string
	doc.WriteString("$db\x00")
	_ = binary.Write(&doc, binary.LittleEndian, int32(len("admin")+1))
	doc.WriteString("admin\x00")
	doc.WriteByte(0)
	d := doc.Bytes()
	binary.LittleEndian.PutUint32(d, uint32(len(d)))

	msg := make([]byte, 16+4+1, 16+4+1+len(d))
	binary.LittleEndian.PutUint32(msg[4:], 1) // requestID
	binary.LittleEndian.PutUint32(msg[12:], opMsg)
	msg[20] = 0 // section kind 0: body
	msg = append(msg, d...)
	binary.LittleEndian.PutUint32(msg, uint32(len(msg)))
	return msg
}

// mongoWritablePrimary sends hello on c and reports the reply's isWritablePrimary.
func mongoWritablePrimary(c net.Conn) (bool, error) {
	_ = c.SetDeadline(time.Now().Add(mongoProbeWait))
	if _, err := c.Write(helloRequest()); err != nil {
		return false, err
	}
	var hdr [16]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return false, err
	}
	n := int(binary.LittleEndian.Uint32(hdr[0:]))
	if n < 16+4+1+5 || n > maxHelloReply || binary.LittleEndian.Uint32(hdr[12:]) != opMsg {
		return false, errBSON
	}
	body := make([]byte, n-16)
	if _, err := io.ReadFull(c, body); err != nil {
		return false, err
	}
	if body[4] != 0 {
		return false, errBSON
	}
	return bsonTrue(body[5:], "isWritablePrimary")
}

// bsonTrue reports whether the top-level document d has key set to boolean true.
func bsonTrue(d []byte, key string) (bool, error) {
	if len(d) < 5 {
		return false, errBSON
	}
	end := int(binary.LittleEndian.Uint32(d))
	if end < 5 || end > len(d) {
		return false, errBSON
	}
	d = d[:end-1]
	i := 4
	for i < len(d) {
		t := d[i]
		i++
		z := bytes.IndexByte(d[i:], 0)
		if z < 0 {
			return false, errBSON
		}
		name := string(d[i : i+z])
		i += z + 1
		size, err := bsonValueSize(t, d[i:])
		if err != nil {
			return false, err
		}
		if name == key {
			return t == 0x08 && d[i] == 1, nil
		}
		i += size
	}
	return false, nil
}

func bsonValueSize(t byte, v []byte) (int, error) {
	var n int
	if fixed := bsonFixedSizes[t]; fixed >= 0 {
		n = int(fixed)
	} else {
		switch {
		case t == 0x02 || t == 0x0D || t == 0x0E: // string, JavaScript, symbol
			if len(v) < 4 {
				return 0, errBSON
			}
			n = 4 + int(binary.LittleEndian.Uint32(v))
		case t == 0x03 || t == 0x04 || t == 0x0F: // document, array, code with scope
			if len(v) < 4 {
				return 0, errBSON
			}
			n = int(binary.LittleEndian.Uint32(v))
		case t == 0x05: // binary
			if len(v) < 4 {
				return 0, errBSON
			}
			n = 5 + int(binary.LittleEndian.Uint32(v))
		case t == 0x0B: // regex: two cstrings
			a := bytes.IndexByte(v, 0)
			if a < 0 {
				return 0, errBSON
			}
			b := bytes.IndexByte(v[a+1:], 0)
			if b < 0 {
				return 0, errBSON
			}
			n = a + b + 2
		default:
			return 0, errBSON
		}
	}
	if n < 0 || n > len(v) {
		return 0, errBSON
	}
	return n, nil
}
