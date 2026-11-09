//go:build linux

package vip

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// wire spells out expected bytes field by field, independent of the encoder.
type wire struct{ b []byte }

func (w *wire) u8(v ...uint8) *wire { w.b = append(w.b, v...); return w }
func (w *wire) u16(v uint16) *wire  { w.b = binary.NativeEndian.AppendUint16(w.b, v); return w }
func (w *wire) u32(v uint32) *wire  { w.b = binary.NativeEndian.AppendUint32(w.b, v); return w }

func TestRequestLayout(t *testing.T) {
	vip := netip.MustParseAddr("198.18.3.4")
	tests := []struct {
		name string
		got  []byte
		want []byte
	}{
		{
			name: "create dummy",
			got:  newDummyLinkReq(7, "bvt0"),
			want: (&wire{}).
				u32(16+16+12+16).u16(unix.RTM_NEWLINK).
				u16(unix.NLM_F_REQUEST|unix.NLM_F_ACK|unix.NLM_F_CREATE|unix.NLM_F_EXCL).
				u32(7).u32(0).
				u8(unix.AF_UNSPEC, 0).u16(0).u32(0).u32(0).u32(0). // ifinfomsg
				u16(4+5).u16(unix.IFLA_IFNAME).u8('b', 'v', 't', '0', 0).u8(0, 0, 0).
				u16(4+12).u16(unix.IFLA_LINKINFO|unix.NLA_F_NESTED).
				u16(4+5).u16(unix.IFLA_INFO_KIND).u8('d', 'u', 'm', 'm', 'y').u8(0, 0, 0).b,
		},
		{
			name: "set up",
			got:  setLinkUpReq(8, 42),
			want: (&wire{}).
				u32(32).u16(unix.RTM_NEWLINK).u16(unix.NLM_F_REQUEST|unix.NLM_F_ACK).u32(8).u32(0).
				u8(unix.AF_UNSPEC, 0).u16(0).u32(42).u32(unix.IFF_UP).u32(unix.IFF_UP).b,
		},
		{
			name: "add address",
			got:  addrReq(9, unix.RTM_NEWADDR, 42, vip),
			want: (&wire{}).
				u32(16+8+8+8).u16(unix.RTM_NEWADDR).
				u16(unix.NLM_F_REQUEST|unix.NLM_F_ACK|unix.NLM_F_CREATE|unix.NLM_F_EXCL).
				u32(9).u32(0).
				u8(unix.AF_INET, 32, 0, unix.RT_SCOPE_UNIVERSE).u32(42).
				u16(8).u16(unix.IFA_LOCAL).u8(198, 18, 3, 4).
				u16(8).u16(unix.IFA_ADDRESS).u8(198, 18, 3, 4).b,
		},
		{
			name: "delete address",
			got:  addrReq(10, unix.RTM_DELADDR, 42, vip),
			want: (&wire{}).
				u32(40).u16(unix.RTM_DELADDR).u16(unix.NLM_F_REQUEST|unix.NLM_F_ACK).u32(10).u32(0).
				u8(unix.AF_INET, 32, 0, unix.RT_SCOPE_UNIVERSE).u32(42).
				u16(8).u16(unix.IFA_LOCAL).u8(198, 18, 3, 4).
				u16(8).u16(unix.IFA_ADDRESS).u8(198, 18, 3, 4).b,
		},
		{
			name: "dump addresses",
			got:  getAddrReq(11),
			want: (&wire{}).
				u32(24).u16(unix.RTM_GETADDR).u16(unix.NLM_F_REQUEST|unix.NLM_F_DUMP).u32(11).u32(0).
				u8(unix.AF_INET, 0, 0, 0).u32(0).b,
		},
		{
			name: "delete link",
			got:  delLinkReq(12, "bvt0"),
			want: (&wire{}).
				u32(16+16+12).u16(unix.RTM_DELLINK).u16(unix.NLM_F_REQUEST|unix.NLM_F_ACK).
				u32(12).u32(0).
				u8(unix.AF_UNSPEC, 0).u16(0).u32(0).u32(0).u32(0).
				u16(4+5).u16(unix.IFLA_IFNAME).u8('b', 'v', 't', '0', 0).u8(0, 0, 0).b,
		},
	}
	for _, tt := range tests {
		if !bytes.Equal(tt.got, tt.want) {
			t.Errorf("%s:\n got % x\nwant % x", tt.name, tt.got, tt.want)
		}
	}
}

