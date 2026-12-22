package eastwest

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agentpb"
)

// Database external ingress (ARCHITECTURE §14 "Multi-ingress"): TLS listeners of databases that
// do not run on this node. They ride on the external-listener machinery of replicated Redis
// (extRoutes, extRules, applyExternalLocked): the same allowlist chain in INPUT, which sees the
// client's own address because the listener terminates the connection here, and the same
// dataplane listener; only the backend leg differs (the private network address of the
// database's proxy, or the Redis members).

// Listener states reported to the panel (DBIngressListenerStatus.state).
const (
	IngressServing   = "serving"
	IngressListening = "listening"
	IngressWithheld  = "withheld"
	IngressClosed    = "closed"
)

const (
	maxIngressListeners        = 256
	maxIngressBackends         = 64
	maxIngressProbeConcurrency = 8
)

// ingressState is the applied set and the last end-to-end checks. Under Manager.mu.
type ingressState struct {
	version   string
	listeners []*agentpb.DBIngressListener
	probes    map[string]ingressProbe // listener id -> last check
	probeFn   func(context.Context, string, *agentpb.DBIngressListener) error
}

type ingressProbe struct {
	fp      string // fingerprint of the listener the check ran against
	at      time.Time
	ok      bool
	reason  string
	since   time.Time // when the check last started passing
	pending bool
}

// Ingress reports whether the manager can serve ingress listeners (Hello.db_ingress): it needs
// the dataplane serving external ports, with the forwarder or, without it (Podman), alone. The
// listeners need nothing else of the forwarder: no virtual IPs, no DNS, no bridge listeners.
func (m *Manager) Ingress() bool { return m.externalApplier() != nil }

func (m *Manager) ingressFile() string {
	if m.cfg.StateFile == "" {
		return ""
	}
	return m.cfg.StateFile + ".ingress"
}

// ingressFingerprint identifies what a check proves: a changed port, certificate, backend set or
// closed flag invalidates the previous result.
func ingressFingerprint(l *agentpb.DBIngressListener) string {
	c := proto.Clone(l).(*agentpb.DBIngressListener)
	c.KeyPem = nil
	if c.Redis != nil {
		c.Redis.Probe = nil
	}
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	return string(b)
}

// validateIngress checks a set the panel sent. Everything the agent opens a port for or dials is
// validated here again, as for a container's external ports.
func validateIngress(req *agentpb.ApplyDBIngress) error {
	if req.GetVersion() == "" {
		return errors.New("ingress version is required")
	}
	if len(req.GetListeners()) > maxIngressListeners {
		return fmt.Errorf("at most %d ingress listeners", maxIngressListeners)
	}
	ids, ports := map[string]bool{}, map[int32]bool{}
	for _, l := range req.GetListeners() {
		if l.GetId() == "" || ids[l.GetId()] {
			return errors.New("ingress listener id is empty or duplicated")
		}
		ids[l.GetId()] = true
		if ports[l.GetPort()] {
			return fmt.Errorf("ingress port %d is used twice", l.GetPort())
		}
		ports[l.GetPort()] = true
		if err := docker.ValidateExternalPorts([]*agentpb.ExternalPort{{HostPort: l.GetPort(), ContainerPort: l.GetPort(), AllowCidrs: l.GetAllowCidrs()}}); err != nil {
			return fmt.Errorf("ingress %s: %v", l.GetId(), err)
		}
		if len(l.GetCertPem()) > maxExternalPEM || len(l.GetKeyPem()) > maxExternalPEM {
			return fmt.Errorf("ingress %s: certificate too large", l.GetId())
		}
		switch l.GetKind() {
		case "postgres":
			if len(l.GetBackends()) == 0 && !l.GetClosed() {
				return fmt.Errorf("ingress %s: no backends", l.GetId())
			}
		case "redis":
			if len(l.GetRedis().GetMembers()) == 0 && !l.GetClosed() {
				return fmt.Errorf("ingress %s: no members", l.GetId())
			}
		default:
			return fmt.Errorf("ingress %s: unsupported kind %q", l.GetId(), l.GetKind())
		}
		if len(l.GetBackends()) > maxIngressBackends || len(l.GetRedis().GetMembers()) > maxIngressBackends {
			return fmt.Errorf("ingress %s: too many backends", l.GetId())
		}
		if len(l.GetNearBackends()) > maxIngressBackends {
			return fmt.Errorf("ingress %s: too many backends", l.GetId())
		}
		for _, b := range slices.Concat(l.GetBackends(), l.GetNearBackends(), l.GetRedis().GetMembers()) {
			if _, err := parseAddrPort(b); err != nil {
				return fmt.Errorf("ingress %s: backend %q: %v", l.GetId(), b, err)
			}
		}
	}
	return nil
}

