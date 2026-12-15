package eastwest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// Database external access (ARCHITECTURE "Database external access"): a database container
// publishes its port on every host address at a fixed host port (docker.LabelExternal records
// them). The BERTH-EXTERNAL chains, written in the same iptables-restore document as the
// isolation chains, let only the allowed source ranges reach those ports:
//
//   - forwarded (DOCKER-USER, after Docker's DNAT): to the container's bridge, TCP, conntrack
//     state DNAT with the original destination port = the host port and the reply source port =
//     the container port, from an allowed range → continue; any other source → DROP.
//   - to the host (INPUT): the same host port arriving on any interface but loopback (Docker's
//     userland proxy, e.g. IPv6 clients of an IPv4-only network) → allowed ranges only.
//
// An empty allowlist writes no rule for that port (every address may connect).

// Chains for external ports.
const (
	ChainExternal      = "BERTH-EXTERNAL"       // jumped to from DOCKER-USER
	ChainExternalInput = "BERTH-EXTERNAL-INPUT" // jumped to from INPUT
)

// ExternalRule is one external port to filter.
type ExternalRule struct {
	// Host: the port is the dataplane's own listener (no container, no DNAT): only the
	// INPUT chain matches it, and allowed sources are accepted there, so a host firewall in
	// INPUT does not close a port Docker's DNAT used to route around it.
	Host           bool
	Bridge         string // the container's network interface
	Protocol       string // "" or "tcp", or "udp"
	HostPort       uint16
	ContainerPort  uint16
	Allow          []netip.Prefix // empty: every address, unless Closed
	RateLimitPPS   int            // >0: per-srcip iptables hashlimit (packets/sec)
	RateLimitBurst int            // >0: hashlimit burst (default max(2*pps, 50))
	// Closed: no source may connect (a list whose entries were all unreadable must not mean
	// "open to everyone").
	Closed bool
}

func (r ExternalRule) proto() string {
	if r.Protocol == "udp" {
		return "udp"
	}
	return "tcp"
}

// ExternalContainer is a container with external ports, as Docker lists it.
type ExternalContainer struct {
	ID         string
	InstanceID string
	Network    string
	Specs      []docker.ExternalSpec
	Running    bool
	Created    int64 // unix seconds
}

// ExternalSource lists containers with external ports (DockerAPI in production).
type ExternalSource interface {
	ListExternal(ctx context.Context) ([]ExternalContainer, error)
}

// ListExternal lists managed containers labelled with external ports, running or not (the
// rules are harmless for a stopped one and must exist before a restart).
func (d DockerAPI) ListExternal(ctx context.Context) ([]ExternalContainer, error) {
	res, err := d.Client.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: client.Filters{}.Add("label", docker.LabelExternal),
	})
	if err != nil {
		return nil, fmt.Errorf("list containers with external ports: %w", err)
	}
	var out []ExternalContainer
	for _, c := range res.Items {
		if c.Labels[docker.LabelInstance] == "" {
			continue // not a managed container: the label is agent-owned
		}
		specs, err := docker.ParseExternalLabel(c.Labels[docker.LabelExternal])
		if err != nil {
			continue
		}
		var attached []string
		if c.NetworkSettings != nil {
			for name := range c.NetworkSettings.Networks {
				attached = append(attached, name)
			}
		}
		out = append(out, ExternalContainer{ID: c.ID, InstanceID: c.Labels[docker.LabelInstance], Network: docker.ContainerNetwork(c.HostConfig.NetworkMode, attached), Specs: specs,
			Running: string(c.State) == "running", Created: c.Created})
	}
	return out, nil
}