func negErrno(e unix.Errno) uint32 { return uint32(-int32(e)) }

func errMsg(seq uint32, code int32) []byte {
	// NLMSG_ERROR carries the errno and then the offending request's header.
	return (&wire{}).
		u32(16 + 4 + 16).u16(unix.NLMSG_ERROR).u16(0).u32(seq).u32(0).
		u32(uint32(code)).
		u32(16).u16(unix.RTM_NEWADDR).u16(0).u32(seq).u32(0).b
}

func addrMsg(seq uint32, family uint8, index uint32, attrs ...[]byte) []byte {
	body := (&wire{}).u8(family, 32, 0, 0).u32(index).b
	for _, a := range attrs {
		body = append(body, a...)
	}
	return append((&wire{}).u32(uint32(16+len(body))).u16(unix.RTM_NEWADDR).
		u16(unix.NLM_F_MULTI).u32(seq).u32(0).b, body...)
}

func ip4Attr(typ uint16, a, b, c, d uint8) []byte {
	return (&wire{}).u16(8).u16(typ).u8(a, b, c, d).b
}

func TestAckResult(t *testing.T) {
	tests := []struct {
		name     string
		datagram []byte
		seq      uint32
		done     bool
		want     error
	}{
		{"ack", errMsg(5, 0), 5, true, nil},
		{"eexist", errMsg(5, -int32(unix.EEXIST)), 5, true, unix.EEXIST},
		{"eperm", errMsg(5, -int32(unix.EPERM)), 5, true, unix.EPERM},
		{"other seq", errMsg(4, -int32(unix.EPERM)), 5, false, nil},
		{"not an error message", addrMsg(5, unix.AF_INET, 1), 5, false, nil},
	}
	for _, tt := range tests {
		msgs, err := parseMsgs(tt.datagram)
		if err != nil {
			t.Fatalf("%s: parse: %v", tt.name, err)
		}
		done, err := ackResult(msgs, tt.seq)
		if done != tt.done || !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
			t.Errorf("%s: got (%v, %v), want (%v, %v)", tt.name, done, err, tt.done, tt.want)
		}
	}
}

func TestParseMsgsRejectsBadLength(t *testing.T) {
	for _, b := range [][]byte{
		(&wire{}).u32(8).u16(0).u16(0).u32(0).u32(0).b,   // shorter than a header
		(&wire{}).u32(100).u16(0).u16(0).u32(0).u32(0).b, // longer than the datagram
	} {
		if _, err := parseMsgs(b); err == nil {
			t.Errorf("parseMsgs(% x) accepted a bad length", b)
		}
	}
}

