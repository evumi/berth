package netfwd

import (
	"encoding/binary"
	"fmt"
	"io"
	"net/netip"
)

// HAProxy PROXY protocol v2 binary signature (12 bytes).
var proxyV2Sig = [12]byte{0x0D, 0x0A, 0x0D, 0x0A, 0x00, 0x0D, 0x0A, 0x51, 0x55, 0x49, 0x54, 0x0A}

const (
	proxyV2VerCmdProxy = 0x21 // version 2 (0x20) | command PROXY (0x01)
	proxyV2VerCmdLocal = 0x20 // version 2 (0x20) | command LOCAL (0x00)
	proxyV2FamTCP4     = 0x11 // AF_INET (0x10) | STREAM (0x01)
	proxyV2FamTCP6     = 0x21 // AF_INET6 (0x20) | STREAM (0x01)
)

// EncodeProxyV2 builds a HAProxy PROXY protocol v2 binary header for a TCP connection from src
// to dst. IPv4-in-IPv6 mapped addresses are unmapped to IPv4 when both endpoints are IPv4.
func EncodeProxyV2(src, dst netip.AddrPort) []byte {
	if !src.IsValid() || !dst.IsValid() {
		var hdr [16]byte
		copy(hdr[:12], proxyV2Sig[:])
		hdr[12] = proxyV2VerCmdLocal
		return hdr[:]
	}
	sa := src.Addr().Unmap()
	da := dst.Addr().Unmap()
	if sa.Is4() && da.Is4() {
		var hdr [28]byte
		copy(hdr[:12], proxyV2Sig[:])
		hdr[12] = proxyV2VerCmdProxy
		hdr[13] = proxyV2FamTCP4
		binary.BigEndian.PutUint16(hdr[14:16], 12)
		s4 := sa.As4()
		d4 := da.As4()
		copy(hdr[16:20], s4[:])
		copy(hdr[20:24], d4[:])
		binary.BigEndian.PutUint16(hdr[24:26], src.Port())
		binary.BigEndian.PutUint16(hdr[26:28], dst.Port())
		return hdr[:]
	}
	var hdr [52]byte
	copy(hdr[:12], proxyV2Sig[:])
	hdr[12] = proxyV2VerCmdProxy
	hdr[13] = proxyV2FamTCP6
	binary.BigEndian.PutUint16(hdr[14:16], 36)
	s16 := sa.As16()
	d16 := da.As16()
	copy(hdr[16:32], s16[:])
	copy(hdr[32:48], d16[:])
	binary.BigEndian.PutUint16(hdr[48:50], src.Port())
	binary.BigEndian.PutUint16(hdr[50:52], dst.Port())
	return hdr[:]
}

// WriteProxyV2 writes a HAProxy PROXY protocol v2 binary header to w.
func WriteProxyV2(w io.Writer, src, dst netip.AddrPort) error {
	hdr := EncodeProxyV2(src, dst)
	for len(hdr) > 0 {
		n, err := w.Write(hdr)
		if err != nil {
			return fmt.Errorf("write proxy v2 header: %w", err)
		}
		hdr = hdr[n:]
	}
	return nil
}