// renderExternal appends the external chains' rules for one family.
func renderExternal(w func(string, ...any), rules []ExternalRule, bridges []string, is4 bool) error {
	rs := append([]ExternalRule(nil), rules...)
	sort.Slice(rs, func(i, j int) bool {
		if rs[i].HostPort != rs[j].HostPort {
			return rs[i].HostPort < rs[j].HostPort
		}
		if rs[i].proto() != rs[j].proto() {
			return rs[i].proto() < rs[j].proto()
		}
		return rs[i].Bridge < rs[j].Bridge
	})
	for _, r := range rs {
		if r.Protocol != "" && r.Protocol != "tcp" && r.Protocol != "udp" {
			return fmt.Errorf("external protocol %q", r.Protocol)
		}
		if !r.Host && !ifaceRE.MatchString(r.Bridge) {
			return fmt.Errorf("bridge name %q", r.Bridge)
		}
	}
	for _, chain := range []string{ChainExternal, ChainExternalInput} {
		for _, r := range rs {
			if r.Host {
				if chain == ChainExternalInput && r.HostPort != 0 {
					renderHostExternal(w, r, bridges, is4)
				}
				continue
			}
			if r.HostPort == 0 || r.ContainerPort == 0 || (len(r.Allow) == 0 && !r.Closed && r.RateLimitPPS <= 0) {
				continue
			}
			proto := r.proto()
			// Matched on the conntrack tuple like the isolation chain: the original destination
			// port is the host port, the reply comes from the container port.
			match := fmt.Sprintf("-o %s -p %s -m conntrack --ctstate DNAT --ctorigdstport %d --ctreplsrcport %d", r.Bridge, proto, r.HostPort, r.ContainerPort)
			hashTag := "f"
			if chain == ChainExternalInput {
				match = fmt.Sprintf("! -i lo -p %s --dport %d", proto, r.HostPort)
				hashTag = "i"
			}
			if !r.Closed && r.RateLimitPPS > 0 {
				pps := min(r.RateLimitPPS, 10000)
				burst := r.RateLimitBurst
				if burst <= 0 {
					burst = max(pps*2, 50)
				}
				// Linux xt_hashlimit caps burst at 10000 and name at 15 chars (IFNAMSIZ-1).
				burst = min(burst, 10000)
				protoTag := byte('t')
				if proto == "udp" {
					protoTag = 'u'
				}
				w("-A %s %s -m hashlimit --hashlimit-above %d/sec --hashlimit-burst %d --hashlimit-mode srcip --hashlimit-name bp_%s_%c_%d -j DROP",
					chain, match, pps, burst, hashTag, protoTag, r.HostPort)
			}
			if len(r.Allow) == 0 && !r.Closed {
				continue
			}
			allow := append([]netip.Prefix(nil), r.Allow...)
			sort.Slice(allow, func(i, j int) bool { return allow[i].String() < allow[j].String() })
			for _, p := range allow {
				if p.Addr().Is4() == is4 {
					w("-A %s -s %s %s -j RETURN", chain, p.Masked(), match)
				}
			}
			w("-A %s %s -j DROP", chain, match)
		}
	}
	return nil
}

// renderHostExternal writes a dataplane listener's INPUT rules: from a Berth or sandbox bridge,
// nothing here (BERTH-ISOLATION-INPUT / BERTH-SBX-IN, jumped to after this chain, drops a
// container dialling the host); from anywhere else, allowed ranges (every address when the list
// is empty) accepted, the rest dropped.
func renderHostExternal(w func(string, ...any), r ExternalRule, bridges []string, is4 bool) {
	proto := r.proto()
	match := fmt.Sprintf("! -i lo -p %s --dport %d", proto, r.HostPort)
	hasSbx := false
	sbxBr := SandboxBridgePrefix + "+"
	for _, b := range bridges {
		if b == sbxBr {
			hasSbx = true
		}
		w("-A %s -i %s -p %s --dport %d -j RETURN", ChainExternalInput, b, proto, r.HostPort)
	}
	if !hasSbx {
		w("-A %s -i %s -p %s --dport %d -j RETURN", ChainExternalInput, sbxBr, proto, r.HostPort)
	}
	if r.Closed {
		w("-A %s %s -j DROP", ChainExternalInput, match)
		return
	}
	if len(r.Allow) == 0 {
		w("-A %s %s -j ACCEPT", ChainExternalInput, match)
		return
	}
	allow := append([]netip.Prefix(nil), r.Allow...)
	sort.Slice(allow, func(i, j int) bool { return allow[i].String() < allow[j].String() })
	for _, p := range allow {
		if p.Addr().Is4() == is4 {
			w("-A %s -s %s %s -j ACCEPT", ChainExternalInput, p.Masked(), match)
		}
	}
	w("-A %s %s -j DROP", ChainExternalInput, match)
}

// externalState is the persisted allowlist overrides (SetExternalAllowlist): the container's
// label keeps the list it was created with, this file the one the panel set since.
type externalState struct {
	Containers map[string][]docker.ExternalSpec `json:"containers"` // container id -> specs
}