// ingressRoute is the netfwd route and filter rule of one listener.
func ingressRoute(l *agentpb.DBIngressListener) (netfwd.RouteSpec, ExternalRule) {
	port := uint16(l.GetPort())
	spec := netfwd.RouteSpec{
		Key:    "ingress|" + l.GetId() + "|" + strconv.Itoa(int(port)),
		Listen: netip.AddrPortFrom(netip.IPv6Unspecified(), port),
		TLS:    &netfwd.TLSSpec{CertPEM: l.GetCertPem(), KeyPEM: l.GetKeyPem(), Postgres: l.GetKind() == "postgres"},
	}
	for _, b := range l.GetBackends() {
		ap, _ := parseAddrPort(b) // validated
		spec.Backends = append(spec.Backends, ap)
	}
	for _, b := range l.GetNearBackends() {
		// Only a preference: an address that is not a backend names nothing.
		if ap, _ := parseAddrPort(b); slices.Contains(spec.Backends, ap) {
			spec.Near = append(spec.Near, ap)
		}
	}
	if r := l.GetRedis(); l.GetKind() == "redis" && r != nil {
		rs := &netfwd.RedisSpec{User: r.GetProbe().GetUser(), Password: r.GetProbe().GetPassword()}
		for _, mb := range r.GetMembers() {
			ap, _ := parseAddrPort(mb)
			rs.Members = append(rs.Members, ap)
		}
		if p := r.GetPrimary(); p != "" {
			rs.Primary, _ = parseAddrPort(p)
		}
		spec.Redis = rs
	}
	rule := ExternalRule{Host: true, HostPort: port, Closed: l.GetClosed()}
	for _, c := range l.GetAllowCidrs() {
		if pf, err := docker.ParseAllowCIDR(c); err == nil {
			rule.Allow = append(rule.Allow, pf)
		}
	}
	// A list of which no entry was readable must not become "open to everyone".
	if len(l.GetAllowCidrs()) > 0 && len(rule.Allow) == 0 {
		rule.Closed = true
	}
	return spec, rule
}

// ingressRoutesLocked appends the ingress listeners to the external routes and rules of a
// forwarder pass. A closed listener keeps its rule (DROP) and has no route.
func (m *Manager) ingressRoutesLocked(routes []netfwd.RouteSpec, rules []ExternalRule) ([]netfwd.RouteSpec, []ExternalRule) {
	for _, l := range m.ingress.listeners {
		spec, rule := ingressRoute(l)
		routes = append(routes, spec)
		rules = append(rules, rule)
	}
	return routes, rules
}

// ApplyDBIngress replaces the node's ingress listeners (PanelMessage.db_ingress) and returns
// their status. A stale version returns the applied one's status.
func (m *Manager) ApplyDBIngress(ctx context.Context, req *agentpb.ApplyDBIngress) (*agentpb.DBIngressStatus, error) {
	if !m.Ingress() {
		return nil, errors.New("database external ingress is not available on this node (the forwarder's dataplane is not running)")
	}
	if err := validateIngress(req); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.ingress.version != "" && versionLess(req.GetVersion(), m.ingress.version) {
		st := cloneIngressStatus(m.publishIngressStatusLocked())
		m.mu.Unlock()
		return st, nil
	}
	m.ingress.version, m.ingress.listeners = req.GetVersion(), req.GetListeners()
	if m.ingress.probes == nil {
		m.ingress.probes = map[string]ingressProbe{}
	}
	keep := map[string]bool{}
	for _, l := range req.GetListeners() {
		keep[l.GetId()] = true
	}
	for id := range m.ingress.probes {
		if !keep[id] {
			delete(m.ingress.probes, id)
		}
	}
	saveErr := m.saveIngressLocked()
	err := m.reconcileLocked(ctx)
	st := cloneIngressStatus(m.publishIngressStatusLocked())
	m.mu.Unlock()
	if saveErr != nil {
		m.cfg.Log.Warn("ingress state file", "err", saveErr)
	}
	m.spawn(func() { m.ProbeIngress(context.Background()) })
	return st, err
}

