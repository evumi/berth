package meshadmin

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/headscale"
	"github.com/evumi/berth/internal/panel/maintenance"
)

const (
	// dnsWait is how long a set-up waits for the admin's DNS record. It holds the maintenance
	// lock meanwhile, so not for days.
	dnsWait = time.Hour
	// joinWait is how long the panel's own machine may take to join after the restart. Until
	// it has, it gets no new work, so a set-up that does not get there is taken back.
	joinWait = 10 * time.Minute
)

// setupInfo is what the page offers before a set-up.
func (m *Manager) setupInfo(ctx context.Context, control *core.Node, nodes []core.Node) *SetupInfo {
	s := &SetupInfo{Blocked: []Reason{}}
	if m.cfg.BaseDomain != "" {
		s.Domain = "mesh." + strings.ToLower(m.cfg.BaseDomain)
	}
	ip, ok := publicIP(control)
	if ok {
		s.PublicIP = ip.String()
	}
	if s.Domain != "" && m.cfg.DNSManaged != nil {
		s.DNSManaged = m.cfg.DNSManaged(ctx, s.Domain)
	}
	if m.settings.Source == "flags" {
		s.Blocked = append(s.Blocked, why("flags_set", "The mesh is configured by start-up flags (BERTH_HEADSCALE_*); remove them first."))
	}
	if m.cfg.Certs == nil {
		s.Blocked = append(s.Blocked, why("no_acme", "The panel does not issue certificates (--no-acme)."))
	}
	if control != nil {
		if !control.Ingress {
			s.Blocked = append(s.Blocked, why("not_ingress", "The panel's machine is not an ingress node; the mesh's domain is reached through its ingress."))
		}
		if !ok {
			s.Blocked = append(s.Blocked, why("no_public_ip", "The panel's machine has no public IPv4 address on record."))
		}
	}
	// Such a platform works without a mesh, and with one only nodes in the mesh get work. An
	// address of an earlier mesh leads nowhere and is replaced when the node joins.
	var private []string
	for _, n := range nodes {
		if n.BackendIP != "" && !core.LoopbackBackend(n.BackendIP) && !meshAddress(n.BackendIP) {
			private = append(private, nodeRef(n).Name)
		}
	}
	if len(private) > 0 {
		names := strings.Join(private, ", ")
		s.Blocked = append(s.Blocked, why("private_network", "These nodes are reached over a private network (--backend-ip), and would get no more work once there is a mesh: "+names+".", "nodes", names))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s.Blocked = append(s.Blocked, m.blocked(control, m.v, nil, false)...)
	if d := m.v.setup; d != nil {
		s.Blocked = append(s.Blocked, d.Blocked...)
		if d.Tailscale == "" {
			s.Blocked = append(s.Blocked, why("tailscale_missing", "Tailscale is not installed on the panel's machine."))
			s.TailscaleCommand = "curl -fsSL https://tailscale.com/install.sh | sudo TAILSCALE_VERSION=" + core.TailscaleVersion + " sh"
		}
	} else if r := m.v.setupErr; r != nil && m.agentReady(control) == nil {
		s.Blocked = append(s.Blocked, *r)
	}
	return s
}

var meshPrefix = netip.MustParsePrefix("100.64.0.0/10")

func meshAddress(ip string) bool {
	a, err := netip.ParseAddr(ip)
	return err == nil && meshPrefix.Contains(a)
}

// Setup starts a mesh on the panel's machine.
func (m *Manager) Setup(ctx context.Context, domain, actor string) (*Status, error) {
	if m.cfg.Mesh != nil {
		return nil, refuse(why("already_configured", "This platform already has a mesh."))
	}
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if !headscale.ValidDomain(domain) {
		return nil, &Error{Kind: core.ErrInvalid, Field: "domain", Reason: why("invalid", "domain is not a valid host name.")}
	}
	if m.cfg.Reserved != nil {
		r, err := m.cfg.Reserved(ctx, domain)
		if err != nil {
			return nil, err
		}
		if r != "" {
			return nil, &Error{Kind: core.ErrInvalid, Field: "domain", Reason: why("domain_used", upper(r)+".")}
		}
	}
	if h := m.cfg.Maintenance.Holder(); h != "" {
		return nil, m.busyWith(h)
	}
	m.checkMu.Lock()
	m.lookForSetup(ctx)
	m.checkMu.Unlock()
	control, nodes, err := m.control(ctx)
	if err != nil {
		return nil, err
	}
	if info := m.setupInfo(ctx, control, nodes); len(info.Blocked) > 0 {
		return nil, refuse(info.Blocked[0])
	}
	return m.start(ctx, &opRecord{Operation: Operation{Kind: OpSetup, Step: "preflight", To: core.HeadscaleVersion}, Actor: actor, Domain: domain})
}

// CancelSetup gives a set-up up. It can, until the panel restarts into the mesh.
func (m *Manager) CancelSetup(ctx context.Context, actor string) (*Status, error) {
	id := ""
	if !m.updateIf(ctx, func(o *opRecord) bool {
		if o.State != OpRunning || o.Kind != OpSetup || o.Step == "restart" || o.Step == "join" {
			return false
		}
		o.Cancel, o.Cancelling, id = true, true, o.ID
		return true
	}) {
		return nil, refuse(why("not_cancellable", "No set-up is running that could be cancelled."))
	}
	m.cfg.Audit(ctx, actor, "mesh.setup_cancelled", auditTarget, map[string]any{"operation": id})
	return m.Status(ctx)
}

func (m *Manager) cancelled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.op != nil && m.op.Cancel
}