func (m *Manager) loadExternalState() {
	m.extOverride = map[string][]docker.ExternalSpec{}
	if m.cfg.ExternalStateFile == "" {
		return
	}
	b, err := os.ReadFile(m.cfg.ExternalStateFile)
	if err != nil {
		return
	}
	var st externalState
	if json.Unmarshal(b, &st) != nil {
		m.cfg.Log.Warn("ignoring an unreadable external allowlist state file", "file", m.cfg.ExternalStateFile)
		return
	}
	if st.Containers != nil {
		m.extOverride = st.Containers
	}
}

func (m *Manager) saveExternalStateLocked() error {
	if m.cfg.ExternalStateFile == "" {
		return nil
	}
	b, err := json.Marshal(externalState{Containers: m.extOverride})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.cfg.ExternalStateFile), 0o700); err != nil {
		return err
	}
	tmp := m.cfg.ExternalStateFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.cfg.ExternalStateFile)
}

// pendingExternal is a container about to be created: its rules go in before it starts, so the
// port is never open to everyone in between.
type pendingExternal struct {
	network string
	specs   []docker.ExternalSpec
}

func specsFrom(ports []*agentpb.ExternalPort) []docker.ExternalSpec {
	out := make([]docker.ExternalSpec, 0, len(ports))
	for _, p := range ports {
		proto := ""
		if p.GetProtocol() == "udp" {
			proto = "udp"
		}
		out = append(out, docker.ExternalSpec{
			HostPort:       int(p.GetHostPort()),
			ContainerPort:  int(p.GetContainerPort()),
			Protocol:       proto,
			AllowCIDRs:     append([]string(nil), p.GetAllowCidrs()...),
			RateLimitPPS:   int(p.GetRateLimitPps()),
			RateLimitBurst: int(p.GetRateLimitBurst()),
			Closed:         p.GetClosed(),
		})
	}
	return out
}

// ErrAllowlistNotEnforced: a port's allowlist restricts its sources, but the node cannot write
// the rules that enforce it, so the container must not start with the port published.
var ErrAllowlistNotEnforced = errors.New("external port allowlist is not enforced on this node")

// Restricted reports whether p needs firewall rules before it is published: a closed port or
// any allowlist. Even 0.0.0.0/0 alone still drops IPv6 sources, so only an empty list is open.
func Restricted(p *agentpb.ExternalPort) bool {
	return p.GetClosed() || len(p.GetAllowCidrs()) > 0
}