// ingressStatusLocked is the listeners' state now.
func (m *Manager) ingressStatusLocked() *agentpb.DBIngressStatus {
	out := &agentpb.DBIngressStatus{Version: m.ingress.version}
	withheld := map[string]bool{}
	for _, p := range m.fwd.extWithheld {
		withheld[p] = true
	}
	for _, l := range m.ingress.listeners {
		st := &agentpb.DBIngressListenerStatus{Id: l.GetId(), Port: l.GetPort()}
		spec, rule := ingressRoute(l)
		switch {
		case rule.Closed:
			st.State = IngressClosed
		case withheld[strconv.Itoa(int(l.GetPort()))]:
			st.State, st.Reason = IngressWithheld, "allowlist_not_enforced"
		case !m.fwd.extServed[spec.Key]:
			st.State, st.Reason = IngressWithheld, "listen_failed"
		default:
			st.State = IngressListening
			if p, ok := m.ingress.probes[l.GetId()]; ok && p.fp == ingressFingerprint(l) && !p.at.IsZero() {
				st.CheckedUnix = p.at.Unix()
				if p.ok {
					st.State, st.ServingSinceUnix = IngressServing, p.since.Unix()
				} else {
					st.Reason = p.reason
				}
			}
		}
		out.Listeners = append(out.Listeners, st)
	}
	return out
}

// publishIngressStatusLocked rebuilds and atomically publishes the ingress status snapshot
// for lock-free readers (DBIngressStatus). Must be called with m.mu held.
func (m *Manager) publishIngressStatusLocked() *agentpb.DBIngressStatus {
	if m.ingress.version == "" {
		m.ingressSeen.Store(nil)
		return nil
	}
	st := m.ingressStatusLocked()
	m.ingressSeen.Store(st)
	return st
}

func cloneIngressStatus(st *agentpb.DBIngressStatus) *agentpb.DBIngressStatus {
	if st == nil {
		return nil
	}
	return proto.Clone(st).(*agentpb.DBIngressStatus)
}

// DBIngressStatus is what Heartbeat.db_ingress carries; nil without any listener. It never
// waits for a reconcile (an image pull can hold the lock for minutes, and a heartbeat that late
// marks the node offline): while one runs, it returns the latest published snapshot.
func (m *Manager) DBIngressStatus() *agentpb.DBIngressStatus {
	if !m.mu.TryLock() {
		return cloneIngressStatus(m.ingressSeen.Load())
	}
	defer m.mu.Unlock()
	return cloneIngressStatus(m.publishIngressStatusLocked())
}

// persistableIngress is the set without keys and probe passwords, which never reach the disk.
func persistableIngress(version string, ls []*agentpb.DBIngressListener) *agentpb.ApplyDBIngress {
	out := &agentpb.ApplyDBIngress{Version: version}
	for _, l := range ls {
		c := proto.Clone(l).(*agentpb.DBIngressListener)
		c.KeyPem = nil
		if c.Redis != nil {
			c.Redis.Probe = nil
		}
		out.Listeners = append(out.Listeners, c)
	}
	return out
}

func (m *Manager) saveIngressLocked() error {
	path := m.ingressFile()
	if path == "" {
		return nil
	}
	b, err := protojson.Marshal(persistableIngress(m.ingress.version, m.ingress.listeners))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// loadIngressLocked restores the last set (without keys): the dataplane keeps the certificates
// it has, so listeners keep serving across an agent restart until the panel pushes again.
func (m *Manager) loadIngressLocked() {
	path := m.ingressFile()
	if path == "" {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	req := &agentpb.ApplyDBIngress{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, req); err != nil || validateIngress(req) != nil {
		m.cfg.Log.Warn("ignoring an unreadable ingress state file", "file", path)
		return
	}
	m.ingress.version, m.ingress.listeners = req.GetVersion(), req.GetListeners()
	m.ingress.probes = map[string]ingressProbe{}
}

// RunIngressProbes checks the listeners end to end every interval until ctx ends.
func (m *Manager) RunIngressProbes(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = 20 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.ProbeIngress(ctx)
	}
}

// ProbeIngress runs one end-to-end check of every open listener and records the results.
func (m *Manager) ProbeIngress(ctx context.Context) {
	m.mu.Lock()
	var todo []*agentpb.DBIngressListener
	for _, l := range m.ingress.listeners {
		if !l.GetClosed() {
			todo = append(todo, l)
		}
	}
	probeAddr := m.cfg.IngressProbeAddr
	probeFn := m.ingress.probeFn
	m.mu.Unlock()
	if len(todo) == 0 {
		return
	}
	if probeFn == nil {
		probeFn = probeIngress
	}
	runOne := func(l *agentpb.DBIngressListener) {
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(l.GetPort())))
		if probeAddr != nil {
			addr = probeAddr(l)
		}
		cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		err := probeFn(cctx, addr, l)
		cancel()
		fp := ingressFingerprint(l)
		m.mu.Lock()
		now := m.now()
		cur := slices.IndexFunc(m.ingress.listeners, func(x *agentpb.DBIngressListener) bool { return x.GetId() == l.GetId() })
		if cur < 0 || ingressFingerprint(m.ingress.listeners[cur]) != fp {
			m.mu.Unlock() // replaced while checking: this result says nothing about the new one
			return
		}
		prev := m.ingress.probes[l.GetId()]
		p := ingressProbe{fp: fp, at: now, ok: err == nil}
		if err == nil {
			p.since = now
			if prev.fp == p.fp && prev.ok {
				p.since = prev.since
			}
		} else {
			p.reason = probeReason(err)
			m.cfg.Log.Warn("database ingress check failed", "listener", l.GetId(), "port", l.GetPort(), "reason", p.reason)
		}
		if m.ingress.probes == nil {
			m.ingress.probes = map[string]ingressProbe{}
		}
		m.ingress.probes[l.GetId()] = p
		m.publishIngressStatusLocked()
		m.mu.Unlock()
	}
	if len(todo) == 1 {
		runOne(todo[0])
		return
	}
	workers := min(maxIngressProbeConcurrency, len(todo))
	jobs := make(chan *agentpb.DBIngressListener, len(todo))
	for _, l := range todo {
		jobs <- l
	}
	close(jobs)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for l := range jobs {
				if ctx.Err() != nil {
					return
				}
				runOne(l)
			}
		}()
	}
	wg.Wait()
}