// driveSetup runs the steps from the stored one on. The panel restarts between "restart" and
// "join": the parts of it that depend on a mesh are built at its start.
func (m *Manager) driveSetup(ctx context.Context) error {
	// With a mesh the panel stopped after storing it, only the step was not stored.
	if o := m.current(); o.Step == "restart" || o.Step == "join" || (m.cfg.Mesh != nil && !o.Cancel) {
		return m.finishSetup(ctx)
	}
	err := m.prepareSetup(ctx)
	if err == nil && !m.updateIf(ctx, func(o *opRecord) bool {
		if o.Cancel {
			return false
		}
		o.Step = "restart" // from here on it cannot be cancelled
		return true
	}) {
		err = errCancelled
	}
	if err == nil {
		m.log.Info("mesh: set up; the panel restarts to use it")
		m.cfg.Restart()
		return errRestarting
	}
	if ctx.Err() != nil {
		return err
	}
	// First: whatever happens to the rest, the panel must not start into this mesh.
	uerr := m.cfg.Store.DeleteSystemSetting(ctx, keyConfig)
	if uerr == nil || errors.Is(uerr, core.ErrNotFound) {
		uerr = m.undoSetup(ctx, true)
	}
	if ctx.Err() != nil {
		return err
	}
	if uerr != nil {
		m.leave(ctx, err)
		err = fmt.Errorf("%w; what was installed could not be removed yet: %v", err, uerr)
	} else if errors.Is(err, errCancelled) {
		err = errCancelled
	}
	if m.cfg.Mesh != nil {
		// Cancelled at the last moment, and the panel started with the mesh before it was gone.
		return m.restartWithout(ctx, err)
	}
	return err
}

// restartWithout ends a set-up that was taken back while the panel already used the mesh.
func (m *Manager) restartWithout(ctx context.Context, cause error) error {
	m.finish(ctx, cause)
	m.log.Warn("mesh: the set-up was taken back; the panel restarts without it")
	m.cfg.Restart()
	return errRestarting
}

// leave notes that the set-up's parts are still on the machine (clearLeftover).
func (m *Manager) leave(ctx context.Context, cause error) {
	m.update(ctx, func(o *opRecord) { o.Leftover = cause.Error() })
}

