//go:build linux

package vip

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const (
	nlRecvTimeout = 5 * time.Second
	nlRecvBuf     = 1 << 16
	// A dump of one dummy link's addresses is a handful of datagrams; this only stops a
	// misbehaving peer from keeping us reading forever.
	nlMaxReads = 4096
)

var nlSeq atomic.Uint32

type netlinkLink struct{ name string }

// NewNetlink manages the dummy interface name over rtnetlink.
func NewNetlink(name string) (Link, error) {
	if err := validLinkName(name); err != nil {
		return nil, err
	}
	return &netlinkLink{name: name}, nil
}

func (l *netlinkLink) Ensure() error {
	err := nlAck(func(seq uint32) []byte { return newDummyLinkReq(seq, l.name) })
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("vip: create link %s: %w", l.name, err)
	}
	idx, err := l.index()
	if err != nil {
		return err
	}
	if err := nlAck(func(seq uint32) []byte { return setLinkUpReq(seq, idx) }); err != nil {
		return fmt.Errorf("vip: set link %s up: %w", l.name, err)
	}
	return nil
}

func (l *netlinkLink) Addrs() ([]netip.Addr, error) {
	idx, err := l.index()
	if err != nil {
		return nil, err
	}
	msgs, err := nlDump(func(seq uint32) []byte { return getAddrReq(seq) })
	if err != nil {
		return nil, fmt.Errorf("vip: list addresses of %s: %w", l.name, err)
	}
	return parseAddrDump(msgs, idx), nil
}

func (l *netlinkLink) Add(a netip.Addr) error {
	if err := checkAddr(a); err != nil {
		return err
	}
	idx, err := l.index()
	if err != nil {
		return err
	}
	err = nlAck(func(seq uint32) []byte { return addrReq(seq, unix.RTM_NEWADDR, idx, a) })
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("vip: add %s to %s: %w", a, l.name, err)
	}
	return nil
}

func (l *netlinkLink) Del(a netip.Addr) error {
	if err := checkAddr(a); err != nil {
		return err
	}
	idx, err := l.index()
	if err != nil {
		return err
	}
	err = nlAck(func(seq uint32) []byte { return addrReq(seq, unix.RTM_DELADDR, idx, a) })
	if err != nil && !errors.Is(err, unix.EADDRNOTAVAIL) && !errors.Is(err, unix.ENOENT) &&
		!errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("vip: delete %s from %s: %w", a, l.name, err)
	}
	return nil
}

// index is looked up per operation because the link may have been recreated under us.
func (l *netlinkLink) index() (int32, error) {
	ifi, err := net.InterfaceByName(l.name)
	if err != nil {
		return 0, fmt.Errorf("vip: link %s: %w", l.name, err)
	}
	return int32(ifi.Index), nil
}

// --- request encoding (pure, so the byte layout is testable without privileges) ---

type nlAttr struct {
	typ  uint16
	data []byte
}

func nlAlign(n int) int { return (n + unix.NLMSG_ALIGNTO - 1) &^ (unix.NLMSG_ALIGNTO - 1) }

func encodeAttrs(attrs []nlAttr) []byte {
	var b []byte
	for _, a := range attrs {
		l := unix.SizeofRtAttr + len(a.data)
		hdr := make([]byte, unix.SizeofRtAttr)
		binary.NativeEndian.PutUint16(hdr[0:2], uint16(l))
		binary.NativeEndian.PutUint16(hdr[2:4], a.typ)
		b = append(b, hdr...)
		b = append(b, a.data...)
		b = append(b, make([]byte, nlAlign(l)-l)...)
	}
	return b
}

func encodeMsg(typ, flags uint16, seq uint32, body []byte) []byte {
	b := make([]byte, unix.SizeofNlMsghdr, unix.SizeofNlMsghdr+len(body))
	binary.NativeEndian.PutUint32(b[0:4], uint32(unix.SizeofNlMsghdr+len(body)))
	binary.NativeEndian.PutUint16(b[4:6], typ)
	binary.NativeEndian.PutUint16(b[6:8], flags)
	binary.NativeEndian.PutUint32(b[8:12], seq)
	// nlmsg_pid 0: the kernel fills in our port id.
	return append(b, body...)
}

func ifInfo(index int32, flags, change uint32) []byte {
	b := make([]byte, unix.SizeofIfInfomsg)
	b[0] = unix.AF_UNSPEC
	binary.NativeEndian.PutUint32(b[4:8], uint32(index))
	binary.NativeEndian.PutUint32(b[8:12], flags)
	binary.NativeEndian.PutUint32(b[12:16], change)
	return b
}

