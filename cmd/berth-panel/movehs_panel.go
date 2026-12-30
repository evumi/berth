package main

// ---------- panel move: taking Headscale along, the old panel's side (panelmove owner) ----------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/dnscheck"
	"github.com/evumi/berth/internal/panel/panelmove"
)

// headscaleMover is panelmove.HeadscaleMover: it asks the agent on this panel's own machine
// to run "berth-panel move-headscale" as root.
type headscaleMover struct {
	container   string
	dataDir     string
	passthrough bool // the mesh's public names reach Headscale through the control node's ingress
	// names are the mesh's public names, for the record of where the target's copy answers.
	names     []string
	nodes     func(ctx context.Context) ([]core.Node, error)
	isControl func(core.Node) bool
	connected func(nodeID string) bool
	agents    panelmove.AgentSender
	sha       func() (string, error)
	// hostsFile is the hosts file as this panel process sees it ("": /etc/hosts).
	hostsFile string

	mu      sync.Mutex
	desc    *panelmove.HeadscaleDescription
	descErr error
	descAt  time.Time
}

// source is this panel's machine as a node: its agent does the work.
func (h *headscaleMover) source(ctx context.Context) (*core.Node, error) {
	nodes, err := h.nodes(ctx)
	if err != nil {
		return nil, err
	}
	var found *core.Node
	for i, n := range nodes {
		if h.isControl(n) && (found == nil || (h.connected(n.ID) && !h.connected(found.ID))) {
			found = &nodes[i]
		}
	}
	if found == nil {
		return nil, errors.New("this panel's machine is not a node of the platform, so no agent runs here to move Headscale")
	}
	if !h.connected(found.ID) {
		return nil, fmt.Errorf("the agent on this panel's machine (node %s) is not connected", nodeLabel(*found))
	}
	return found, nil
}

func nodeLabel(n core.Node) string {
	if n.Name != "" {
		return n.Name
	}
	return n.ID
}

func (h *headscaleMover) call(ctx context.Context, op string, timeout time.Duration, out any) error {
	n, err := h.source(ctx)
	if err != nil {
		return err
	}
	sum, err := h.sha()
	if err != nil {
		return fmt.Errorf("read this panel's program: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := h.agents.Send(ctx, n.ID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PanelMoveHeadscale{
		PanelMoveHeadscale: &agentpb.PanelMoveHeadscale{Op: op, DataDir: h.dataDir, Container: h.container, BinarySha256: sum}}})
	if err != nil {
		return err
	}
	if !res.GetOk() {
		// An agent from before this command does not know it.
		if e := res.GetError(); e == "" || e == "unknown command" || e == "unsupported command" {
			return fmt.Errorf("the agent on node %s is too old to move Headscale; upgrade it", nodeLabel(*n))
		}
		return errors.New(res.GetError())
	}
	if out == nil {
		return nil
	}
	if len(res.GetPanelMoveJson()) == 0 {
		return fmt.Errorf("the agent on node %s is too old to move Headscale; upgrade it", nodeLabel(*n))
	}
	return json.Unmarshal(res.GetPanelMoveJson(), out)
}

// Describe is cached for a few seconds: the node page asks while it is open.
func (h *headscaleMover) Describe(ctx context.Context) (*panelmove.HeadscaleDescription, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.descAt.IsZero() && time.Since(h.descAt) < 20*time.Second {
		return h.desc, h.descErr
	}
	var d panelmove.HeadscaleDescription
	err := h.call(ctx, "describe", 20*time.Second, &d)
	d.LoopbackHosts = withNames(d.LoopbackHosts, h.ownLoopbackHosts())
	h.desc, h.descErr, h.descAt = &d, err, time.Now()
	if err != nil {
		h.desc = nil
	}
	return h.desc, h.descErr
}

