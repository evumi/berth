package meshadmin

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/headscale"
	"github.com/evumi/berth/internal/panel/mesh"
)

const (
	certsEvery    = time.Hour
	keyEvery      = time.Hour
	describeEvery = 15 * time.Minute
	// freshFor is how old a look at the machine may be while someone has the page open.
	freshFor = time.Minute

	expiryWarning  = 14.0 // days
	expiryCritical = 3.0
	failureShown   = 7 * 24 * time.Hour
)

// readCertificate is what a handshake with a public name shows. An invalid certificate is
// still read: its date is the finding.
func readCertificate(ctx context.Context, hostport string) (Certificate, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		host, port = hostport, "443"
	}
	out := Certificate{Host: host}
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 8 * time.Second}, Config: &tls.Config{ServerName: host, InsecureSkipVerify: true}}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return out, err
	}
	defer c.Close()
	pcs := c.(*tls.Conn).ConnectionState().PeerCertificates
	if len(pcs) == 0 {
		return out, errors.New("no certificate was sent")
	}
	leaf := pcs[0]
	at := leaf.NotAfter.UTC()
	out.NotAfter, out.Issuer = &at, leaf.Issuer.CommonName
	if len(leaf.Issuer.Organization) > 0 {
		out.Issuer = leaf.Issuer.Organization[0]
	}
	if err := leaf.VerifyHostname(host); err != nil {
		out.Error = "the certificate is for another name"
	}
	return out, nil
}

func plainVersion(v string) string {
	n, ok := core.ReleaseNumbers(v)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", n[0], n[1], n[2])
}

// check looks at what is due; force looks at everything.
func (m *Manager) check(ctx context.Context, force bool) {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	if m.Busy() {
		return // what is seen meanwhile says nothing
	}
	now := m.now()
	m.mu.Lock()
	v := m.v
	m.mu.Unlock()
	if m.cfg.Mesh != nil {
		m.checkControl(ctx)
		if force || now.Sub(v.certsAt) >= certsEvery {
			m.checkCertificates(ctx)
		}
		if force || now.Sub(v.keyAt) >= keyEvery {
			m.checkKey(ctx)
		}
		every := describeEvery
		if v.descErr != nil {
			// Usually the agent is reconnecting: both restart in an upgrade of Berth.
			every = freshFor
			if v.descErr.Code == "agent_offline" {
				if control, _, err := m.control(ctx); err == nil && control != nil && m.cfg.Agents.Connected(control.ID) {
					every = 0 // it is back
				}
			}
		}
		if force || now.Sub(v.descAt) >= every {
			m.look(ctx)
		}
	} else if force || (!v.setupAt.IsZero() && now.Sub(v.setupAt) >= describeEvery) || (m.leftover() != nil && now.Sub(v.setupAt) >= freshFor) {
		m.lookForSetup(ctx)
	}
}

func (m *Manager) checkControl(ctx context.Context) {
	c := m.cfg.Mesh.Client()
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	err := c.Healthy(ctx)
	version := ""
	var nodes []mesh.Node
	var ae *mesh.APIError
	if errors.As(err, &ae) && ae.Status < 500 {
		err = nil // a proxy in front that passes only the API: the API's answer counts
	}
	if err == nil {
		if raw, verr := c.Version(ctx); verr == nil {
			version = plainVersion(raw)
		}
		nodes, err = c.ListNodes(ctx)
	}
	if m.Busy() {
		return // it began meanwhile
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	health, msg := HealthOK, ""
	switch {
	case errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403):
		// It runs; the key is what is wrong.
		m.v.key.Error = "Headscale refuses the panel's API key"
	case err != nil:
		health, msg = HealthDown, err.Error()
	default:
		m.v.key.Error = ""
	}
	if health != m.v.health {
		m.v.healthSince = now
	}
	m.v.health, m.v.healthErr, m.v.checkedAt = health, msg, now
	if health == HealthOK {
		m.v.version = version
	}
	if err == nil {
		m.v.hsNodes, m.v.total, m.v.online = nodes, len(nodes), 0
		for _, n := range nodes {
			if n.Online {
				m.v.online++
			}
		}
	}
}