// leftover is the failed set-up whose parts are still on the machine.
func (m *Manager) leftover() *opRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o := m.op; o != nil && o.Kind == OpSetup && o.State == OpFailed && o.Leftover != "" {
		return new(*o)
	}
	return nil
}

// clearLeftover removes what an earlier set-up could not remove itself (the agent was away):
// it would block the next one for good.
func (m *Manager) clearLeftover(ctx context.Context) error {
	if m.leftover() == nil {
		return nil
	}
	release, err := m.cfg.Maintenance.Acquire(maintenance.Headscale)
	if err != nil {
		return nil // the next look
	}
	defer release()
	o := m.leftover() // again: now nothing else can change it
	if o == nil {
		return nil
	}
	if err := m.undoSetup(ctx, false); err != nil {
		return fmt.Errorf("what the last set-up installed could not be removed: %w", err)
	}
	if o.Cancel {
		m.forget(ctx, o.ID)
	} else {
		m.update(ctx, func(o *opRecord) { o.Error, o.Leftover = o.Leftover, "" })
	}
	m.log.Info("mesh: removed what the last set-up had left")
	return nil
}

func (m *Manager) prepareSetup(ctx context.Context) error {
	o := m.current()
	if o.Step == "preflight" {
		m.step(ctx, "dns")
	}
	if m.current().Step == "dns" {
		if err := m.waitDNS(ctx, o.Domain); err != nil {
			return err
		}
		m.update(ctx, func(o *opRecord) { o.Step, o.DNS = "certificate", nil })
		m.cfg.Certs.RetryMesh(o.Domain)
	}
	j, err := m.onMachine(ctx, "install", func(ctx context.Context) (*headscale.Input, error) {
		c, err := m.issued(ctx, o.Domain, m.cancelled)
		if err != nil {
			return nil, err
		}
		if m.cancelled() {
			return nil, errCancelled
		}
		sha, _ := leafSHA(c.CertPEM)
		m.update(ctx, func(o *opRecord) { o.Step, o.Cert = "install", sha })
		return &headscale.Input{Domain: o.Domain, CertPEM: string(c.CertPEM), KeyPEM: string(c.KeyPEM)}, nil
	})
	if err != nil {
		return err
	}
	if m.cancelled() {
		return errCancelled
	}
	m.step(ctx, "api_key")
	if err := m.waitAgent(ctx, m.cancelled); err != nil {
		return err
	}
	var k headscale.Key
	if err := m.call(ctx, "apikey", &headscale.Input{Fingerprint: j.After}, time.Minute, &k); err != nil {
		return fmt.Errorf("make an API key: %w", err)
	}
	if m.cancelled() {
		return errCancelled
	}
	// The key's record says nothing about a key in the environment: there is no mesh yet that
	// it could belong to.
	if err := storeKey(ctx, m.cfg.Store, m.cfg.Seal, k.Key, keyRecord{ExpiresAt: k.ExpiresAt.UTC(), EnvHash: hashKey(m.settings.EnvKey)}); err != nil {
		return err
	}
	sha := m.current().Cert
	r := &managedRecord{Container: m.container(), Fingerprint: j.After, PublicKey: j.PublicKey, CertMode: CertBerth, CertHost: o.Domain,
		Installed: sha, By: o.Actor, At: m.now()}
	if err := save(ctx, m.cfg.Store, keyManaged, r); err != nil {
		return err
	}
	// Last: with this the panel has a mesh after its next start.
	return save(ctx, m.cfg.Store, keyConfig, &configRecord{Domain: o.Domain, Cert: sha, At: m.now()})
}

