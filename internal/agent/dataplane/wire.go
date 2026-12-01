// Package dataplane runs the agent forwarder's data plane (ARCHITECTURE §11 "Agent forwarder",
// "Dataplane process") in a long-lived process of its own, `berth-agent dataplane`: the
// forwarder's listeners and sessions (netfwd), the DNS on bridge gateways (vipdns) and the
// TLS listeners of database external ports. The control-plane agent configures it over a Unix
// socket in its data directory; the dataplane keeps the last configuration and keeps
// forwarding while the agent is down, so an agent crash or restart drops no connection.
//
// The channel: a stream socket, mode 0600 in the 0700 data directory, and both ends check the
// peer's credentials (SO_PEERCRED: the same effective user, root in production). Each message
// is a 4-byte big-endian length and a JSON document; socket descriptors (a handover) follow a
// message as single bytes carrying SCM_RIGHTS. Secrets (Redis probe passwords, TLS keys) cross
// it in memory only: the dataplane writes no file, and nothing it logs or returns carries them.
package dataplane

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agent/vipdns"
)

// Protocol is the control channel's version; Hello reports it.
const Protocol = 1

// maxFrame bounds one message (a full route set of a large node is a few MiB).
const maxFrame = 64 << 20

// fdChunk is how many descriptors travel with one byte (the kernel's SCM_MAX_FD is 253).
const fdChunk = 250

// Ops.
const (
	OpHello   = "hello"   // -> Hello
	OpApply   = "apply"   // Apply: replace the given sections of the configuration
	OpStatus  = "status"  // -> Status
	OpAdopt   = "adopt"   // Adopt + descriptors: take over sockets another process handed over
	OpUpgrade = "upgrade" // re-execute the dataplane's binary in place, handing everything over
	OpRelease = "release" // hand the east-west sockets back (a rollback to an agent without dataplane)
)

// Request is one control message.
type Request struct {
	ID    uint64        `json:"id"`
	Op    string        `json:"op"`
	Apply *ApplyRequest `json:"apply,omitempty"`
	Adopt *AdoptRequest `json:"adopt,omitempty"`
}

// ApplyRequest replaces the sections that are set; the others stay. Generation orders applies:
// one older than the last applied is ignored (a stale agent process), so a client starts its
// generations at its start time in nanoseconds.
type ApplyRequest struct {
	Generation uint64             `json:"generation"`
	Routes     *[]Route           `json:"routes,omitempty"`
	DNS        *map[string]DNSNet `json:"dns,omitempty"`
	External   *[]Route           `json:"external,omitempty"`
	// PublicTCP serves L4 passthrough TCP public ports (netfwd without TLS, with optional
	// least-connections balancing and PROXY protocol v2).
	PublicTCP *[]Route `json:"public_tcp,omitempty"`
	// Local maps listed backends on this node to their containers' bridge addresses
	// (eastwest.LocalBackends): dialled there, skipping the published port's NAT.
	Local *map[netip.AddrPort]netip.AddrPort `json:"local,omitempty"`
}

// Route is a netfwd.RouteSpec with its secrets, which netfwd never serializes.
type Route struct {
	Key    string         `json:"key"`
	Env    string         `json:"env,omitempty"`
	Listen netip.AddrPort `json:"listen"`
	Device string         `json:"device,omitempty"`
	// DeviceIndex is Device's interface index (absent from older agents: not compared).
	DeviceIndex     int              `json:"device_index,omitempty"`
	Backends        []netip.AddrPort `json:"backends,omitempty"`
	Near            []netip.AddrPort `json:"near,omitempty"`
	Balance               string           `json:"balance,omitempty"`
	ProxyProtocolV2       bool             `json:"proxy_protocol_v2,omitempty"`
	MaxConns              int              `json:"max_conns,omitempty"`
	CloseSessionsOnRemove bool             `json:"close_sessions_on_remove,omitempty"`
	Redis                 *RedisRoute      `json:"redis,omitempty"`
	TLS             *TLSRoute        `json:"tls,omitempty"`
}

// RedisRoute is netfwd.RedisSpec with the probe credentials. An empty password keeps the
// credentials the dataplane has for the route (an agent restarted from its stripped state file).
type RedisRoute struct {
	Members  []netip.AddrPort `json:"members"`
	Primary  netip.AddrPort   `json:"primary"`
	User     string           `json:"user,omitempty"`
	Password string           `json:"password,omitempty"`
	Reader   bool             `json:"reader,omitempty"` // netfwd.RedisSpec.Reader
}