// errProbe carries the fixed reason code a failed check reports (no values).
type errProbe struct{ code string }

func (e errProbe) Error() string { return e.code }

func probeReason(err error) string {
	var pe errProbe
	if errors.As(err, &pe) {
		return pe.code
	}
	return "probe_failed"
}

// probeIngress is the end-to-end check of one listener at addr: TLS to the listener with the
// certificate it was given (and not expired), the protocol's own negotiation, and a connection
// through to the database. It authenticates nothing and sends no credentials.
func probeIngress(ctx context.Context, addr string, l *agentpb.DBIngressListener) error {
	d := net.Dialer{Timeout: 3 * time.Second}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return errProbe{"listener_unreachable"}
	}
	defer c.Close()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(8 * time.Second)
	}
	_ = c.SetDeadline(deadline)
	if l.GetKind() == "postgres" {
		req := make([]byte, 8)
		binary.BigEndian.PutUint32(req, 8)
		binary.BigEndian.PutUint32(req[4:], 80877103)
		if _, err := c.Write(req); err != nil {
			return errProbe{"negotiation_failed"}
		}
		var ans [1]byte
		if _, err := io.ReadFull(c, ans[:]); err != nil || ans[0] != 'S' {
			return errProbe{"negotiation_failed"}
		}
	}
	leaf, err := leafOf(l.GetCertPem())
	if err != nil {
		return errProbe{"certificate_invalid"}
	}
	if time.Now().After(leaf.NotAfter) {
		return errProbe{"certificate_expired"}
	}
	tc := tls.Client(c, &tls.Config{
		ServerName: l.GetHost(), MinVersion: tls.VersionTLS12,
		// The check is that the listener serves the certificate it was given, not a trust
		// decision: the chain is the platform's to renew and the host is a name of ours.
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 || !bytes.Equal(raw[0], leaf.Raw) {
				return errors.New("another certificate")
			}
			return nil
		},
	})
	if err := tc.HandshakeContext(ctx); err != nil {
		return errProbe{"tls_failed"}
	}
	switch l.GetKind() {
	case "redis":
		// PING answers +PONG, or an error line (-NOAUTH) from the master: either one came from it.
		if _, err := io.WriteString(tc, "*1\r\n$4\r\nPING\r\n"); err != nil {
			return errProbe{"backend_unreachable"}
		}
		var b [1]byte
		if _, err := io.ReadFull(tc, b[:]); err != nil || (b[0] != '+' && b[0] != '-') {
			return errProbe{"backend_unreachable"}
		}
	default:
		// PostgreSQL's server speaks only after the client: a connection that stays open for a
		// moment after the handshake got its backend; a closed one found none.
		_ = tc.SetReadDeadline(time.Now().Add(1200 * time.Millisecond))
		var b [1]byte
		_, err := tc.Read(b[:])
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			return errProbe{"backend_unreachable"}
		}
	}
	return nil
}

func leafOf(certPEM []byte) (*x509.Certificate, error) {
	for {
		var blk *pem.Block
		blk, certPEM = pem.Decode(certPEM)
		if blk == nil {
			return nil, errors.New("no certificate")
		}
		if blk.Type == "CERTIFICATE" {
			return x509.ParseCertificate(blk.Bytes)
		}
	}
}