// ownLoopbackHosts are the names this panel process resolves to loopback. A service unit can
// give the panel a hosts file of its own (systemd BindReadOnlyPaths over /etc/hosts); the
// agent's root helper reads the machine's /etc/hosts and does not see it, and the move would
// then leave the destination without the name the panel calls Headscale by.
func (h *headscaleMover) ownLoopbackHosts() []string {
	f := h.hostsFile
	if f == "" {
		f = "/etc/hosts"
	}
	return loopbackHosts(f)
}

// withNames is have plus the names of more it lacks, in order.
func withNames(have, more []string) []string {
	for _, n := range more {
		if !slices.Contains(have, n) {
			have = append(have, n)
		}
	}
	return have
}

// addOwnLoopbackHosts records this process's loopback names in the move's Headscale info,
// which the helper wrote and handed to this panel's user, so the destination maps them too.
func (h *headscaleMover) addOwnLoopbackHosts(info *panelmove.HeadscaleInfo) error {
	merged := withNames(slices.Clone(info.LoopbackHosts), h.ownLoopbackHosts())
	if len(merged) == len(info.LoopbackHosts) {
		return nil
	}
	info.LoopbackHosts = merged
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	path := panelmove.HeadscaleFile(h.dataDir, "info")
	f, err := os.CreateTemp(filepath.Dir(path), ".headscale-info-*")
	if err != nil {
		return fmt.Errorf("record the panel's hosts entries for the move: %w", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return fmt.Errorf("record the panel's hosts entries for the move: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("record the panel's hosts entries for the move: %w", err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("record the panel's hosts entries for the move: %w", err)
	}
	return nil
}

func (h *headscaleMover) forget() {
	h.mu.Lock()
	h.descAt = time.Time{}
	h.mu.Unlock()
}

// CheckTarget: with the mesh's public names passed through by the control node's ingress,
// the node Headscale moves to must have one, or nothing would lead to its loopback port.
func (h *headscaleMover) CheckTarget(_ context.Context, target core.Node) error {
	if !h.passthrough {
		return nil
	}
	if !target.Ingress {
		return errors.New("the mesh's public names (--headscale-public-host, --derp-host) are passed to Headscale by the control node's ingress, and this node is not an ingress node; make it one first")
	}
	// The other ingress nodes pass the names on to the control node's public address
	// (routing.Refresher.relayedPassthrough): without one nothing leads to the new Headscale
	// until DNS is changed.
	if _, ok := nodePublicIP(target); !ok {
		return errors.New("the mesh's public names are passed on to the control node's ingress at its public IP address, and this node has none the panel knows (its agent detected none, and its public address is not an IP); set the node's public address to its IP first")
	}
	return nil
}

// nodePublicIP is the address the other ingress nodes pass the mesh's names on to, by the
// rule routing uses.
func nodePublicIP(n core.Node) (netip.Addr, bool) {
	for _, raw := range []string{n.PublicIP, n.PublicAddress} {
		if ip, err := netip.ParseAddr(strings.TrimSpace(raw)); err == nil && !ip.IsLoopback() && !ip.IsUnspecified() {
			return ip.Unmap(), true
		}
	}
	return netip.Addr{}, false
}

func (h *headscaleMover) Image(ctx context.Context, target core.Node) (*panelmove.HeadscaleInfo, error) {
	defer h.forget()
	var info panelmove.HeadscaleInfo
	if err := h.call(ctx, "image", 10*time.Minute, &info); err != nil {
		return nil, err
	}
	if info.Container == "" {
		return nil, errors.New("the agent did not report the saved image")
	}
	if err := h.addOwnLoopbackHosts(&info); err != nil {
		return nil, err
	}
	// Where the target's copy would answer from outside, for "retire --undo" on this machine.
	probe := panelmove.HeadscaleProbe{Names: h.names}
	if ip, ok := nodePublicIP(target); ok {
		probe.Addrs = []string{ip.String()}
	}
	if b, err := json.Marshal(probe); err == nil {
		_ = os.WriteFile(panelmove.HeadscaleFile(h.dataDir, "probe"), b, 0o600)
	}
	return &info, nil
}

func (h *headscaleMover) Stop(ctx context.Context) error {
	defer h.forget()
	return h.call(ctx, "stop", 5*time.Minute, nil)
}

func (h *headscaleMover) Start(ctx context.Context) error {
	defer h.forget()
	return h.call(ctx, "start", 2*time.Minute, nil)
}

// ---------- what a move means for the mesh, in words ----------

// meshMove is what the checks and notes around a move are written from.
type meshMove struct {
	// renews: Berth renews the certificate Headscale serves, and goes on where the panel is.
	renews    bool
	mc        panelmove.MeshControl
	container string
	// publicHost and derpHost are the names the control node's ingress passes to Headscale.
	publicHost, derpHost string
	// desc is the Headscale on this machine (nil with descErr: it could not be asked).
	desc    *panelmove.HeadscaleDescription
	descErr error
	// carried: the prepared move takes Headscale along; prepared: a move exists.
	prepared, carried bool
	// control is this panel's machine as a node, target the move's destination (nil: none
	// chosen yet), nodes every node.
	control, target *core.Node
	nodes           []core.Node
	lookup          func(host string) meshAnswer
}

// meshAnswer is what public DNS says about one of the mesh's names. The panel's own
// resolver is not asked: the deployment guide maps the name to loopback in the hosts file
// of Headscale's machine, and that says nothing about where the nodes are sent.
type meshAnswer struct {
	Addrs []netip.Addr
	// Unknown is why the answer says nothing ("": it does): the lookup failed, or the
	// answer was this machine's own (loopback, or the host's resolver had to be asked).
	Unknown string
}

// carries reports whether the move takes, or one started now would take, Headscale along.
func (m meshMove) carries() bool {
	if m.prepared {
		return m.carried
	}
	return m.desc.Movable()
}

// meshName is a public name of the mesh; relayed: an ingress passes it to Headscale (the
// others are served by Headscale's own published port).
type meshName struct {
	host    string
	relayed bool
}

func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// loginHost is where the nodes log in.
func (m meshMove) loginHost() string {
	if h := urlHost(m.mc.LoginServer); h != "" {
		return h
	}
	return urlHost(m.mc.URL)
}

func (m meshMove) names() []meshName {
	var out []meshName
	add := func(host string, relayed bool) {
		host = strings.ToLower(strings.TrimSuffix(host, "."))
		if _, err := netip.ParseAddr(host); err == nil || host == "" || host == "localhost" {
			return
		}
		for i := range out {
			if out[i].host == host {
				out[i].relayed = out[i].relayed || relayed
				return
			}
		}
		out = append(out, meshName{host, relayed})
	}
	add(m.publicHost, true)
	add(m.derpHost, true)
	add(m.loginHost(), false)
	return out
}

// here reports whether Headscale runs on this panel's machine as far as its addresses say.
func (m meshMove) here() bool {
	if m.desc != nil && m.desc.Found {
		return true
	}
	if panelmove.LoopbackURL(m.mc.URL) || m.mc.Plan().Kind == panelmove.MeshStranded {
		return true
	}
	return m.desc != nil && slices.Contains(m.desc.LoopbackHosts, urlHost(m.mc.URL))
}

// stays is what leaving Headscale on this machine means, for a switch that is forced.
func (m meshMove) stays() string {
	s := " Switching anyway leaves Headscale on this machine, which then must never be shut down: "
	switch m.mc.Plan().Kind {
	case panelmove.MeshStranded:
		return s + "and the mesh's public names, which the control node's ingress passes to it on a loopback address, would lead to the destination, where no Headscale runs. The nodes lose the mesh's control plane and its DERP relay at the switch."
	case panelmove.MeshRemote:
		return s + "the new panel manages it at " + m.mc.Plan().URL + "."
	case panelmove.MeshUnmanaged:
		return s + "and the new panel cannot manage the mesh at all (its address is loopback)."
	}
	return s + "the new panel keeps calling it at " + m.mc.URL + "."
}

func (m meshMove) blockers() []string {
	if m.mc.URL == "" {
		return nil
	}
	const byHand = " Move Headscale by hand first (docs/RECOVERY.md), or run it as the container the deployment guide describes."
	if !m.carries() {
		switch {
		case m.prepared && m.desc.Movable():
			return []string{"This move was prepared without Headscale, which runs on this machine (container " + m.container + ") and can be moved. Cancel the move and prepare it again to take Headscale along." + m.stays()}
		case m.desc != nil && m.desc.Found:
			return []string{"Headscale runs on this machine (container " + m.container + ") in a way a move cannot run again on another node: " + strings.Join(m.desc.Unsupported, "; ") + "." + byHand + m.stays()}
		case m.descErr != nil && m.here():
			return []string{"Headscale runs on this machine, and it could not be looked at to move it with the panel: " + m.descErr.Error() + "." + m.stays()}
		case m.here():
			return []string{"Headscale runs on this machine, but not as a container named " + m.container + " (--headscale-container): a move cannot take it along." + byHand + m.stays()}
		}
		return nil // Headscale runs elsewhere: nothing of it moves
	}
	var out []string
	if host := m.loginHost(); host != "" {
		if addr, err := netip.ParseAddr(host); err == nil && !addr.IsLoopback() {
			out = append(out, "The nodes log in to Headscale at the address "+host+" (--headscale-login-server). Headscale moves to another machine with the panel, and every node would have to be told its new address, which cannot be undone if a node misses it. Give Headscale a DNS name and make it the login server first; then a move only needs that name to point at the destination. Switching anyway takes Headscale away from the address the nodes use.")
		}
	}
	for _, n := range m.names() {
		if ans := m.lookup(n.host); ans.Unknown == "" && len(ans.Addrs) == 0 {
			out = append(out, "The mesh's name "+n.host+" does not resolve, so it cannot be told whether the nodes will reach Headscale after the move.")
		}
	}
	if m.desc != nil && m.desc.Found && !m.desc.Running {
		out = append(out, "Headscale (container "+m.container+") is not running on this machine. Start it and check the mesh before the panel moves; a move copies it as it is.")
	}
	return out
}

// addrs are a node's public addresses.
func (m meshMove) addrs(n *core.Node) []netip.Addr {
	if n == nil {
		return nil
	}
	return dnscheck.Resolve(dnscheck.NodeHosts(*n), func(host string) []netip.Addr { return m.lookup(host).Addrs })
}

// pointsAt is the node one of the answers belongs to (nil: none of this platform's).
func (m meshMove) pointsAt(answers []netip.Addr) *core.Node {
	for i := range m.nodes {
		if len(dnscheck.Compare(answers, m.addrs(&m.nodes[i]), nil).Known) > 0 {
			return &m.nodes[i]
		}
	}
	return nil
}

func publicAddr(n *core.Node) string {
	if n == nil {
		return "the destination's public address"
	}
	for _, h := range dnscheck.NodeHosts(*n) {
		if h != "" {
			return h
		}
	}
	return "node " + nodeLabel(*n) + "'s public address"
}

// relays reports whether the other ingress nodes pass the mesh's names on to this node once
// it is the control node (routing.Refresher.relayedPassthrough has the same conditions).
func relays(at *core.Node) bool {
	if at == nil || !at.Ingress {
		return false
	}
	_, ok := nodePublicIP(*at)
	return ok
}

// dns says where each of the mesh's names points and what that means once Headscale runs on
// the node `at` (the destination before the switch, this panel's machine after it). A name
// whose record cannot be read is never taken for one that was changed: it counts as still
// pointing at the old machine.
func (m meshMove) dns(at *core.Node, after bool) []string {
	var out []string
	for _, n := range m.names() {
		ans := m.lookup(n.host)
		if ans.Unknown != "" {
			out = append(out, "DNS: where "+n.host+" points could not be read from public DNS ("+ans.Unknown+"). Treat it as still pointing at the old panel's machine: do not shut that machine down until the record is known to point at "+publicAddr(at)+".")
			continue
		}
		answers := ans.Addrs
		if len(answers) == 0 {
			if after {
				out = append(out, "The mesh's name "+n.host+" does not resolve: the nodes cannot reach Headscale by it.")
			}
			continue
		}
		// The answers are those of every public resolver together. The name points at the
		// destination only when all of them say so: right after the record was changed some
		// still answer with the old machine, nodes that ask those are still sent there, and
		// one such answer keeps that machine listed.
		split := dnscheck.Compare(answers, m.addrs(at), nil)
		moved := at != nil && len(split.Known) > 0
		if moved && len(split.Unknown) > 0 {
			answers = split.Unknown
		}
		list := strings.Join(dnscheck.Strings(answers), ", ")
		if moved && len(split.Unknown) > 0 {
			list += "; other public resolvers already answer with " + publicAddr(at) + ", these have not caught up"
		}
		owner := m.pointsAt(answers)
		switch {
		case moved && len(split.Unknown) == 0:
			if !after {
				out = append(out, "DNS: "+n.host+" already points at the destination ("+list+").")
			}
		case owner != nil && n.relayed && owner.Ingress && (relays(at) || (at == nil && !after)):
			who := "this machine"
			if after || m.control == nil || owner.ID != m.control.ID {
				who = "node " + nodeLabel(*owner)
			}
			out = append(out, "DNS: "+n.host+" points at "+who+" ("+list+"). Its ingress passes the name on to the control node's, so the nodes keep reaching Headscale while that machine is online and an ingress node. Point the record at "+publicAddr(at)+" and wait for the old answer to expire before that machine is shut down. STUN (UDP 3478) is not passed on: until the record changes, the nodes get no STUN answer from Headscale's DERP.")
		case owner != nil:
			out = append(out, "DNS: "+n.host+" points at node "+nodeLabel(*owner)+" ("+list+"), and nothing there passes it on to Headscale's new machine. From the switch until the record points at "+publicAddr(at)+", the nodes cannot reach the mesh's control plane (the connections they have stay up). Change the record right after the switch; that machine must stay online until then.")
		default:
			out = append(out, "DNS: "+n.host+" resolves to "+list+", which is no address of this platform's nodes: it cannot be told whether it will lead to Headscale's new machine ("+publicAddr(at)+").")
		}
	}
	return out
}

// warnings are what the admin must know before a move that takes Headscale along (nil: it
// does not, and the notes about a Headscale that stays apply).
func (m meshMove) warnings() []string {
	if m.mc.URL == "" || !m.carries() {
		return nil
	}
	var dirs []string
	udp := false
	if m.desc != nil && m.desc.Spec != nil {
		dirs = m.desc.Spec.Roots()
		for _, p := range m.desc.Spec.Ports {
			udp = udp || strings.HasSuffix(p.Container, "/udp")
		}
	}
	what := "Headscale moves with the panel: container " + m.container + ", its image and its directories"
	if len(dirs) > 0 {
		what += " (" + strings.Join(dirs, ", ") + ")"
	}
	var out []string
	if note := m.tlsBackendNote(); note != "" {
		out = append(out, note)
	}
	out = append(out, what+". The image is loaded on the destination before the switch. At the switch Headscale is stopped here, its data is copied, and it is started on the destination before the new panel; it never runs in both places. Meanwhile, for about a minute, the mesh has no control plane: connections between nodes stay up, node pairs that relay through Headscale's DERP lose each other until it is back. The container and its data stay on this machine, stopped and untouched; \"berth-panel retire --undo\" here starts it again if the move is given up before the new panel took over.")
	out = append(out, m.dns(m.target, false)...)
	var left, todo []string
	if !m.renews {
		left = append(left, "whatever renews the TLS certificate of the mesh's names on this machine (for example certbot and its hook)")
		todo = append(todo, "set the renewal up on the destination before the certificate expires")
	}
	left = append(left, "the host firewall")
	if udp {
		todo = append(todo, "open the UDP ports Headscale publishes (STUN, 3478) there")
	}
	not := "Not moved with Headscale: " + strings.Join(left, ", and ") + "."
	if len(todo) > 0 {
		do := strings.Join(todo, ", and ")
		not += " " + strings.ToUpper(do[:1]) + do[1:] + "."
	}
	not += " If Headscale's configuration names this machine's own addresses (derp.server.ipv4 or ipv6), change them in the copy on the destination after the move"
	return append(out, not+". When this machine is retired, delete Headscale's directories on it: they hold the mesh's private keys.")
}

// tlsBackendNote warns when the ingress passes the mesh's names to an address the Headscale
// container does not publish: something else on this machine forwards it (a systemd socket
// unit, say), and that does not move with the panel. Without the same forward on the
// destination the mesh's public names lead nowhere there after the switch.
func (m meshMove) tlsBackendNote() string {
	if !m.mc.Passthrough || m.mc.TLSBackend == "" || m.desc == nil || m.desc.Spec == nil {
		return ""
	}
	host, port, err := net.SplitHostPort(m.mc.TLSBackend)
	if err != nil {
		return ""
	}
	var published []string
	for _, p := range m.desc.Spec.Ports {
		if !strings.HasSuffix(p.Container, "/tcp") {
			continue
		}
		if p.HostPort == port && (p.HostIP == "" || p.HostIP == host || p.HostIP == "0.0.0.0" || p.HostIP == "::") {
			return ""
		}
		published = append(published, net.JoinHostPort(p.HostIP, p.HostPort))
	}
	what := "publishes no TCP port"
	if len(published) > 0 {
		what = "publishes " + strings.Join(published, ", ")
	}
	return "The control node's ingress passes the mesh's names to " + m.mc.TLSBackend + " (--headscale-tls-backend), but the Headscale container " + what + ": something else on this machine forwards that address to it, for example a systemd socket unit. That forward does not move with the panel. Set up the same one on the destination before the switch, or the mesh's names lead nowhere there and the nodes lose the control plane and its DERP relay."
}

// afterMove is the new panel's view: which of the mesh's names still lead through another
// machine, which therefore cannot be shut down yet.
func (m meshMove) afterMove() []string {
	if m.mc.URL == "" || !m.carried {
		return nil
	}
	return m.dns(m.control, true)
}

// dnsCache asks public DNS for the mesh's names. resolve is the panel's DNS check resolver
// (--dns-check-resolvers): public servers asked directly, not the host's hosts file.
//
// Looking a name up never makes a caller wait for the network: lookup answers from what is
// remembered, however old, and has it refreshed in the background once it is older than
// fresh. Only prefetch waits, for all names at once and for at most budget in total, and it
// is called where nothing else is held up (before the switch takes the manager's lock, and
// by the node page's own request). With port 53 blocked a page costs one budget, not one
// per name, and a switch none.
type dnsCache struct {
	resolve certs.DNSResolver
	budget  time.Duration // prefetch's total wait; default 6 s
	fresh   time.Duration // how long an answer is not asked again; default 30 s
	mu      sync.Mutex
	at      map[string]time.Time
	seen    map[string]meshAnswer
	asking  map[string]chan struct{}
}

func (d *dnsCache) limits() (budget, fresh time.Duration) {
	budget, fresh = d.budget, d.fresh
	if budget <= 0 {
		budget = 6 * time.Second
	}
	if fresh <= 0 {
		fresh = 30 * time.Second
	}
	return budget, fresh
}

// publicAnswer reads one lookup. An answer that is this machine's own says nothing about
// where the nodes are sent: a loopback address (the hosts file of Headscale's machine, a
// local stub resolver that reads it), or any answer the host's resolver had to give because
// the public ones were unreachable.
func publicAnswer(resolve func(family string) (certs.DNSAnswer, error)) meshAnswer {
	var out meshAnswer
	failed := 0
	// Both families at the same time: each waits for every resolver, and one that does not
	// answer would otherwise cost its timeout twice.
	type result struct {
		ans certs.DNSAnswer
		err error
	}
	families := []string{"A", "AAAA"}
	results := make([]result, len(families))
	var wg sync.WaitGroup
	for i, family := range families {
		wg.Go(func() {
			results[i].ans, results[i].err = resolve(family)
		})
	}
	wg.Wait()
	for i := range families {
		ans, err := results[i].ans, results[i].err
		if err != nil {
			failed++
			out.Unknown = "lookup failed: " + err.Error()
			continue
		}
		for _, ip := range ans.Addrs {
			if ip.IsLoopback() || ip.IsUnspecified() {
				return meshAnswer{Unknown: "the answer is a loopback address, from this machine's hosts file or local resolver"}
			}
		}
		if ans.Fallback && len(ans.Addrs) > 0 {
			return meshAnswer{Unknown: "the public resolvers were unreachable, and this machine's own resolver may answer from its hosts file"}
		}
		out.Addrs = append(out.Addrs, ans.Addrs...)
	}
	// One family that answered is an answer; a failure of the other does not undo it.
	if len(out.Addrs) > 0 || failed == 0 {
		out.Unknown = ""
	}
	return out
}

// ask starts a lookup of host unless one runs, and returns the channel closed when it ended.
func (d *dnsCache) ask(host string) chan struct{} {
	budget, _ := d.limits()
	d.mu.Lock()
	defer d.mu.Unlock()
	if ch, ok := d.asking[host]; ok {
		return ch
	}
	if d.asking == nil {
		d.asking, d.at, d.seen = map[string]chan struct{}{}, map[string]time.Time{}, map[string]meshAnswer{}
	}
	ch := make(chan struct{})
	d.asking[host] = ch
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		ans := meshAnswer{Unknown: "no resolver is configured"}
		if d.resolve != nil {
			// Every public resolver is asked and their answers joined: a record that was just
			// changed is still the old machine's at some of them, and nodes that ask those are
			// still sent there. One of them saying so keeps the old machine listed.
			ans = publicAnswer(func(family string) (certs.DNSAnswer, error) {
				if every, ok := d.resolve.(certs.EveryResolver); ok {
					return every.ResolveEvery(ctx, host, family)
				}
				return d.resolve.Resolve(ctx, host, family)
			})
		}
		d.mu.Lock()
		d.at[host], d.seen[host] = time.Now(), ans
		delete(d.asking, host)
		d.mu.Unlock()
		close(ch)
	}()
	return ch
}

// stale reports whether host has no answer yet (missing) or one that is due to be asked again.
func (d *dnsCache) stale(host string) (missing, old bool) {
	_, fresh := d.limits()
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.at[host]
	return !ok, ok && time.Since(at) >= fresh
}

// prefetch looks up every name that has no fresh answer, all at once, and waits for them
// together for at most the budget.
func (d *dnsCache) prefetch(ctx context.Context, hosts []string) {
	budget, _ := d.limits()
	var waits []chan struct{}
	for _, h := range hosts {
		if missing, old := d.stale(h); missing || old {
			waits = append(waits, d.ask(h))
		}
	}
	deadline := time.NewTimer(budget)
	defer deadline.Stop()
	for _, ch := range waits {
		select {
		case <-ch:
		case <-deadline.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// lookup answers from memory and never waits for the network.
func (d *dnsCache) lookup(host string) meshAnswer {
	missing, old := d.stale(host)
	if missing || old {
		d.ask(host)
	}
	if missing {
		return meshAnswer{Unknown: "it has not been looked up yet"}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.seen[host]
}