func TestAddrDump(t *testing.T) {
	const seq = 3
	var datagram []byte
	datagram = append(datagram, addrMsg(seq, unix.AF_INET, 42,
		ip4Attr(unix.IFA_ADDRESS, 198, 18, 0, 9), ip4Attr(unix.IFA_LOCAL, 198, 18, 0, 9))...)
	// IFA_ADDRESS only (no IFA_LOCAL) still counts.
	datagram = append(datagram, addrMsg(seq, unix.AF_INET, 42, ip4Attr(unix.IFA_ADDRESS, 198, 18, 0, 2))...)
	// Duplicate, another link, another family and another request are all ignored.
	datagram = append(datagram, addrMsg(seq, unix.AF_INET, 42, ip4Attr(unix.IFA_LOCAL, 198, 18, 0, 9))...)
	datagram = append(datagram, addrMsg(seq, unix.AF_INET, 7, ip4Attr(unix.IFA_LOCAL, 10, 0, 0, 1))...)
	datagram = append(datagram, addrMsg(seq, unix.AF_INET6, 42)...)
	datagram = append(datagram, addrMsg(seq+1, unix.AF_INET, 42, ip4Attr(unix.IFA_LOCAL, 1, 1, 1, 1))...)
	datagram = append(datagram, (&wire{}).u32(20).u16(unix.NLMSG_DONE).u16(unix.NLM_F_MULTI).u32(seq).u32(0).u32(0).b...)

	msgs, err := parseMsgs(datagram)
	if err != nil {
		t.Fatal(err)
	}
	var collected []nlMsg
	done, err := dumpCollect(&collected, msgs, seq)
	if !done || err != nil {
		t.Fatalf("dumpCollect = (%v, %v), want (true, nil)", done, err)
	}
	got := parseAddrDump(collected, 42)
	want := []netip.Addr{netip.MustParseAddr("198.18.0.2"), netip.MustParseAddr("198.18.0.9")}
	if !slices.Equal(got, want) {
		t.Fatalf("addrs = %v, want %v", got, want)
	}
}

func TestDumpErrors(t *testing.T) {
	tests := []struct {
		name     string
		datagram []byte
	}{
		{"done with errno", (&wire{}).u32(20).u16(unix.NLMSG_DONE).u16(0).u32(1).u32(0).u32(negErrno(unix.EPERM)).b},
		{"error message", errMsg(1, -int32(unix.EINVAL))},
		{"interrupted", (&wire{}).u32(24).u16(unix.RTM_NEWADDR).u16(unix.NLM_F_MULTI|unix.NLM_F_DUMP_INTR).
			u32(1).u32(0).u8(unix.AF_INET, 32, 0, 0).u32(42).b},
	}
	for _, tt := range tests {
		msgs, err := parseMsgs(tt.datagram)
		if err != nil {
			t.Fatal(err)
		}
		var out []nlMsg
		if done, err := dumpCollect(&out, msgs, 1); !done || err == nil {
			t.Errorf("%s: got (%v, %v), want an error", tt.name, done, err)
		}
	}
}

// TestNetlinkLink changes real interfaces, so it runs only as root inside a throwaway network
// namespace (a privileged test container), never on a developer's host.
func TestNetlinkLink(t *testing.T) {
	if os.Getenv("BERTH_TEST_VIP_NETNS") != "1" || os.Geteuid() != 0 {
		t.Skip("set BERTH_TEST_VIP_NETNS=1 and run as root in a throwaway netns")
	}
	const name = "bvt0"
	l, err := NewNetlink(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := deleteLink(name); err != nil {
			t.Errorf("delete link: %v", err)
		}
	})
	for range 2 { // second Ensure finds the link already there
		if err := l.Ensure(); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
	}
	a1, a2 := netip.MustParseAddr("198.18.0.1"), netip.MustParseAddr("198.18.7.200")
	for _, a := range []netip.Addr{a2, a1, a1} {
		if err := l.Add(a); err != nil {
			t.Fatalf("Add(%s): %v", a, err)
		}
	}
	got, err := l.Addrs()
	if err != nil {
		t.Fatal(err)
	}
	if want := []netip.Addr{a1, a2}; !slices.Equal(got, want) {
		t.Fatalf("Addrs = %v, want %v", got, want)
	}
	for _, a := range []netip.Addr{a1, a1} {
		if err := l.Del(a); err != nil {
			t.Fatalf("Del(%s): %v", a, err)
		}
	}
	got, err = l.Addrs()
	if err != nil {
		t.Fatal(err)
	}
	if want := []netip.Addr{a2}; !slices.Equal(got, want) {
		t.Fatalf("Addrs after Del = %v, want %v", got, want)
	}
	if err := l.Del(a2); err != nil {
		t.Fatal(err)
	}
}

func deleteLink(name string) error {
	return nlAck(func(seq uint32) []byte { return delLinkReq(seq, name) })
}