// waitDNS returns once the name points at the panel's machine.
func (m *Manager) waitDNS(ctx context.Context, domain string) error {
	control, _, err := m.control(ctx)
	if err != nil {
		return err
	}
	ip, ok := publicIP(control)
	if !ok {
		return errors.New("the panel's machine has no public IPv4 address on record")
	}
	deadline, made := m.now().Add(dnsWait), false
	for {
		if m.cancelled() {
			return errCancelled
		}
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		addrs, rerr := m.cfg.Resolve(rctx, domain)
		cancel()
		if rerr == nil && slices.Contains(addrs, ip) {
			return nil
		}
		if rerr == nil && !made && m.cfg.EnsureDNS != nil && m.cfg.DNSManaged != nil && m.cfg.DNSManaged(ctx, domain) {
			made = true
			if err := m.cfg.EnsureDNS(ctx, domain, ip.String()); err != nil {
				m.log.Warn("mesh: create the DNS record; the admin has to add it", "domain", domain, "err", err)
			} else {
				continue
			}
		}
		if o := m.current(); o.DNS == nil {
			m.update(ctx, func(o *opRecord) { o.DNS = &DNSRecord{Name: domain, Type: "A", Value: ip.String()} })
		}
		if m.now().After(deadline) {
			if rerr != nil {
				return fmt.Errorf("%s could not be looked up: %w", domain, rerr)
			}
			return fmt.Errorf("%s does not point to %s", domain, ip)
		}
		if err := pause(ctx, 5*m.cfg.Poll); err != nil {
			return err
		}
	}
}

// finishSetup is the part after the panel's restart: its own machine joins.
func (m *Manager) finishSetup(ctx context.Context) error {
	cause := errors.New("the panel started without the new mesh: start-up flags override it")
	if m.cfg.Mesh != nil && m.settings.Source == "database" {
		m.step(ctx, "join")
		if cause = m.waitJoin(ctx); cause == nil || ctx.Err() != nil {
			if cause == nil {
				// From now on it is a Headscale like any other: a later failure never removes it.
				if err := m.waitAgent(ctx, nil); err != nil {
					m.log.Warn("mesh: forget the set-up's record on the machine", "err", err)
				} else if err := m.call(ctx, "cleanup", &headscale.Input{SetupDone: true}, time.Minute, nil); err != nil {
					m.log.Warn("mesh: forget the set-up's record on the machine", "err", err)
				}
			}
			return cause
		}
	}
	if err := m.undoSetup(ctx, true); err != nil {
		// Nodes joined, or the machine cannot be reached: the mesh stays as it is.
		if m.cfg.Mesh == nil {
			m.leave(ctx, cause)
		}
		return fmt.Errorf("%w; it was left in place: %v", cause, err)
	}
	if m.cfg.Mesh != nil {
		return m.restartWithout(ctx, cause)
	}
	return cause
}

func (m *Manager) waitJoin(ctx context.Context) error {
	deadline := m.now().Add(joinWait)
	for {
		control, _, err := m.control(ctx)
		if err == nil && control != nil && m.cfg.Mesh.Ready(control.ID) && m.cfg.Mesh.ControlIP() != "" {
			return nil
		}
		if m.now().After(deadline) {
			detail := ""
			if control != nil {
				detail = m.cfg.Mesh.JoinError(control.ID)
			}
			if detail == "" {
				detail = "no answer in " + joinWait.String()
			}
			return errors.New("the panel's machine did not join the mesh: " + detail)
		}
		if err := pause(ctx, m.cfg.Poll); err != nil {
			return err
		}
	}
}

// undoSetup removes what a set-up created on the machine, then what it stored. wait: for an
// agent that is not connected.
func (m *Manager) undoSetup(ctx context.Context, wait bool) error {
	sent := m.current().SentAt != nil
	var err error
	if wait && sent {
		err = m.waitAgent(ctx, nil)
	}
	if err == nil {
		err = m.call(ctx, "cleanup", &headscale.Input{UndoSetup: true}, 2*time.Minute, nil)
	}
	if err != nil && sent { // never sent: nothing can be there
		return err
	}
	for _, key := range []string{keyConfig, keyAPIKey} {
		if err := m.cfg.Store.DeleteSystemSetting(ctx, key); err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
	}
	return m.setRecord(ctx, nil)
}