func ifAddr(index int32, prefixLen, scope uint8) []byte {
	b := make([]byte, unix.SizeofIfAddrmsg)
	b[0] = unix.AF_INET
	b[1] = prefixLen
	b[3] = scope
	binary.NativeEndian.PutUint32(b[4:8], uint32(index))
	return b
}

func cString(s string) []byte { return append([]byte(s), 0) }

func newDummyLinkReq(seq uint32, name string) []byte {
	info := encodeAttrs([]nlAttr{{unix.IFLA_INFO_KIND, []byte("dummy")}})
	body := append(ifInfo(0, 0, 0), encodeAttrs([]nlAttr{
		{unix.IFLA_IFNAME, cString(name)},
		{unix.IFLA_LINKINFO | unix.NLA_F_NESTED, info},
	})...)
	return encodeMsg(unix.RTM_NEWLINK,
		unix.NLM_F_REQUEST|unix.NLM_F_ACK|unix.NLM_F_CREATE|unix.NLM_F_EXCL, seq, body)
}

func setLinkUpReq(seq uint32, index int32) []byte {
	return encodeMsg(unix.RTM_NEWLINK, unix.NLM_F_REQUEST|unix.NLM_F_ACK, seq,
		ifInfo(index, unix.IFF_UP, unix.IFF_UP))
}

func delLinkReq(seq uint32, name string) []byte {
	body := append(ifInfo(0, 0, 0), encodeAttrs([]nlAttr{{unix.IFLA_IFNAME, cString(name)}})...)
	return encodeMsg(unix.RTM_DELLINK, unix.NLM_F_REQUEST|unix.NLM_F_ACK, seq, body)
}

// addrReq builds RTM_NEWADDR/RTM_DELADDR for a/32. Universe scope, not host: with host scope
// the kernel would not deliver packets that arrive from a container bridge to the address.
func addrReq(seq uint32, typ uint16, index int32, a netip.Addr) []byte {
	ip := a.As4()
	body := append(ifAddr(index, 32, unix.RT_SCOPE_UNIVERSE), encodeAttrs([]nlAttr{
		{unix.IFA_LOCAL, ip[:]},
		{unix.IFA_ADDRESS, ip[:]},
	})...)
	flags := uint16(unix.NLM_F_REQUEST | unix.NLM_F_ACK)
	if typ == unix.RTM_NEWADDR {
		flags |= unix.NLM_F_CREATE | unix.NLM_F_EXCL
	}
	return encodeMsg(typ, flags, seq, body)
}

func getAddrReq(seq uint32) []byte {
	return encodeMsg(unix.RTM_GETADDR, unix.NLM_F_REQUEST|unix.NLM_F_DUMP, seq, ifAddr(0, 0, 0))
}

// --- response parsing ---

type nlMsg struct {
	typ   uint16
	flags uint16
	seq   uint32
	data  []byte
}

func parseMsgs(b []byte) ([]nlMsg, error) {
	var out []nlMsg
	for len(b) >= unix.SizeofNlMsghdr {
		l := int(binary.NativeEndian.Uint32(b[0:4]))
		if l < unix.SizeofNlMsghdr || l > len(b) {
			return nil, fmt.Errorf("netlink: bad message length %d", l)
		}
		out = append(out, nlMsg{
			typ:   binary.NativeEndian.Uint16(b[4:6]),
			flags: binary.NativeEndian.Uint16(b[6:8]),
			seq:   binary.NativeEndian.Uint32(b[8:12]),
			data:  b[unix.SizeofNlMsghdr:l],
		})
		b = b[min(nlAlign(l), len(b)):]
	}
	return out, nil
}

func parseAttrs(b []byte) []nlAttr {
	var out []nlAttr
	for len(b) >= unix.SizeofRtAttr {
		l := int(binary.NativeEndian.Uint16(b[0:2]))
		if l < unix.SizeofRtAttr || l > len(b) {
			break
		}
		out = append(out, nlAttr{
			typ:  binary.NativeEndian.Uint16(b[2:4]) &^ (unix.NLA_F_NESTED | unix.NLA_F_NET_BYTEORDER),
			data: b[unix.SizeofRtAttr:l],
		})
		b = b[min(nlAlign(l), len(b)):]
	}
	return out
}

// errnoOf decodes an NLMSG_ERROR (or NLMSG_DONE) payload: 0 is an ACK, a negative value is -errno.
func errnoOf(data []byte) error {
	if len(data) < 4 {
		return nil
	}
	code := int32(binary.NativeEndian.Uint32(data[0:4]))
	if code == 0 {
		return nil
	}
	if code < 0 {
		code = -code
	}
	return unix.Errno(code)
}