// TLSRoute is netfwd.TLSSpec. Empty PEM keeps the certificate the route has.
type TLSRoute struct {
	CertPEM []byte `json:"cert_pem,omitempty"`
	KeyPEM  []byte `json:"key_pem,omitempty"`
	// Postgres: PostgreSQL's TLS negotiation (netfwd.TLSSpec.Postgres). Older dataplanes ignore it
	// and would serve plain TLS, so the agent only sends it to one that reports ingress support.
	Postgres bool `json:"postgres,omitempty"`
}

// DNSNet is a vipdns.Network.
type DNSNet struct {
	Gateways []netip.Addr          `json:"gateways"`
	Device   string                `json:"device,omitempty"` // absent from older agents: not bound
	Names    map[string]netip.Addr `json:"names,omitempty"`
}

// AdoptRequest names a handover bundle (netfwd.Handoff or vipdns.Handoff) whose Files
// descriptors follow the message.
type AdoptRequest struct {
	Name  string `json:"name"`
	State []byte `json:"state"`
	Files int    `json:"files"`
	// Present marks which of the Files slots carry a descriptor (a handover may have holes).
	Present []bool `json:"present"`
}

// Response answers a Request with the same ID.
type Response struct {
	ID      uint64         `json:"id"`
	Err     string         `json:"err,omitempty"`
	Hello   *Hello         `json:"hello,omitempty"`
	Status  *Status        `json:"status,omitempty"`
	Release []AdoptRequest `json:"release,omitempty"` // OpRelease: bundles whose descriptors follow
}

// Hello describes the dataplane.
type Hello struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
	PID      int    `json:"pid"`
	// Ready: it can serve (root, port 53 on bridge gateways); Reason says why not.
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
	// Retrying: not ready for a reason that passes on its own (an address not configured yet);
	// the dataplane keeps checking and turns ready without a restart.
	Retrying bool `json:"retrying,omitempty"`
	// Stale: the binary on disk is not the one running (an upgrade is due).
	Stale      bool      `json:"stale,omitempty"`
	Started    time.Time `json:"started"`
	Generation uint64    `json:"generation"`
	// PublicTCP: this dataplane binary serves ApplyRequest.PublicTCP (L4 TCP forwarder + PROXY v2).
	PublicTCP bool `json:"public_tcp,omitempty"`
}

// Status is the dataplane's health for the agent's Heartbeat.
type Status struct {
	Hello
	Routes          int      `json:"routes"`
	External        int      `json:"external"`
	PublicTCP       int      `json:"public_tcp,omitempty"`
	Sessions        int64    `json:"sessions"`
	Networks        int      `json:"networks"`
	Errors          []string `json:"errors,omitempty"` // of the last apply, per section
	Restored        int      `json:"restored,omitempty"`
	ExtActive       int64    `json:"ext_active,omitempty"`
	PublicTCPActive int64    `json:"public_tcp_active,omitempty"`
}

func writeFrame(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxFrame {
		return fmt.Errorf("dataplane: message of %d bytes", len(b))
	}
	buf := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(buf, uint32(len(b)))
	copy(buf[4:], b)
	_, err = w.Write(buf)
	clear(buf) // may hold secrets
	clear(b)
	return err
}