func (m *Manager) checkCertificates(ctx context.Context) {
	out := map[string]Certificate{}
	for _, h := range m.publicHosts() {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		c, err := m.cfg.ReadCertificate(cctx, h)
		cancel()
		if err != nil {
			c.Error = "it could not be read: " + err.Error()
		}
		if c.Host == "" {
			c.Host = h
		}
		out[c.Host] = c
	}
	m.mu.Lock()
	m.v.certs, m.v.certsAt = out, m.now()
	m.mu.Unlock()
}

// publicHosts are the names nodes reach Headscale by over TLS, as host or host:port.
func (m *Manager) publicHosts() []string {
	var out []string
	add := func(h string) {
		if h != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	if login := m.cfg.Settings.LoginServer; strings.HasPrefix(login, "https://") {
		host := hostOf(login)
		if rest := strings.TrimPrefix(login, "https://"); strings.Contains(rest, ":") {
			if _, port, err := net.SplitHostPort(strings.TrimRight(rest, "/")); err == nil && port != "443" {
				add(net.JoinHostPort(host, port))
				host = ""
			}
		}
		add(host)
	}
	for _, h := range m.cfg.PublicHosts {
		add(strings.ToLower(strings.TrimSuffix(h, ".")))
	}
	return out
}

func (m *Manager) checkKey(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	keys, err := m.cfg.Mesh.Client().APIKeys(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		return // health and the key's own error are told by checkControl
	}
	m.v.keyAt = m.now()
	for _, k := range keys {
		if k.Names(m.settings.APIKey) {
			m.v.keyID, m.v.key.Prefix = k.ID, strings.TrimSuffix(k.Prefix, "-***")
			if !k.Expiration.IsZero() {
				at := k.Expiration.UTC()
				m.v.key.ExpiresAt = &at
			}
		}
	}
}

// look has root describe the Headscale on the panel's machine.
func (m *Manager) look(ctx context.Context) {
	var d headscale.Description
	n, nodes, err := m.control(ctx)
	var not *Reason
	if err == nil {
		if not = m.agentReady(n); not == nil {
			err = m.call(ctx, "describe", nil, time.Minute, &d)
		}
	}
	if err != nil {
		r := why("check_failed", "The check failed: "+err.Error()+".", "detail", err.Error())
		not = &r
	}
	var reasons []Reason
	if not == nil {
		reasons = m.adoptable(ctx, &d, nodes)
	}
	if m.Busy() {
		return
	}
	m.mu.Lock()
	m.v.descAt, m.v.descErr = m.now(), not
	if not == nil {
		m.v.desc, m.v.adopt = &d, reasons
	}
	m.mu.Unlock()
	if not == nil {
		m.settleFrom(ctx, &d)
		m.settleCertificate(ctx, &d)
	}
}

// adoptable is why Berth cannot take over what root described (empty: it can).
func (m *Manager) adoptable(ctx context.Context, d *headscale.Description, nodes []core.Node) []Reason {
	if !d.Found {
		return []Reason{why("not_found", "No container named "+d.Container+" exists on the panel's machine.")}
	}
	if !d.Running {
		return []Reason{why("not_running", "Container "+d.Container+" is not running.")}
	}
	var out []Reason
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	c := m.cfg.Mesh.Client()
	switch key, err := c.PublicKey(ctx); {
	case err != nil || d.PublicKey == "":
		out = append(out, why("identity_unknown", "It could not be confirmed that the container is the Headscale the panel uses."))
	case key != d.PublicKey:
		return []Reason{why("not_same_instance", "The container on the panel's machine is not the Headscale the panel uses.")}
	}
	out = append(out, d.Problems...)
	if users, err := c.Users(ctx, ""); err != nil {
		out = append(out, why("check_failed", "The check failed: Headscale's users could not be read.", "detail", "Headscale's users could not be read"))
	} else if slices.ContainsFunc(users, func(u mesh.User) bool { return u.Name != mesh.DefaultUser }) {
		out = append(out, why("foreign_users", "Headscale has users that are not Berth's, so more than this platform depends on it."))
	}
	if hs, err := c.ListNodes(ctx); err == nil && slices.ContainsFunc(hs, func(n mesh.Node) bool { return m.foreign(n, nodes) }) {
		out = append(out, why("foreign_nodes", "Headscale has nodes that are not Berth's, so more than this platform depends on it."))
	}
	return out
}

func (m *Manager) foreign(n mesh.Node, nodes []core.Node) bool {
	if n.User != nil && n.User.Name == mesh.DefaultUser {
		return false
	}
	if slices.Contains(n.Tags, mesh.TagWorker) || slices.Contains(n.Tags, mesh.TagIngress) || (n.IPv4() != "" && n.IPv4() == m.cfg.Mesh.ControlIP()) {
		return false
	}
	return !slices.ContainsFunc(nodes, func(b core.Node) bool { return n.HasIP(b.BackendIP) })
}

func (m *Manager) lookForSetup(ctx context.Context) {
	var s headscale.Setup
	err := m.clearLeftover(ctx)
	if err == nil {
		err = m.call(ctx, "preflight", nil, time.Minute, &s)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.v.setupAt = m.now()
	m.v.setup, m.v.setupErr = &s, nil
	if err != nil {
		r := why("check_failed", "The check failed: "+err.Error()+".", "detail", err.Error())
		m.v.setup, m.v.setupErr = nil, &r
	}
}

// Check looks at everything now.
func (m *Manager) Check(ctx context.Context) (*Status, error) {
	m.check(ctx, true)
	return m.Status(ctx)
}

// drift is how the managed container differs from the record (nil: it does not, or nothing
// is known).
func (m *Manager) drift() *Reason {
	m.mu.Lock()
	defer m.mu.Unlock()
	return driftOf(m.managed, m.v.desc)
}

func driftOf(r *managedRecord, d *headscale.Description) *Reason {
	if r == nil || d == nil {
		return nil
	}
	var out Reason
	switch {
	case !d.Found:
		out = why("not_found", "The container "+r.Container+" no longer exists.")
	case d.PublicKey != "" && r.PublicKey != "" && d.PublicKey != r.PublicKey:
		out = why("not_same_instance", "The container now runs another Headscale (its key changed).")
	case d.Fingerprint != r.Fingerprint:
		out = why("drift", "The container was changed outside Berth.")
	default:
		return nil
	}
	return &out
}

// Status is what the page shows. It never waits for the network.
func (m *Manager) Status(ctx context.Context) (*Status, error) {
	if m == nil {
		return &Status{Mode: ModeDisabled, Health: HealthUnknown, Certificates: []Certificate{}, Issues: []Issue{}, Upgrade: Upgrade{Target: core.HeadscaleVersion, Blocked: []Reason{}, RelayedNodes: []NodeRef{}}}, nil
	}
	control, nodes, err := m.control(ctx)
	if err != nil {
		return nil, err
	}
	busy := m.Busy()
	moving := m.cfg.PanelMoving != nil && m.cfg.PanelMoving(ctx)
	var memory *int
	if control != nil && m.cfg.Mesh != nil && m.cfg.Metrics != nil {
		if ps, err := m.cfg.Metrics.LatestNodeMetrics(ctx, m.now().Add(-5*time.Minute)); err == nil {
			memory = ps[control.ID].HeadscaleMB
		}
	}
	var setup *SetupInfo
	if m.cfg.Mesh == nil {
		setup = m.setupInfo(ctx, control, nodes)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	v, now := m.v, m.now()
	seenAt := v.descAt
	if m.cfg.Mesh == nil {
		seenAt = v.setupAt
	}
	if !busy && now.Sub(seenAt) >= freshFor {
		// Someone is looking: the next round looks at the machine again.
		m.v.descAt, m.v.setupAt = time.Time{}, time.Unix(1, 0)
		if m.cfg.Mesh == nil || !v.descAt.IsZero() {
			m.kick()
		}
	}
	s := &Status{Mode: ModeDisabled, ConfigSource: m.settings.Source, LoginServer: m.settings.LoginServer, Health: HealthUnknown,
		Certificates: []Certificate{}, Issues: []Issue{}, Setup: setup,
		Upgrade: Upgrade{Target: core.HeadscaleVersion, Blocked: []Reason{}, RelayedNodes: []NodeRef{}}}
	if m.op != nil {
		o := m.op.Operation
		if o.MissingNodes == nil {
			o.MissingNodes = []NodeRef{}
		}
		s.Operation = &o
	}
	if m.cfg.PrivateNetwork != nil {
		s.PrivateNetwork = m.cfg.Mesh == nil && m.cfg.PrivateNetwork(nodes)
	}
	if m.cfg.Mesh == nil {
		return s, nil
	}
	s.Mode, s.Container, s.MemoryMB = ModeExternal, m.cfg.Container, memory
	if !busy {
		s.Health, s.HealthError = v.health, v.healthErr
		if !v.healthSince.IsZero() {
			s.HealthSince = new(v.healthSince)
		}
	}
	s.Version, s.NodesOnline, s.NodesTotal = v.version, v.online, v.total
	if !v.checkedAt.IsZero() {
		s.CheckedAt = new(v.checkedAt)
	}
	s.APIKey = v.key
	s.APIKey.Source = m.settings.KeySource
	drift := driftOf(m.managed, v.desc)
	for _, h := range slices.Sorted(mapKeys(v.certs)) {
		c := v.certs[h]
		if m.managed != nil && v.desc != nil && v.desc.CertDisk != nil && v.desc.CertServed != nil && h == v.desc.Endpoint.ServerName {
			c.RestartNeeded = v.desc.CertDisk.SHA256 != v.desc.CertServed.SHA256
		}
		s.Certificates = append(s.Certificates, c)
	}
	if v.desc != nil && v.desc.Previous != nil && m.managed != nil && drift == nil {
		s.Upgrade.Previous, s.Upgrade.PreviousUntil = v.desc.Previous.Version, new(v.desc.Previous.Until)
	}
	if r := m.managed; r != nil {
		s.Mode, s.Container, s.ManagedAt, s.CertMode = ModeManaged, r.Container, new(r.At), r.CertMode
		s.Drift = drift
		s.APIKey.Rotates = m.settings.KeySource == "database"
		if r.CertMode == CertFiles {
			s.CertBerthBlocked = m.certBlocked(v.desc)
		}
		s.Upgrade.Blocked = m.upgradeBlocked(control, v, drift, moving)
		s.Upgrade.Available = v.version != "" && beforeVersion(v.version, core.HeadscaleVersion)
	} else {
		a := &Adoption{Reasons: []Reason{}}
		switch {
		case v.descErr != nil:
			a.Reasons = append(a.Reasons, *v.descErr)
		case v.desc != nil:
			a.Reasons = append(a.Reasons, v.adopt...)
			a.Available = len(v.adopt) == 0
		}
		if !v.descAt.IsZero() {
			a.CheckedAt = new(v.descAt)
		}
		s.Adoption = a
	}
	for _, n := range nodes {
		if n.MeshRelayed && n.Status == core.NodeOnline {
			s.Upgrade.RelayedNodes = append(s.Upgrade.RelayedNodes, nodeRef(n))
		}
	}
	s.Issues = m.issues(nodes, s)
	return s, nil
}

func mapKeys[V any](in map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range in {
			if !yield(k) {
				return
			}
		}
	}
}

func nodeRef(n core.Node) NodeRef {
	name := n.Name
	if name == "" {
		name = n.ID
	}
	return NodeRef{ID: n.ID, Name: name}
}

func beforeVersion(v, than string) bool {
	before, known := core.ReleaseBefore(v, than)
	return known && before
}

func atLeast(v, than string) bool {
	before, known := core.ReleaseBefore(v, than)
	return known && !before
}

// certBlocked is why Berth cannot take the certificate over. The caller holds mu.
func (m *Manager) certBlocked(d *headscale.Description) *Reason {
	var r Reason
	host := hostOf(m.cfg.Settings.LoginServer)
	switch {
	case m.cfg.Certs == nil:
		r = why("no_acme", "The panel does not issue certificates (--no-acme).")
	case slices.ContainsFunc(m.cfg.PublicHosts, func(h string) bool { return !strings.EqualFold(strings.TrimSuffix(h, "."), host) }):
		r = why("derp_host", "The DERP server has a name of its own, and Headscale serves one certificate for both.")
	case d != nil && d.CertSingleFile:
		r = why("single_file_mount", "The certificate is mounted as single files, which cannot be replaced under a running container.")
	case d != nil && d.CertDisk == nil:
		r = why("check_failed", "The check failed: Headscale reads no certificate from files.", "detail", "Headscale reads no certificate from files")
	default:
		return nil
	}
	return &r
}

// upgradeBlocked are the reasons an upgrade cannot start now. The caller holds mu.
func (m *Manager) upgradeBlocked(control *core.Node, v view, drift *Reason, moving bool) []Reason {
	out := []Reason{}
	if v.version != "" && atLeast(v.version, core.HeadscaleVersion) {
		out = append(out, why("already_current", "Headscale is already "+v.version+"."))
	}
	out = append(out, m.blocked(control, v, drift, moving)...)
	return out
}

func (m *Manager) blocked(control *core.Node, v view, drift *Reason, moving bool) []Reason {
	var out []Reason
	switch m.cfg.Maintenance.Holder() {
	case "":
		if moving {
			out = append(out, why("panel_moving", "The panel is being moved to another node."))
		}
	case "headscale":
		out = append(out, why("operation_running", "Another operation on Headscale is running."))
	case "agents":
		out = append(out, why("agents_updating", "The agents are being updated."))
	case "panel_move":
		out = append(out, why("panel_moving", "The panel is being moved to another node."))
	default:
		out = append(out, why("panel_updating", "The panel is being upgraded."))
	}
	if r := m.agentReady(control); r != nil {
		out = append(out, *r)
	}
	if drift != nil {
		out = append(out, why("drift", "The container was changed outside Berth. Look at it and take it over again."))
	}
	return out
}

func days(until time.Time, now time.Time) float64 { return until.Sub(now).Hours() / 24 }

// issues are what the page points out. The caller holds mu.
func (m *Manager) issues(nodes []core.Node, s *Status) []Issue {
	out := []Issue{}
	add := func(code, severity, message string, ns []NodeRef, params ...string) {
		r := why(code, message, params...)
		out = append(out, Issue{Code: code, Severity: severity, Message: message, Params: r.Params, Nodes: ns})
	}
	v, now := s.Version, m.now()
	if s.Health == HealthDown {
		add(IssueDown, SeverityCritical, "Headscale does not answer. Direct connections stay up; relayed nodes are cut off, and no node can join.", nil, "since", s.HealthSince.Format(time.RFC3339))
	}
	newer, older, ancient := tailscales(nodes)
	if v != "" && beforeVersion(v, core.HeadscaleFirstMixed) {
		if len(newer) > 0 && len(older) > 0 {
			add(IssueVersionConflict, SeverityCritical, "Headscale "+v+" cannot connect Tailscale "+core.TailscaleNewHandshake+" and later with older versions: these nodes do not reach the others.", newer, "version", v, "min_version", core.HeadscaleFirstMixed)
		} else if len(newer) == 0 {
			add(IssueHoldTailscale, SeverityInfo, "Do not upgrade Tailscale on the nodes to "+core.TailscaleNewHandshake+" or later before Headscale is "+core.HeadscaleFirstMixed+" or later.", nil, "version", v, "min_version", core.HeadscaleFirstMixed)
		}
	}
	if v != "" && beforeVersion(v, core.HeadscaleFirstPatched) {
		add(IssueInsecure, SeverityWarning, "Headscale "+v+" lacks security fixes.", nil, "version", v, "min_version", core.HeadscaleFirstPatched)
	}
	if v != "" && atLeast(v, core.HeadscaleUnsupported) {
		add(IssueUnverified, SeverityWarning, "Headscale "+v+" is not verified with this release of Berth.", nil, "version", v)
	}
	if len(ancient) > 0 {
		add(IssueOldTailscale, SeverityWarning, "Tailscale on these nodes is older than Headscale serves.", ancient, "min_version", core.TailscaleOldest)
	}
	for _, c := range s.Certificates {
		if c.NotAfter != nil {
			if d := days(*c.NotAfter, now); d < expiryWarning {
				sev := SeverityWarning
				if d < expiryCritical {
					sev = SeverityCritical
				}
				add(IssueCertExpiring, sev, "The certificate of "+c.Host+" expires at "+c.NotAfter.Format(time.RFC3339)+".", nil, "host", c.Host, "days", strconv.Itoa(int(math.Floor(d))))
			}
		}
		if c.RestartNeeded {
			add(IssueCertRestart, SeverityWarning, "The certificate of "+c.Host+" was renewed; Headscale loads it when it restarts.", nil, "host", c.Host)
		}
	}
	if at := s.APIKey.ExpiresAt; at != nil {
		if d := days(*at, now); d < expiryWarning && !(s.APIKey.Rotates && d > 7) {
			sev := SeverityWarning
			if d < 0 {
				sev = SeverityCritical
			}
			add(IssueKeyExpiring, sev, "The panel's Headscale API key expires at "+at.Format(time.RFC3339)+".", nil, "days", strconv.Itoa(int(math.Floor(d))))
		}
	}
	if s.APIKey.Error != "" {
		add(IssueKeyRefused, SeverityCritical, s.APIKey.Error+".", nil)
	}
	if o := s.Operation; m.upgradeFailed() {
		code := IssueUpgradeFailed
		if o.Kind == OpRollback {
			code = IssueRollbackFailed
		}
		add(code, SeverityCritical, "The Headscale "+o.Kind+" from "+o.From+" to "+o.To+" did not succeed.", nil, "from", o.From, "to", o.To, "state", o.State)
	}
	if o := s.Operation; o != nil && o.State == OpDone && len(o.MissingNodes) > 0 {
		var still []NodeRef
		for _, n := range o.MissingNodes {
			if !m.nodeOnline(n, nodes) {
				still = append(still, n)
			}
		}
		if len(still) > 0 {
			add(IssueNodesMissing, SeverityWarning, "These nodes did not come back to the mesh after the last operation.", still)
		}
	}
	if m.managed != nil && m.managed.Overwritten {
		add(IssueCertOverwritten, SeverityWarning, "Something else replaced the certificate Berth installed; Berth no longer writes it.", nil, "host", m.managed.CertHost)
	}
	if m.settings.KeySource == "database" && m.settings.EnvKey != "" {
		add(IssueEnvKeyUnused, SeverityInfo, "BERTH_HEADSCALE_API_KEY is no longer used and can be removed.", nil)
	}
	return out
}

// nodeOnline looks a missing node up in Headscale's own list. The caller holds mu.
func (m *Manager) nodeOnline(ref NodeRef, nodes []core.Node) bool {
	return slices.ContainsFunc(m.v.hsNodes, func(n mesh.Node) bool {
		return n.Online && (n.ID == ref.ID || slices.ContainsFunc(nodes, func(b core.Node) bool { return b.ID == ref.ID && n.HasIP(b.BackendIP) }))
	})
}

func tailscales(nodes []core.Node) (newer, older, ancient []NodeRef) {
	for _, n := range nodes {
		v := n.TailscaleVersion
		switch {
		case v == "" || n.Status != core.NodeOnline:
		case atLeast(v, core.TailscaleNewHandshake):
			newer = append(newer, nodeRef(n))
		default:
			older = append(older, nodeRef(n))
			if beforeVersion(v, core.TailscaleOldest) {
				ancient = append(ancient, nodeRef(n))
			}
		}
	}
	return newer, older, ancient
}

// upgradeFailed: the last operation was a change of version that did not succeed, lately. The
// caller holds mu.
func (m *Manager) upgradeFailed() bool {
	o := m.op
	return o != nil && (o.Kind == OpUpgrade || o.Kind == OpRollback) && (o.State == OpFailed || o.State == OpRolledBack) &&
		o.FinishedAt != nil && m.now().Sub(*o.FinishedAt) < failureShown
}

// Alerts is the mesh as the alert rules judge it (alerts.Config.Mesh). A condition that ended
// stays listed as inactive: that is what sends the recovery notice.
func (m *Manager) Alerts() []alerts.MeshCondition {
	if m == nil || m.cfg.Mesh == nil {
		return []alerts.MeshCondition{}
	}
	nodes, err := m.cfg.Store.ListNodes(context.Background())
	busy := m.Busy()
	m.mu.Lock()
	defer m.mu.Unlock()
	v, now := m.v, m.now()
	down := alerts.MeshCondition{Kind: alerts.KindMeshControlDown, Unknown: busy || v.health == HealthUnknown, Active: v.health == HealthDown, Since: v.healthSince, Detail: v.healthErr}
	conflict := alerts.MeshCondition{Kind: alerts.KindMeshVersionConflict, Unknown: busy || err != nil || v.version == ""}
	if newer, older, _ := tailscales(nodes); beforeVersion(v.version, core.HeadscaleFirstMixed) && len(newer) > 0 && len(older) > 0 {
		conflict.Active = true
		conflict.Detail = "Headscale " + v.version + " cannot connect Tailscale " + core.TailscaleNewHandshake + " and later with older versions. Upgrade Headscale to " + core.HeadscaleFirstMixed + " or later."
		for _, n := range newer {
			conflict.Nodes = append(conflict.Nodes, n.Name)
		}
	}
	out := []alerts.MeshCondition{down, conflict}
	if v.certsAt.IsZero() {
		out = append(out, alerts.MeshCondition{Kind: alerts.KindMeshCertExpiring, Unknown: true})
	}
	for _, h := range slices.Sorted(mapKeys(v.certs)) {
		c := v.certs[h]
		mc := alerts.MeshCondition{Kind: alerts.KindMeshCertExpiring, Host: h, Unknown: c.NotAfter == nil}
		if c.NotAfter != nil {
			mc.Active, mc.DaysLeft = true, days(*c.NotAfter, now)
		}
		out = append(out, mc)
	}
	key := alerts.MeshCondition{Kind: alerts.KindMeshAPIKeyExpiring, Unknown: v.key.ExpiresAt == nil}
	if at := v.key.ExpiresAt; at != nil {
		key.Active, key.DaysLeft = true, days(*at, now)
	}
	if v.key.Error != "" {
		// As good as expired, whatever its date says; the notice says so below zero days.
		key.Unknown, key.Active, key.DaysLeft, key.Detail = false, true, min(key.DaysLeft, -0.01), v.key.Error+"."
	}
	failed := alerts.MeshCondition{Kind: alerts.KindMeshUpgradeFailed, Unknown: busy, Active: m.upgradeFailed()}
	if failed.Active {
		failed.Since, failed.Detail = *m.op.FinishedAt, m.op.Error
	}
	return append(out, key, failed)
}

func publicIP(n *core.Node) (netip.Addr, bool) {
	if n == nil {
		return netip.Addr{}, false
	}
	for _, raw := range []string{n.PublicIP, n.PublicAddress} {
		if ip, err := netip.ParseAddr(strings.TrimSpace(raw)); err == nil && ip.IsGlobalUnicast() && !ip.IsPrivate() {
			return ip.Unmap(), true
		}
	}
	return netip.Addr{}, false
}
