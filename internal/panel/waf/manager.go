// Package waf manages the optional ingress firewall, its signed artifacts and scoped policy.
package waf

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/envsecrets"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
	"github.com/evumi/berth/internal/panel/updates"
	"github.com/evumi/berth/internal/selfupdate"
)

type Agents interface {
	Connected(string) bool
	Send(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	LastHeartbeat(string) (*agentpb.Heartbeat, bool)
}
type Config struct {
	Store                        store.Store
	Telemetry                    *telemetry.Store
	TelemetryMigrated            func() bool
	Agents                       Agents
	Routes                       core.RouteRefresher
	Edge                         routing.EdgeSource
	Version, DataDir, ReleaseURL string
	// BundledDir holds the plugins that shipped with this panel build, in a directory per
	// version (<BundledDir>/<version>/berth-waf-linux-<arch>). Empty: <DataDir>/plugins/bundled.
	BundledDir string
	PanelURL   func() string
	// Box opens the keys of security events; without it applications cannot report any.
	Box       envsecrets.Sealer
	HTTP      *http.Client
	PublicKey string
}

// StateRulesOnly is the node state of an ingress node that enforces custom rules but has no CRS
// engine installed: the panel has no plugin to give it (none bundled, no signed release).
const StateRulesOnly = core.WAFStateRulesOnly

// ErrNoPlugin means there is no WAF plugin to install for a version: none bundled with this
// panel and no signed release. Custom rules still apply on the nodes; the CRS engine does not run.
var ErrNoPlugin = errors.New("no WAF plugin available")

func noPluginError(why string) error {
	return fmt.Errorf("%w: No WAF plugin is bundled with this panel and %s (a development or candidate build?); custom rules still apply, the CRS engine does not run", ErrNoPlugin, why)
}

type NodeStatus struct {
	Node string `json:"node"`
	core.WAFPluginStatus
	// RulesUnsupported: the node's connected agent is too old to evaluate custom rules, so
	// they are not sent to it and do not apply there.
	RulesUnsupported bool `json:"rules_unsupported,omitempty"`
	// RateUnsupported: the node's agent evaluates rules but does not count requests, so rules
	// with a rate are not sent to it and do not apply there.
	RateUnsupported bool `json:"rate_unsupported,omitempty"`
	// Timings is the last hour of all services of the node together.
	Timings *core.WAFHealthSummary `json:"timings,omitempty"`
}

// ruleCaps is an optional capability of Agents: whether a node's connected agent evaluates
// WAFProfile.rules. Without it no node is reported as lacking the capability.
type ruleCaps interface{ SupportsWAFRules(nodeID string) bool }

func (m *Manager) rulesUnsupported(nodeID string) bool {
	rc, ok := m.c.Agents.(ruleCaps)
	return ok && m.c.Agents.Connected(nodeID) && !rc.SupportsWAFRules(nodeID)
}

// rateCaps is the same for rate rules (Hello.waf_rate_limit).
type rateCaps interface{ SupportsWAFRateLimit(nodeID string) bool }

func (m *Manager) rateUnsupported(nodeID string) bool {
	rc, ok := m.c.Agents.(rateCaps)
	return ok && m.c.Agents.Connected(nodeID) && !rc.SupportsWAFRateLimit(nodeID)
}

// RateUnsupported lists the connected ingress nodes whose agent does not enforce rate rules.
// A node that cannot evaluate rules at all is in RulesUnsupported as well.
func (m *Manager) RateUnsupported(ctx context.Context) ([]string, error) {
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range nodes {
		if n.Ingress && m.c.Agents != nil && m.rateUnsupported(n.ID) {
			out = append(out, n.ID)
		}
	}
	return out, nil
}

// RulesUnsupported lists the connected ingress nodes whose agent cannot evaluate custom rules.
func (m *Manager) RulesUnsupported(ctx context.Context) ([]string, error) {
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range nodes {
		if n.Ingress && m.c.Agents != nil && m.rulesUnsupported(n.ID) {
			out = append(out, n.ID)
		}
	}
	return out, nil
}

// powCaps reports whether a node's connected agent enforces Edge PoW Attack Mode (Hello.edge_pow).
type powCaps interface{ SupportsEdgePow(nodeID string) bool }

func (m *Manager) powUnsupported(nodeID string) bool {
	pc, ok := m.c.Agents.(powCaps)
	return ok && m.c.Agents.Connected(nodeID) && !pc.SupportsEdgePow(nodeID)
}

// PoWUnsupported lists the connected ingress nodes whose agent cannot enforce Edge PoW Attack Mode.
func (m *Manager) PoWUnsupported(ctx context.Context) ([]string, error) {
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range nodes {
		if n.Ingress && m.c.Agents != nil && m.powUnsupported(n.ID) {
			out = append(out, n.ID)
		}
	}
	return out, nil
}

// checkCaps reports whether a node's connected agent grades the browser check
// (Hello.edge_check_v2). Without it no node is taken to do so.
type checkCaps interface{ SupportsEdgeCheckV2(nodeID string) bool }

// EdgeCheckV2Unsupported lists the connected ingress nodes whose agent cannot grade the browser
// check. While there is one, nothing is graded anywhere: a visitor moving between old and new
// nodes would be checked again and again.
func (m *Manager) EdgeCheckV2Unsupported(ctx context.Context) ([]string, error) {
	cc, ok := m.c.Agents.(checkCaps)
	if !ok {
		return nil, nil
	}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range nodes {
		if n.Ingress && m.c.Agents.Connected(n.ID) && !cc.SupportsEdgeCheckV2(n.ID) {
			out = append(out, n.ID)
		}
	}
	return out, nil
}

// edgeCheckV2 reports whether every connected ingress node grades the browser check.
func (m *Manager) edgeCheckV2(ctx context.Context) (bool, error) {
	if _, ok := m.c.Agents.(checkCaps); !ok {
		return false, nil
	}
	old, err := m.EdgeCheckV2Unsupported(ctx)
	return len(old) == 0, err
}

// gradeAttackMode marks a host profile for nodes that all grade the check, or takes out what
// only they understand. A profile that is left with nothing to do is nil.
func gradeAttackMode(p *core.AttackModeProfile, v2 bool) *core.AttackModeProfile {
	if p == nil {
		return nil
	}
	p.V2 = v2
	if !v2 {
		p.Adaptive = ""
		if !p.Enabled && p.AutoTriggerRPS == 0 {
			return nil
		}
	}
	return p
}

// PoWStats sums cumulative Edge PoW counters reported by connected ingress nodes.
func (m *Manager) PoWStats(ctx context.Context) core.EdgePoWStats {
	if m.c.Agents == nil || m.c.Store == nil {
		return core.EdgePoWStats{}
	}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return core.EdgePoWStats{}
	}
	var out core.EdgePoWStats
	for _, n := range nodes {
		if !n.Ingress || !m.c.Agents.Connected(n.ID) {
			continue
		}
		hb, ok := m.c.Agents.LastHeartbeat(n.ID)
		if !ok || hb.GetEdge().GetPow() == nil {
			continue
		}
		p := hb.GetEdge().GetPow()
		out.Issued += p.GetIssued()
		out.Passed += p.GetPassed()
		out.Failed += p.GetFailed()
		out.BlockedNonBrowser += p.GetBlockedNonBrowser()
		out.AutoTriggered += p.GetAutoTriggered()
	}
	return out
}