// PrepareExternal writes the rules for a container that RunContainer is about to create with
// external ports. Call the returned func once RunContainer returned (the container's label
// carries the rules from then on). A restricted port the node cannot enforce fails with
// ErrAllowlistNotEnforced and must not be started; an open port keeps the error of the rule
// write as a warning.
func (m *Manager) PrepareExternal(ctx context.Context, instanceID, network string, ports []*agentpb.ExternalPort) (func(), error) {
	if len(ports) == 0 {
		return func() {}, nil
	}
	if err := docker.ValidateExternalPorts(ports); err != nil {
		return func() {}, err
	}
	limited := false
	for _, p := range ports {
		limited = limited || Restricted(p)
	}
	if limited {
		if ok, why, _ := m.ExternalAllowlist(); !ok {
			return func() {}, fmt.Errorf("%w: %s", ErrAllowlistNotEnforced, why)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.extPending == nil {
		m.extPending = map[string]pendingExternal{}
	}
	m.extPending[instanceID] = pendingExternal{network: network, specs: specsFrom(ports)}
	err := m.rulesLocked(ctx)
	if limited && err == nil {
		if ok, why, _ := m.ExternalAllowlist(); !ok {
			err = fmt.Errorf("%w: %s", ErrAllowlistNotEnforced, why)
		}
	}
	if err != nil && limited {
		delete(m.extPending, instanceID)
		return func() {}, fmt.Errorf("%w: %v", ErrAllowlistNotEnforced, err)
	}
	done := func() {
		m.mu.Lock()
		delete(m.extPending, instanceID)
		m.mu.Unlock()
	}
	return done, err
}

// ErrNoExternal: the container has no such external ports.
var ErrNoExternal = errors.New("the container has no such external ports")

// SetExternalAllowlist replaces the allowlists of a running container's external ports and
// rewrites the rules. The ports must be the ones the container was created with.
func (m *Manager) SetExternalAllowlist(ctx context.Context, req *agentpb.SetExternalAllowlist) error {
	if err := docker.ValidateExternalPorts(req.GetExternalPorts()); err != nil {
		return err
	}
	if m.cfg.External == nil {
		return errors.New("external access is not available on this node")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cs, err := m.cfg.External.ListExternal(ctx)
	if err != nil {
		return err
	}
	var c *ExternalContainer
	for i := range cs {
		if cs[i].ID == req.GetContainerId() || (req.GetContainerId() == "" && cs[i].InstanceID == req.GetInstanceId()) {
			c = &cs[i]
			break
		}
	}
	if c == nil || c.InstanceID != req.GetInstanceId() {
		return fmt.Errorf("container of instance %s: %w", req.GetInstanceId(), ErrNoExternal)
	}
	want := specsFrom(req.GetExternalPorts())
	if !samePorts(c.Specs, want) {
		return fmt.Errorf("instance %s: %w (ports change only with a new container)", req.GetInstanceId(), ErrNoExternal)
	}
	if m.extOverride == nil {
		m.extOverride = map[string][]docker.ExternalSpec{}
	}
	m.extOverride[c.ID] = want
	err = m.saveExternalStateLocked()
	if err == nil {
		err = m.rulesLocked(ctx)
	}
	limited := false
	for _, p := range req.GetExternalPorts() {
		limited = limited || Restricted(p)
	}
	if limited && err == nil {
		if ok, why, _ := m.ExternalAllowlist(); !ok {
			err = fmt.Errorf("%w: %s", ErrAllowlistNotEnforced, why)
		}
	}
	if limited && err != nil {
		// A failed firewall change cannot leave the previously open listener serving.
		stopper, ok := m.cfg.External.(interface {
			StopExternal(context.Context, string) error
		})
		if !ok {
			return fmt.Errorf("%w; fail-closed container stop unavailable", err)
		}
		if stopErr := stopper.StopExternal(context.WithoutCancel(ctx), c.ID); stopErr != nil {
			return fmt.Errorf("%w; fail-closed container stop failed: %v", err, stopErr)
		}
		return fmt.Errorf("%w; database container stopped to close the external port", err)
	}
	return err
}

// StopExternal disables restart before stopping, so a firewall failure closes existing ports.
func (d DockerAPI) StopExternal(ctx context.Context, id string) error {
	if _, err := d.Client.ContainerUpdate(ctx, id, client.ContainerUpdateOptions{RestartPolicy: &container.RestartPolicy{Name: container.RestartPolicyDisabled}}); err != nil {
		return err
	}
	_, err := d.Client.ContainerStop(ctx, id, client.ContainerStopOptions{})
	return err
}

func samePorts(a, b []docker.ExternalSpec) bool {
	key := func(s []docker.ExternalSpec) string {
		ks := make([]string, len(s))
		for i, x := range s {
			ks[i] = fmt.Sprintf("%s:%d:%d", x.Proto(), x.HostPort, x.ContainerPort)
		}
		sort.Strings(ks)
		return strings.Join(ks, ",")
	}
	return key(a) == key(b)
}

// externalRulesLocked builds the rules from Docker (labels), the overrides and the pending
// containers, and prunes overrides of containers that are gone.
func (m *Manager) externalRulesLocked(ctx context.Context, netByName map[string]NetInfo) ([]ExternalRule, error) {
	var cs []ExternalContainer
	if m.cfg.External != nil {
		var err error
		if cs, err = m.cfg.External.ListExternal(ctx); err != nil {
			return nil, err
		}
	}
	seen := map[string]bool{}
	present := map[string]bool{}
	// One owner per host port: only one container can publish a host port at a time, and the
	// INPUT chain matches the port alone, so the rules of a stale (stopped) container must not
	// sit in front of, or next to, those of the container that holds the port now. A running
	// container wins, then one about to be created, then the newest stopped one (whose rules
	// must exist before Docker restarts it). The dataplane's own listener comes after a
	// running or pending container (which owns the port then: Docker's DNAT reaches it first)
	// and before a stopped one.
	type portKey struct {
		proto string
		port  uint16
	}
	type owner struct {
		rank    int // 0 running, 1 pending, 2 dataplane listener, 3 stopped
		created int64
		rules   []ExternalRule
	}
	byPort := map[portKey]*owner{}
	add := func(network string, specs []docker.ExternalSpec, rank int, created int64) {
		br := ""
		if n, ok := netByName[network]; ok {
			br = n.Bridge
		} else if strings.HasPrefix(network, docker.NetworkPrefix) {
			br = docker.BridgeName(network) // created by EnsureNetwork, not listed yet
		}
		if br == "" {
			return
		}
		for _, s := range specs {
			r := ExternalRule{
				Bridge:         br,
				Protocol:       s.Proto(),
				HostPort:       uint16(s.HostPort),
				ContainerPort:  uint16(s.ContainerPort),
				RateLimitPPS:   s.RateLimitPPS,
				RateLimitBurst: s.RateLimitBurst,
			}
			if s.Closed {
				r.Closed = true
			} else {
				for _, c := range s.AllowCIDRs {
					if p, err := docker.ParseAllowCIDR(c); err == nil {
						r.Allow = append(r.Allow, p)
					}
				}
				r.Closed = len(s.AllowCIDRs) > 0 && len(r.Allow) == 0
			}
			pk := portKey{r.proto(), r.HostPort}
			cur := byPort[pk]
			switch {
			case cur == nil || rank < cur.rank || (rank == cur.rank && created > cur.created):
				byPort[pk] = &owner{rank: rank, created: created, rules: []ExternalRule{r}}
			case rank == cur.rank && created == cur.created:
				cur.rules = append(cur.rules, r)
			}
		}
	}
	for _, c := range cs {
		seen[c.ID] = true
		present[c.InstanceID] = true
		specs := c.Specs
		if o, ok := m.extOverride[c.ID]; ok && samePorts(o, c.Specs) {
			specs = o
		}
		rank := 3
		if c.Running {
			rank = 0
		}
		add(c.Network, specs, rank, c.Created)
	}
	for inst, p := range m.extPending {
		if !present[inst] {
			add(p.network, p.specs, 1, 0)
		}
	}
	for _, r := range append(append([]ExternalRule(nil), m.fwd.extRules...), m.fwd.extClosing...) {
		pk := portKey{r.proto(), r.HostPort}
		if cur := byPort[pk]; cur == nil || cur.rank > 2 {
			byPort[pk] = &owner{rank: 2, rules: []ExternalRule{r}}
		}
	}
	for _, r := range append(append([]ExternalRule(nil), m.pubTCP.rules...), m.pubTCP.closing...) {
		pk := portKey{r.proto(), r.HostPort}
		if cur := byPort[pk]; cur == nil || cur.rank > 2 {
			byPort[pk] = &owner{rank: 2, rules: []ExternalRule{r}}
		}
	}
	var out []ExternalRule
	for _, o := range byPort {
		out = append(out, o.rules...)
	}
	if m.cfg.External != nil {
		pruned := false
		for id := range m.extOverride {
			if !seen[id] {
				delete(m.extOverride, id)
				pruned = true
			}
		}
		if pruned {
			if err := m.saveExternalStateLocked(); err != nil {
				m.cfg.Log.Warn("external allowlist state", "err", err)
			}
		}
	}
	return out, nil
}

// rulesLocked rewrites only the iptables rules (no proxy reconciliation).
func (m *Manager) rulesLocked(ctx context.Context) error {
	plan, err := Plan(m.req)
	if err != nil {
		return err
	}
	nets, err := m.cfg.Docker.Networks(ctx)
	if err != nil {
		m.setIsolation(false, "list networks: "+err.Error())
		m.setSandboxIsolation(false)
		m.setExternal(false, "list networks: "+err.Error(), m.extCountLocked())
		return err
	}
	return m.isolateLocked(ctx, plan, nets)
}

func (m *Manager) extCountLocked() int {
	m.isoMu.Lock()
	defer m.isoMu.Unlock()
	return m.extCount
}

// ExternalAllowlist reports whether the external port allowlists are enforced (why not) and
// how many external ports the node has.
func (m *Manager) ExternalAllowlist() (bool, string, int) {
	m.isoMu.Lock()
	defer m.isoMu.Unlock()
	return m.extOK, m.extErr, m.extCount
}

func (m *Manager) setExternal(ok bool, why string, count int) {
	m.isoMu.Lock()
	changed := m.extOK != ok || m.extErr != why
	m.extOK, m.extErr, m.extCount = ok, why, count
	m.isoMu.Unlock()
	if changed && !ok && count > 0 {
		m.cfg.Log.Warn("database external access IP allowlists are NOT enforced", "reason", why)
	}
}

// hasGlobalIPv6 reports whether the host has an IPv6 address other clients could reach.
func hasGlobalIPv6(addrs []netip.Addr) bool {
	for _, a := range addrs {
		if a.Is6() && !a.Is4In6() && !a.IsLoopback() && !a.IsLinkLocalUnicast() {
			return true
		}
	}
	return false
}