func readFrame(r io.Reader, v any) error {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(h[:])
	if n > maxFrame {
		return fmt.Errorf("dataplane: message of %d bytes", n)
	}
	b := make([]byte, n)
	defer clear(b)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// sendFiles passes files over c, fdChunk at a time, each chunk on one byte.
func sendFiles(c *net.UnixConn, files []*os.File) error {
	for len(files) > 0 {
		n := min(len(files), fdChunk)
		fds := make([]int, n)
		for i, f := range files[:n] {
			fds[i] = int(f.Fd())
		}
		if _, _, err := c.WriteMsgUnix([]byte{0}, syscall.UnixRights(fds...), nil); err != nil {
			return err
		}
		files = files[n:]
	}
	return nil
}

// recvFiles receives n descriptors sent by sendFiles. Every descriptor is close-on-exec from
// the moment it arrives (recvmsg).
func recvFiles(c *net.UnixConn, n int, name string) ([]*os.File, error) {
	out := make([]*os.File, 0, n)
	fail := func(err error) ([]*os.File, error) {
		for _, f := range out {
			_ = f.Close()
		}
		return nil, err
	}
	oob := make([]byte, syscall.CmsgSpace(fdChunk*4))
	for len(out) < n {
		want := min(n-len(out), fdChunk)
		b := []byte{0}
		_, oobn, flags, err := recvmsg(c, b, oob)
		if err != nil {
			return fail(err)
		}
		msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
		if err != nil {
			return fail(err)
		}
		var got []int
		for _, m := range msgs {
			fds, err := syscall.ParseUnixRights(&m)
			if err != nil {
				continue
			}
			got = append(got, fds...)
		}
		for _, fd := range got {
			syscall.CloseOnExec(fd) // already, where recvmsg sets it atomically
			out = append(out, os.NewFile(uintptr(fd), name))
		}
		if flags&syscall.MSG_CTRUNC != 0 {
			return fail(errors.New("dataplane: descriptors truncated"))
		}
		if len(got) != want {
			return fail(fmt.Errorf("dataplane: %d descriptors in a chunk, want %d", len(got), want))
		}
	}
	return out, nil
}

// peerOK checks that the other end of c runs as the same effective user.
func peerOK(c *net.UnixConn) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	uid, err := peerUID(raw)
	if err != nil {
		return fmt.Errorf("dataplane: peer credentials: %w", err)
	}
	if uid != os.Geteuid() {
		return fmt.Errorf("dataplane: peer runs as uid %d, not %d", uid, os.Geteuid())
	}
	return nil
}

// errNotReady: a configuration arrived while the dataplane cannot serve.
var errNotReady = errors.New("dataplane: not ready")

func toSpec(r Route) netfwd.RouteSpec {
	s := netfwd.RouteSpec{
		Key:             r.Key,
		Env:             r.Env,
		Listen:          r.Listen,
		Device:          r.Device,
		DeviceIndex:     r.DeviceIndex,
		Backends:        append([]netip.AddrPort(nil), r.Backends...),
		Near:            append([]netip.AddrPort(nil), r.Near...),
		Balance:               r.Balance,
		ProxyProtocolV2:       r.ProxyProtocolV2,
		MaxConns:              r.MaxConns,
		CloseSessionsOnRemove: r.CloseSessionsOnRemove,
	}
	if r.Redis != nil {
		s.Redis = &netfwd.RedisSpec{Members: append([]netip.AddrPort(nil), r.Redis.Members...), Primary: r.Redis.Primary, User: r.Redis.User, Password: r.Redis.Password, Reader: r.Redis.Reader}
	}
	if r.TLS != nil {
		s.TLS = &netfwd.TLSSpec{CertPEM: r.TLS.CertPEM, KeyPEM: r.TLS.KeyPEM, Postgres: r.TLS.Postgres}
	}
	return s
}

// FromSpec is the wire form of a route.
func FromSpec(s netfwd.RouteSpec) Route {
	r := Route{
		Key:                   s.Key,
		Env:                   s.Env,
		Listen:                s.Listen,
		Device:                s.Device,
		DeviceIndex:           s.DeviceIndex,
		Backends:              append([]netip.AddrPort(nil), s.Backends...),
		Near:                  append([]netip.AddrPort(nil), s.Near...),
		Balance:               s.Balance,
		ProxyProtocolV2:       s.ProxyProtocolV2,
		MaxConns:              s.MaxConns,
		CloseSessionsOnRemove: s.CloseSessionsOnRemove,
	}
	if s.Redis != nil {
		r.Redis = &RedisRoute{Members: append([]netip.AddrPort(nil), s.Redis.Members...), Primary: s.Redis.Primary, User: s.Redis.User, Password: s.Redis.Password, Reader: s.Redis.Reader}
	}
	if s.TLS != nil {
		r.TLS = &TLSRoute{CertPEM: s.TLS.CertPEM, KeyPEM: s.TLS.KeyPEM, Postgres: s.TLS.Postgres}
	}
	return r
}

func toNets(in map[string]DNSNet) map[string]vipdns.Network {
	out := make(map[string]vipdns.Network, len(in))
	for k, n := range in {
		out[k] = vipdns.Network{Gateways: append([]netip.Addr(nil), n.Gateways...), Device: n.Device, Names: n.Names}
	}
	return out
}

func fromNets(in map[string]vipdns.Network) map[string]DNSNet {
	out := make(map[string]DNSNet, len(in))
	for k, n := range in {
		out[k] = DNSNet{Gateways: append([]netip.Addr(nil), n.Gateways...), Device: n.Device, Names: n.Names}
	}
	return out
}