type View struct {
	Settings         core.WAFPlatform  `json:"settings"`
	Nodes            []NodeStatus      `json:"nodes"`
	Error            string            `json:"error,omitempty"`
	CloudflareRanges Ranges            `json:"cloudflare_ranges"`
	PowStats         core.EdgePoWStats `json:"pow_stats"`
}
type Manager struct {
	c            Config
	mu           sync.Mutex
	reconcile    sync.Mutex
	err          string
	nodeErrors   map[string]string
	rulesOnly    map[string]bool // nodes whose nodeErrors entry is "no plugin to install", not a failure
	installed    map[string]string
	ranges       Ranges
	rangeAttempt time.Time
	wake         chan struct{}
	ingest       chan batch
	det          detections
	// blocksAdded counts the entries of the IP block list, as a host that bypasses the edge may have
	// to go through it for a new one. routed says which routes do that.
	blocksAdded atomic.Uint64
	routed      atomic.Pointer[blocksRouted]
}
type batch struct {
	node string
	data []byte
}

func New(c Config) *Manager {
	if c.HTTP == nil {
		c.HTTP = updates.NewHTTPClient(30 * time.Second)
	}
	if c.ReleaseURL == "" {
		c.ReleaseURL = updates.DefaultReleaseURL
	}
	if c.PublicKey == "" {
		c.PublicKey = updates.ReleasePublicKey
	}
	if c.BundledDir == "" && c.DataDir != "" {
		c.BundledDir = filepath.Join(c.DataDir, "plugins", "bundled")
	}
	m := &Manager{c: c, nodeErrors: map[string]string{}, rulesOnly: map[string]bool{}, installed: map[string]string{}, ranges: defaultRanges(), wake: make(chan struct{}, 1), ingest: make(chan batch, 32), det: newDetections()}
	if b, e := c.Store.System().SystemSetting(context.Background(), "waf.cloudflare"); e == nil {
		var r Ranges
		if json.Unmarshal(b, &r) == nil && validRanges(r.CIDRs) {
			m.ranges = r
		}
	}
	return m
}
func (m *Manager) Settings(ctx context.Context) (core.WAFPlatform, error) {
	v := core.DefaultWAFPlatform()
	b, err := m.c.Store.System().SystemSetting(ctx, "waf")
	if errors.Is(err, core.ErrNotFound) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	err = json.Unmarshal(b, &v)
	v.ClientIP = normalizeClientIP(v.ClientIP)
	return v, err
}