func parseAddrDump(msgs []nlMsg, index int32) []netip.Addr {
	var out []netip.Addr
	for _, m := range msgs {
		if m.typ != unix.RTM_NEWADDR || len(m.data) < unix.SizeofIfAddrmsg {
			continue
		}
		if m.data[0] != unix.AF_INET || int32(binary.NativeEndian.Uint32(m.data[4:8])) != index {
			continue
		}
		// IFA_LOCAL is the interface's own address; IFA_ADDRESS differs only on point-to-point.
		var local, addr netip.Addr
		for _, a := range parseAttrs(m.data[unix.SizeofIfAddrmsg:]) {
			if len(a.data) != 4 {
				continue
			}
			switch a.typ {
			case unix.IFA_LOCAL:
				local = netip.AddrFrom4([4]byte(a.data))
			case unix.IFA_ADDRESS:
				addr = netip.AddrFrom4([4]byte(a.data))
			}
		}
		if local.IsValid() {
			out = append(out, local)
		} else if addr.IsValid() {
			out = append(out, addr)
		}
	}
	slices.SortFunc(out, func(a, b netip.Addr) int { return a.Compare(b) })
	return slices.Compact(out)
}

// --- transport: a fresh socket per operation keeps replies of different requests apart ---

type nlConn struct{ fd int }

func nlOpen() (*nlConn, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, fmt.Errorf("netlink socket: %w", err)
	}
	c := &nlConn{fd: fd}
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		c.close()
		return nil, fmt.Errorf("netlink bind: %w", err)
	}
	tv := unix.NsecToTimeval(nlRecvTimeout.Nanoseconds())
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		c.close()
		return nil, fmt.Errorf("netlink timeout: %w", err)
	}
	return c, nil
}

func (c *nlConn) close() { unix.Close(c.fd) }

func (c *nlConn) send(req []byte) error {
	for {
		err := unix.Sendto(c.fd, req, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK})
		if err != unix.EINTR {
			return err
		}
	}
}

// recv returns the messages of one datagram, dropping anything not sent by the kernel.
func (c *nlConn) recv(buf []byte) ([]nlMsg, error) {
	for {
		n, from, err := unix.Recvfrom(c.fd, buf, 0)
		if err == unix.EINTR {
			continue
		}
		if err == unix.EAGAIN || err == unix.EWOULDBLOCK {
			return nil, fmt.Errorf("netlink: no reply within %s", nlRecvTimeout)
		}
		if err != nil {
			return nil, err
		}
		if sa, ok := from.(*unix.SockaddrNetlink); !ok || sa.Pid != 0 {
			return nil, nil
		}
		return parseMsgs(buf[:n])
	}
}

// nlAck sends one request and waits for its NLMSG_ERROR acknowledgement.
func nlAck(build func(seq uint32) []byte) error {
	c, err := nlOpen()
	if err != nil {
		return err
	}
	defer c.close()
	seq := nlSeq.Add(1)
	if err := c.send(build(seq)); err != nil {
		return err
	}
	buf := make([]byte, nlRecvBuf)
	for range nlMaxReads {
		msgs, err := c.recv(buf)
		if err != nil {
			return err
		}
		if done, err := ackResult(msgs, seq); done {
			return err
		}
	}
	return errors.New("netlink: no acknowledgement")
}

func ackResult(msgs []nlMsg, seq uint32) (bool, error) {
	for _, m := range msgs {
		if m.seq == seq && m.typ == unix.NLMSG_ERROR {
			return true, errnoOf(m.data)
		}
	}
	return false, nil
}

// nlDump sends a dump request and collects every message up to NLMSG_DONE.
func nlDump(build func(seq uint32) []byte) ([]nlMsg, error) {
	c, err := nlOpen()
	if err != nil {
		return nil, err
	}
	defer c.close()
	seq := nlSeq.Add(1)
	if err := c.send(build(seq)); err != nil {
		return nil, err
	}
	buf := make([]byte, nlRecvBuf)
	var out []nlMsg
	for range nlMaxReads {
		msgs, err := c.recv(buf)
		if err != nil {
			return nil, err
		}
		done, err := dumpCollect(&out, msgs, seq)
		if done {
			return out, err
		}
	}
	return nil, errors.New("netlink: dump did not finish")
}

func dumpCollect(out *[]nlMsg, msgs []nlMsg, seq uint32) (bool, error) {
	for _, m := range msgs {
		if m.seq != seq {
			continue
		}
		// The kernel flags any message of a dump that raced a change; the listing is unreliable.
		if m.flags&unix.NLM_F_DUMP_INTR != 0 {
			return true, errors.New("netlink: dump interrupted, retry")
		}
		switch m.typ {
		case unix.NLMSG_DONE, unix.NLMSG_ERROR:
			return true, errnoOf(m.data)
		default:
			// The datagram buffer is reused by the next read.
			m.data = slices.Clone(m.data)
			*out = append(*out, m)
		}
	}
	return false, nil
}