func normalizeClientIP(c core.WAFClientIP) core.WAFClientIP {
	// Both legacy presets now select automatic direct/Cloudflare detection.
	if c.Mode == "direct" || c.Mode == "cloudflare" {
		c.Mode = "cloudflare"
		c.Header = ""
		c.TrustedCIDRs = []string{}
	}
	return c
}

func (m *Manager) Put(ctx context.Context, v core.WAFPlatform) error {
	if err := v.Validate(); err != nil {
		return err
	}
	v.ClientIP = normalizeClientIP(v.ClientIP)
	b, _ := json.Marshal(v)
	if err := m.c.Store.System().PutSystemSetting(ctx, "waf", b); err != nil {
		return err
	}
	m.Kick()
	if m.c.Routes != nil {
		return m.c.Routes.RefreshRoutes(ctx)
	}
	return nil
}
func (m *Manager) Kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
func (m *Manager) Reinstall() {
	m.mu.Lock()
	m.installed = map[string]string{}
	m.mu.Unlock()
	m.Kick()
}
func (m *Manager) OnHello(node string) {
	m.mu.Lock()
	delete(m.installed, node)
	m.mu.Unlock()
	m.Kick()
	m.det.hello(node)
}
func (m *Manager) View(ctx context.Context) (*View, error) {
	p, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	v := &View{Settings: p, Nodes: []NodeStatus{}, PowStats: m.PoWStats(ctx)}
	m.mu.Lock()
	v.Error = m.err
	v.CloudflareRanges = m.ranges
	m.mu.Unlock()
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		// A node still being promoted (PreparingIngress) is already reconciled by sync below,
		// including its node errors; leaving it out here hid those errors from the operator
		// until the promotion either succeeded or the readiness wait timed out.
		if !n.Ingress && !n.PreparingIngress() {
			continue
		}
		status := core.WAFPluginStatus{State: "offline"}
		if m.c.Agents != nil && m.c.Agents.Connected(n.ID) {
			status.State = "pending"
			if hb, ok := m.c.Agents.LastHeartbeat(n.ID); ok {
				_ = json.Unmarshal(hb.WafStatusJson, &status)
			}
		}
		m.mu.Lock()
		if e := m.nodeErrors[n.ID]; e != "" {
			status.State = "failed"
			status.Error = e
			if m.rulesOnly[n.ID] {
				// Custom rules are enforced by the edge; only the engine is missing, so this is
				// not a failure of anything that ran.
				status.State = StateRulesOnly
			}
		}
		m.mu.Unlock()
		var timings *core.WAFHealthSummary
		if len(status.Health) > 0 {
			var h core.WAFHealth
			for _, r := range status.Health {
				h.Merge(r.WAFHealth)
			}
			sum := h.Summary()
			timings, status.Health = &sum, nil
		}
		v.Nodes = append(v.Nodes, NodeStatus{Node: n.ID, WAFPluginStatus: status, Timings: timings, RulesUnsupported: m.c.Agents != nil && m.rulesUnsupported(n.ID), RateUnsupported: m.c.Agents != nil && m.rateUnsupported(n.ID)})
	}
	return v, nil
}
func (m *Manager) Run(ctx context.Context) {
	done := make(chan struct{})
	defer func() { <-done }()
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case b := <-m.ingest:
				m.ingestEvents(ctx, b)
			}
		}
	}()
	bansDone := make(chan struct{})
	defer func() { <-bansDone }()
	go func() {
		defer close(bansDone)
		m.runDetections(ctx)
	}()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	m.Kick()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
			m.sync(ctx)
		case <-tick.C:
			m.sync(ctx)
		}
	}
}
func (m *Manager) sync(ctx context.Context) {
	m.reconcile.Lock()
	defer m.reconcile.Unlock()
	p, err := m.Settings(ctx)
	if err != nil {
		return
	}
	if p.ClientIP.Mode == "cloudflare" {
		m.refreshRanges(ctx)
	}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return
	}
	for _, n := range nodes {
		if (!n.Ingress && !n.PreparingIngress()) || m.c.Agents == nil || !m.c.Agents.Connected(n.ID) {
			continue
		}
		want := fmt.Sprintf("%t:%s:%d:%d", p.Enabled, n.Version, p.CPU, p.MemoryMB)
		m.mu.Lock()
		current := m.installed[n.ID]
		m.mu.Unlock()
		if current == want {
			continue
		}
		d := &agentpb.SetWAFPlugin{Enabled: p.Enabled, Version: n.Version, CpuLimit: int32(p.CPU), MemoryLimitMb: int32(p.MemoryMB)}
		if p.Enabled {
			if n.Version != m.c.Version || !selfupdate.IsRelease(n.Version) {
				m.nodeError(n.ID, "upgrade this agent to the panel release before enabling WAF")
				continue
			}
			arch := n.Arch
			if arch != "amd64" && arch != "arm64" {
				m.nodeError(n.ID, "unsupported WAF architecture")
				continue
			}
			sum, err := m.stage(ctx, n.Version, arch)
			if errors.Is(err, ErrNoPlugin) {
				m.nodeRulesOnly(n.ID, strings.TrimPrefix(err.Error(), ErrNoPlugin.Error()+": "))
				continue
			}
			if err != nil {
				m.nodeError(n.ID, err.Error())
				continue
			}
			d.Sha256 = sum
			d.Url = strings.TrimRight(m.c.PanelURL(), "/") + "/downloads/plugins/" + n.Version + "/berth-waf-linux-" + arch
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		res, err := m.c.Agents.Send(cctx, n.ID, &agentpb.PanelMessage{RequestId: ids.New("req_"), Cmd: &agentpb.PanelMessage_WafPlugin{WafPlugin: d}})
		cancel()
		if err != nil || !res.GetOk() {
			m.nodeError(n.ID, "agent refused WAF configuration; upgrade it and check isolation support")
			continue
		}
		m.mu.Lock()
		m.installed[n.ID] = want
		delete(m.nodeErrors, n.ID)
		delete(m.rulesOnly, n.ID)
		m.mu.Unlock()
	}
	if m.c.Telemetry == nil || m.c.TelemetryMigrated == nil || m.c.TelemetryMigrated() {
		orgs, err := m.c.Store.System().ListOrgs(ctx)
		if err == nil {
			for _, o := range orgs {
				_ = m.c.Store.Org(o.ID).PruneWAFEvents(ctx, time.Now().Add(-time.Duration(p.RetentionDays)*24*time.Hour))
			}
		}
	}
}
func (m *Manager) nodeError(id, e string) {
	m.mu.Lock()
	m.nodeErrors[id] = e
	delete(m.rulesOnly, id)
	m.mu.Unlock()
}

// nodeRulesOnly records that no plugin can be installed on a node. The text still reaches
// NodeError (promoting an ingress node waits for the engine), but the node is shown as
// rules_only, not failed.
func (m *Manager) nodeRulesOnly(id, e string) {
	m.mu.Lock()
	m.nodeErrors[id] = e
	m.rulesOnly[id] = true
	m.mu.Unlock()
}

// NodeError returns the last WAF reconciliation failure recorded for a node (sync), or "" if
// none. The ingress manager surfaces this into a promoting node's phase message so a
// disqualifying WAF problem does not just time out with a generic "did not become ready" error.
func (m *Manager) NodeError(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nodeErrors[id]
}
func (m *Manager) stage(ctx context.Context, version, arch string) (string, error) {
	name := "berth-waf-linux-" + arch
	dir := filepath.Join(m.c.DataDir, "plugins", "waf", version)
	path := filepath.Join(dir, name)
	// The plugin that shipped with this panel build comes first: it is covered by the same
	// install-time verification as the panel binary (SHA256SUMS, minisign with --require-signature)
	// and needs no network. Only a panel without one asks the release channel.
	if sum, ok, err := m.stageBundled(version, name, dir, path); ok || err != nil {
		return sum, err
	}
	client := &updates.Client{ReleaseURL: m.c.ReleaseURL, HTTP: m.c.HTTP}
	rel, err := client.Release(ctx, version)
	if updates.IsNotFound(err) {
		return "", noPluginError("no signed release exists for version " + version)
	}
	if err != nil {
		var ce *updates.CheckError
		if errors.As(err, &ce) && ce.Code == updates.CodeNetwork {
			return "", errors.New("No WAF plugin is bundled with this panel and the release channel is unreachable (" + ce.Msg + "); check the panel's network or reinstall from a release archive")
		}
		return "", errors.New("No WAF plugin is bundled with this panel and the release metadata for " + version + " is invalid")
	}
	read := func(name string) ([]byte, error) {
		a, ok := rel.Assets[name]
		if !ok {
			return nil, errors.New("WAF signed artifact missing from release")
		}
		var b bytes.Buffer
		if err := client.Download(ctx, a, &b, 1<<20); err != nil {
			return nil, errors.New("WAF release verification files unavailable")
		}
		return b.Bytes(), nil
	}
	sums, err := read(updates.SumsAsset)
	if err != nil {
		return "", err
	}
	sig, err := read(updates.SigAsset)
	if err != nil {
		return "", err
	}
	if updates.VerifyReleaseSignature(m.c.PublicKey, rel.Tag, sums, sig) != nil {
		return "", errors.New("WAF release signature invalid")
	}
	hashes, err := updates.ParseSums(sums)
	if err != nil || len(hashes[name]) != 64 {
		return "", errors.New("WAF checksum absent from signed manifest")
	}
	sum := hashes[name]
	if fileSHA256(path) == sum {
		return sum, nil
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	a, ok := rel.Assets[name]
	if !ok {
		return "", noPluginError("the signed release for " + version + " has no " + name)
	}
	f, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = client.Download(ctx, a, f, 64<<20); err != nil {
		return "", errors.New("WAF download failed")
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	tmp, err := selfupdate.WriteFileSync(dir, ".verified-*", f, 0600, 64<<20, sum)
	if err != nil {
		return "", errors.New("WAF artifact checksum failed")
	}
	if err = os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return sum, nil
}

// maxPlugin bounds a plugin binary, bundled or downloaded.
const maxPlugin = 64 << 20

// fileSHA256 is the hex SHA-256 of a file of at most maxPlugin bytes, "" when it is missing,
// not a regular file (a symlink is not one: os.Open would follow it to wherever it points,
// and a bundled or staged plugin is ours, never a link) or too large.
func fileSHA256(path string) string {
	li, err := os.Lstat(path)
	if err != nil || !li.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	// The file opened is the one inspected: a link swapped in between is not followed.
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || !os.SameFile(li, st) || st.Size() > maxPlugin {
		return ""
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxPlugin+1)); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// stageBundled stages the plugin that shipped with this panel, if there is one (ok). The
// checksum is computed here: the bundle is as trusted as the panel binary next to it, which
// the installer already verified.
func (m *Manager) stageBundled(version, name, dir, path string) (sum string, ok bool, err error) {
	if m.c.BundledDir == "" {
		return "", false, nil
	}
	src := filepath.Join(m.c.BundledDir, version, name)
	sum = fileSHA256(src)
	if sum == "" {
		return "", false, nil
	}
	if fileSHA256(path) == sum {
		return sum, true, nil
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", true, err
	}
	f, err := os.Open(src)
	if err != nil {
		return "", true, err
	}
	defer f.Close()
	tmp, err := selfupdate.WriteFileSync(dir, ".verified-*", f, 0600, maxPlugin, sum)
	if err != nil {
		return "", true, errors.New("bundled WAF plugin changed while it was being staged")
	}
	if err = os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", true, err
	}
	return sum, true, nil
}
func (m *Manager) Download(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "HEAD" {
		w.WriteHeader(405)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/downloads/plugins/"), "/")
	if len(parts) != 2 || !selfupdate.IsRelease(parts[0]) || (parts[1] != "berth-waf-linux-amd64" && parts[1] != "berth-waf-linux-arm64") {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(m.c.DataDir, "plugins", "waf", parts[0], parts[1]))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, parts[1], st.ModTime(), f)
}
func (m *Manager) EdgeInput(ctx context.Context, domains []core.Domain) (*routing.EdgeInput, error) {
	added := m.blocksAdded.Load()
	out, err := m.c.Edge.EdgeInput(ctx, domains)
	if err != nil {
		return nil, err
	}
	// Read once: every host of one table gets the same answer. A node that connects or leaves
	// recomputes the routes (deploy.Orchestrator.OnHello and NodeDisconnected).
	checkV2, err := m.edgeCheckV2(ctx)
	if err != nil {
		return nil, err
	}
	p, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	clientIP, err := m.ClientIP(ctx)
	if err != nil {
		return nil, err
	}
	// An invalid policy would make agents reject every route push; send none instead.
	if clientIP.Validate() == nil {
		out.ClientIPPolicy = &clientIP
	}
	p.ClientIP = clientIP
	st := routing.CachedStore(ctx, m.c.Store)
	settings := map[[2]string]*core.WAFSettings{}
	envs := map[[2]string]*core.Environment{}
	repos := map[[3]string]*core.WAFRepo{}
	blocks := blockCover{m: m, orgs: map[string][]core.WAFIPBlock{}}
	keys := eventKeys{m: m, projects: map[[2]string]map[string][]core.WAFEventKey{}}
	gateways := gatewayKeys{m: m, projects: map[[2]string]map[[2]string][]core.WAFEventKey{}}
	for _, d := range domains {
		if d.StorageEndpoint {
			continue
		}
		os := st.Org(d.OrgID)
		ek := [2]string{d.OrgID, d.EnvironmentID}
		env, seenEnv := envs[ek]
		if !seenEnv {
			env, err = os.Environment(ctx, d.EnvironmentID)
			if errors.Is(err, core.ErrNotFound) {
				envs[ek] = nil
				continue
			}
			if err != nil {
				return nil, err
			}
			envs[ek] = env
		}
		if env == nil || env.Status == core.EnvDeleted {
			continue
		}
		key := [2]string{d.OrgID, env.ProjectID}
		s, ok := settings[key]
		if !ok {
			s, err = os.WAFSettings(ctx, env.ProjectID)
			if err != nil {
				return nil, err
			}
			settings[key] = s
		}
		detection := core.EdgeWAFDetection(*s, env.Kind, env.ProjectID)
		if d.StorageBucket != "" {
			// A public bucket has no firewall and nobody is judged there; blocked is blocked.
			if out.Guards == nil {
				out.Guards = map[string]*core.WAFDetectionProfile{}
			}
			out.Guards[d.ID] = detection
			continue
		}
		var profile *core.WAFProfile
		if p.Enabled {
			var repo *core.WAFRepo
			if s.AllowRepoConfig && !env.FromFork {
				rk := [3]string{d.OrgID, d.ServiceID, env.ID}
				var seenRepo bool
				repo, seenRepo = repos[rk]
				if !seenRepo {
					if live, e := os.LiveDeployment(ctx, d.ServiceID, env.ID); e == nil {
						if b, e := os.DeploymentJobConfig(ctx, live.ID); e == nil {
							var c berthjson.Config
							if json.Unmarshal(b, &c) == nil {
								repo = c.WAF
							}
						}
					}
					repos[rk] = repo
				}
			}
			profile = core.EffectiveServiceWAF(p, *s, env.Kind, d.ServiceID, repo)
		}
		// Edge PoW Attack Mode runs natively inside Berth Edge even when Coraza WAF is off.
		attackMode := gradeAttackMode(core.EffectiveAttackMode(*s, env.Kind), checkV2)
		h, served := out.Hosts[d.ID]
		blocked, err := blocks.cover(ctx, os, env)
		if err != nil {
			return nil, err
		}
		gateway, err := gateways.of(ctx, os, env, d.ServiceID)
		if err != nil {
			return nil, err
		}
		if profile == nil && attackMode == nil && !served && !blocked && gateway == nil {
			continue // detection alone never puts a domain behind the edge
		}
		h.Gateway = gateway
		if detection.Mode != core.WAFDetectOff {
			if detection.EventKeys, err = keys.of(ctx, os, env); err != nil {
				return nil, err
			}
		}
		h.Detection = detection
		if profile != nil {
			h.WAF = profile
		}
		if attackMode != nil {
			h.AttackMode = attackMode
		}
		out.Hosts[d.ID] = h
	}
	next := out.Computed
	out.Computed = func(version string) {
		m.blocksComputed(added, version)
		if next != nil {
			next(version)
		}
	}
	return out, nil
}
func (m *Manager) Receive(node string, b []byte) {
	if len(b) > 1<<20 {
		return
	}
	select {
	case m.ingest <- batch{node: node, data: append([]byte(nil), b...)}:
	default:
	}
}

// maxEventCount bounds WAFEvent.Count on ingestion: a node merges at most what it sees in one
// merge window, which no node comes near.
const maxEventCount = 10_000_000

func (m *Manager) ingestEvents(ctx context.Context, b batch) {
	var es []core.WAFEvent
	// Matches the agent's per-heartbeat drain batch (wafplugin.eventDrainBatch): a batch this
	// size, even entirely one org's events, must still fit AddWAFEvents's own per-call bound.
	if json.Unmarshal(b.data, &es) != nil || len(es) > 700 {
		return
	}
	n, err := m.c.Store.System().Node(ctx, b.node)
	if err != nil || !n.Ingress {
		return
	}
	type scopeKey struct{ org, svc, env string }
	type scopeInfo struct {
		projectID string
		hosts     map[string]bool
	}
	scopes := make(map[scopeKey]*scopeInfo)
	byOrg := map[string][]core.WAFEvent{}
	now := time.Now().UTC()
	for _, e := range es {
		sk := scopeKey{e.OrgID, e.ServiceID, e.EnvironmentID}
		si, seen := scopes[sk]
		if !seen {
			os := m.c.Store.Org(e.OrgID)
			svc, err := os.Service(ctx, e.ServiceID)
			if err == nil {
				env, err := os.Environment(ctx, e.EnvironmentID)
				if err == nil && env.ProjectID == svc.ProjectID {
					if domains, err := os.Domains(ctx, e.ServiceID, e.EnvironmentID); err == nil {
						hosts := make(map[string]bool, len(domains))
						for _, d := range domains {
							hosts[d.Hostname] = true
						}
						si = &scopeInfo{projectID: svc.ProjectID, hosts: hosts}
					}
				}
			}
			scopes[sk] = si
		}
		if si == nil || !si.hosts[e.Host] {
			continue
		}
		if len(e.RequestID) > 64 || len(e.Method) > 16 || len(e.ClientIP) > 64 || len(e.Host) > 253 || len(e.Matches) > 32 || (e.Action != "log" && e.Action != "block") || !e.ValidOrigin() {
			continue
		}
		// A node reports how many requests a merged event stands for; the value is bounded, not
		// trusted: it is shown to users and must not overflow what they add up.
		e.Count = min(max(e.Count, 0), maxEventCount)
		e.NodeID = b.node
		e.ProjectID = si.projectID
		// When it happened, as the node saw it, if that is plausible: events wait on the node
		// while the panel is away (its upgrade, an agent restart), and stamping them on arrival
		// would move them all to the moment the panel came back. A node clock that is off
		// falls back to the arrival time.
		if e.At.IsZero() || e.At.After(now.Add(time.Minute)) || e.At.Before(now.Add(-24*time.Hour)) {
			e.At = now
		} else {
			e.At = e.At.UTC()
		}
		e.ID = fmt.Sprintf("%020d-%s", e.At.UnixNano(), ids.New("waf_"))
		byOrg[e.OrgID] = append(byOrg[e.OrgID], e)
	}
	for org, items := range byOrg {
		if m.c.Telemetry != nil {
			if o, err := m.c.Store.Org(org).Get(ctx); err == nil && o != nil && telemetry.ValidateOrgSlug(o.Slug) == nil {
				_ = m.c.Telemetry.AddWAFEvents(ctx, org, o.Slug, items)
				continue
			}
		}
		_ = m.c.Store.Org(org).AddWAFEvents(ctx, items)
	}
}

// ClientIP is shared by ingress plugins even when WAF inspection is disabled.
func (m *Manager) ClientIP(ctx context.Context) (core.WAFClientIP, error) {
	p, err := m.Settings(ctx)
	if err != nil {
		return core.WAFClientIP{}, err
	}
	if p.ClientIP.Mode == "cloudflare" {
		m.mu.Lock()
		p.ClientIP.TrustedCIDRs = append([]string(nil), m.ranges.CIDRs...)
		m.mu.Unlock()
	}
	return p.ClientIP, nil
}
func (m *Manager) RefreshClientIP(ctx context.Context) {
	p, err := m.Settings(ctx)
	if err == nil && p.ClientIP.Mode == "cloudflare" {
		m.refreshRanges(ctx)
	}
}
