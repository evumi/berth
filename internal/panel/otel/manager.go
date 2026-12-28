package otel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/moehooks"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/updates"
	"github.com/evumi/berth/internal/selfupdate"
)

const (
	reconcileInterval      = 30 * time.Second
	pruneInterval          = 5 * time.Minute
	dynamicSampleInterval  = 60 * time.Second
	dynamicSampleTTL       = 3 * time.Minute
	maxErrorGroupCacheSize      = 512
	maxErrorGroupPerMin         = 10
	maxErrorGroupExecsPerRequest = 20
)

var unsafeRouterChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

type dynamicOverride struct {
	tracesSamplerRatio *float64
	slowThresholdMS    *int
	storeNormalRatio   *float64
	expiresAt          time.Time
}

type errorGroupEntry struct {
	result    moehooks.OTelErrorGroupResult
	expiresAt time.Time
}

type svcRateWindow struct {
	windowStart time.Time
	count       int
}

// Manager orchestrates the berth-otel plugin lifecycle, per-org destination CRUD,
// mTLS config distribution, batch ingestion, periodic pruning, dynamic moejs sampling,
// and Trace/RED/Service Map queries.
type Manager struct {
	cfg       Config
	mu        sync.Mutex
	reconcile sync.Mutex

	installed  map[string]string
	configHash map[string]string
	nodeErrors map[string]string
	// capDropped counts traces refused per node because their org was at its storage cap.
	capDropped map[string]uint64

	dynMu     sync.RWMutex
	dynPolicy map[string]dynamicOverride // key: serviceID + ":" + envID

	errGroupMu    sync.Mutex
	errGroupCache map[string]errorGroupEntry
	errGroupRate  map[string]svcRateWindow

	sentryRateMu   sync.Mutex
	sentryProjRate map[int64]svcRateWindow

	// Org-scoped immutable metadata caches for OTel batch ingestion (60s TTL, bounded).
	metaMu       sync.RWMutex
	svcProjCache map[orgSvcCacheKey]cachedProjectID
	depMetaCache map[orgDepCacheKey]cachedDepMeta

	wake    chan struct{}
	pruneCh chan *orgPruneReq
}

// New constructs an OTel Manager. Call Run(ctx) to start background reconciliation, pruning
// and dynamic sampling loops.
func New(cfg Config) *Manager {
	if cfg.HTTP == nil {
		cfg.HTTP = updates.NewHTTPClient(30 * time.Second)
	}
	if cfg.ReleaseURL == "" {
		cfg.ReleaseURL = updates.DefaultReleaseURL
	}
	if cfg.PublicKey == "" {
		cfg.PublicKey = updates.ReleasePublicKey
	}
	if cfg.TestTimeout <= 0 {
		cfg.TestTimeout = 10 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Manager{
		cfg:           cfg,
		installed:     map[string]string{},
		configHash:    map[string]string{},
		nodeErrors:    map[string]string{},
		capDropped:    map[string]uint64{},
		dynPolicy:     map[string]dynamicOverride{},
		errGroupCache: map[string]errorGroupEntry{},
		errGroupRate:  map[string]svcRateWindow{},
		svcProjCache:  map[orgSvcCacheKey]cachedProjectID{},
		depMetaCache:  map[orgDepCacheKey]cachedDepMeta{},
		wake:          make(chan struct{}, 1),
		pruneCh:       make(chan *orgPruneReq, 32),
	}
}

func (m *Manager) now() time.Time { return m.cfg.Now().UTC() }

// Settings returns the normalized platform-wide OTel plugin settings.
func (m *Manager) Settings(ctx context.Context) (core.OTelPlatform, error) {
	v := core.DefaultOTelPlatform()
	if m.cfg.Store == nil {
		return v, nil
	}
	b, err := m.cfg.Store.System().SystemSetting(ctx, "otel")
	if errors.Is(err, core.ErrNotFound) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, err
	}
	return core.NormalizeOTelPlatform(v)
}

// PutSettings validates and persists the platform-wide OTel plugin settings, then triggers sync.
func (m *Manager) PutSettings(ctx context.Context, v core.OTelPlatform) error {
	norm, err := core.NormalizeOTelPlatform(v)
	if err != nil {
		return err
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return err
	}
	if err := m.cfg.Store.System().PutSystemSetting(ctx, "otel", b); err != nil {
		return err
	}
	// Keep TelemetryPlatform.OTelWarmDays synchronized with OTelPlatform.WarmRetentionDays
	// even on fresh panels where the "telemetry" setting has not been persisted yet.
	var tp core.TelemetryPlatform
	var syncTP bool
	tb, terr := m.cfg.Store.System().SystemSetting(ctx, "telemetry")
	if terr == nil && len(tb) > 0 {
		if json.Unmarshal(tb, &tp) == nil {
			syncTP = true
		}
	} else if errors.Is(terr, core.ErrNotFound) {
		tp = core.DefaultTelemetryPlatform()
		syncTP = true
	}
	if syncTP {
		tp.OTelWarmDays = norm.WarmRetentionDays
		if tpNorm, nerr := core.NormalizeTelemetryPlatform(tp); nerr == nil {
			tpNorm.ColdArchive.S3.CredentialsConfigured = false
			tpNorm.ColdArchive.S3.AccessKeyLast4 = ""
			if synced, merr := json.Marshal(tpNorm); merr == nil {
				_ = m.cfg.Store.System().PutSystemSetting(ctx, "telemetry", synced)
			}
		}
	}
	m.mu.Lock()
	m.installed = map[string]string{}
	m.configHash = map[string]string{}
	m.mu.Unlock()
	m.Kick()
	m.refreshRoutesAsync()
	return nil
}

func (m *Manager) refreshRoutesAsync() {
	if m.cfg.Routes == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = m.cfg.Routes.RefreshRoutes(ctx)
	}()
}

// Kick schedules an immediate reconciliation pass.
func (m *Manager) Kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// NotifyConfigChanged invalidates cached per-node SetOtelConfig hashes and schedules a sync.
func (m *Manager) NotifyConfigChanged() {
	m.mu.Lock()
	m.configHash = map[string]string{}
	m.mu.Unlock()
	m.Kick()
	m.refreshRoutesAsync()
}

// OnHello clears cached node installation/config state when a node connects or reconnects.
func (m *Manager) OnHello(nodeID string) {
	m.mu.Lock()
	delete(m.installed, nodeID)
	delete(m.configHash, nodeID)
	delete(m.nodeErrors, nodeID)
	m.mu.Unlock()
	m.Kick()
}

// NodeError returns the latest reconciliation error recorded for nodeID, or "".
func (m *Manager) NodeError(nodeID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nodeErrors[nodeID]
}

func (m *Manager) setNodeError(nodeID, msg string) {
	m.mu.Lock()
	m.nodeErrors[nodeID] = msg
	m.mu.Unlock()
}

func (m *Manager) schedulePrune(orgID, orgSlug string) {
	select {
	case m.pruneCh <- &orgPruneReq{orgID: orgID, orgSlug: orgSlug}:
	default:
	}
}

func isOTelTargetNode(n core.Node) bool {
	return n.Worker || n.Ingress || n.PreparingIngress()
}

// View returns the platform OTel plugin settings, per-node plugin status, and per-org storage usage.
func (m *Manager) View(ctx context.Context) (*PlatformView, error) {
	p, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	out := &PlatformView{
		Settings: p,
		Nodes:    []NodeStatus{},
		Storage:  []core.OTelOrgStorageUsage{},
	}
	nodes, err := m.cfg.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if !isOTelTargetNode(n) {
			continue
		}
		st := core.OTelPluginStatus{State: "offline"}
		if m.cfg.Agents != nil && m.cfg.Agents.Connected(n.ID) {
			st.State = "pending"
			if !p.Enabled {
				st.State = "disabled"
			}
			if hb, ok := m.cfg.Agents.LastHeartbeat(n.ID); ok && len(hb.GetOtelStatusJson()) > 0 {
				_ = json.Unmarshal(hb.GetOtelStatusJson(), &st)
			}
		}
		m.mu.Lock()
		if msg := m.nodeErrors[n.ID]; msg != "" && p.Enabled {
			st.State, st.Error = "failed", msg
		}
		st.Dropped += m.capDropped[n.ID]
		m.mu.Unlock()
		out.Nodes = append(out.Nodes, NodeStatus{Node: n.ID, Name: n.Name, OTelPluginStatus: st})
	}
	if m.cfg.Telemetry != nil {
		maxBytes := int64(p.MaxStorageMBPerOrg) << 20
		orgs, oerr := m.cfg.Store.System().ListOrgs(ctx)
		if oerr == nil {
			orgMap := make(map[string]string, len(orgs))
			for _, o := range orgs {
				if validOrgSlug(o.Slug) {
					orgMap[o.ID] = o.Slug
				}
			}
			usage, err := m.cfg.Telemetry.AllOrgUsage(ctx, orgMap, maxBytes, p.RetentionDays)
			if err != nil {
				m.cfg.Log.Warn("otel all org usage", "err", err)
			} else if usage != nil {
				for i := range usage {
					usage[i].WarmRetentionDays = p.WarmRetentionDays
				}
				out.Storage = usage
			}
		}
	}
	return out, nil
}

// DeleteOrgStorage deletes an org's isolated <DataDir>/otel/<org-slug>/ database directory.
func (m *Manager) DeleteOrgStorage(ctx context.Context, orgSlug string) error {
	if m.cfg.Telemetry == nil || !validOrgSlug(orgSlug) {
		return nil
	}
	return m.cfg.Telemetry.DeleteOrg(ctx, orgSlug)
}

// Run executes the background reconciliation, 5-minute FIFO prune sweep, and 60s dynamic
// moejs sampling refresh loops until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	reconcileTick := time.NewTicker(reconcileInterval)
	pruneTick := time.NewTicker(pruneInterval)
	sampleTick := time.NewTicker(dynamicSampleInterval)
	defer reconcileTick.Stop()
	defer pruneTick.Stop()
	defer sampleTick.Stop()

	m.Kick()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
			m.Sync(ctx)
		case <-reconcileTick.C:
			m.Sync(ctx)
		case <-pruneTick.C:
			m.PruneAllOrgs(ctx)
		case req := <-m.pruneCh:
			if req != nil {
				m.pruneOneOrg(ctx, req.orgID, req.orgSlug)
			}
		case <-sampleTick.C:
			m.RefreshDynamicSampling(ctx)
		}
	}
}

// Sync reconciles SetOtelPlugin and SetOtelConfig across all connected target nodes.
func (m *Manager) Sync(ctx context.Context) {
	m.reconcile.Lock()
	defer m.reconcile.Unlock()
	if m.cfg.Store == nil || m.cfg.Agents == nil {
		return
	}
	p, err := m.Settings(ctx)
	if err != nil {
		return
	}
	nodes, err := m.cfg.Store.System().ListNodes(ctx)
	if err != nil {
		return
	}

	// 1. Reconcile berth-otel plugin binary & cgroup limits on worker/ingress nodes.
	var connected []core.Node
	for _, n := range nodes {
		if !isOTelTargetNode(n) || !m.cfg.Agents.Connected(n.ID) {
			continue
		}
		connected = append(connected, n)
		want := fmt.Sprintf("%t:%s:%d:%d:%d", p.Enabled, n.Version, p.CPU, p.MemoryMB, p.GRPCPort)
		m.mu.Lock()
		same := m.installed[n.ID] == want
		m.mu.Unlock()
		if same {
			continue
		}
		cmd := &agentpb.SetOtelPlugin{
			Enabled:       p.Enabled,
			Version:       n.Version,
			CpuLimit:      int32(p.CPU),
			MemoryLimitMb: int32(p.MemoryMB),
			GrpcPort:      int32(p.GRPCPort),
		}
		if p.Enabled {
			if n.Version != m.cfg.Version || !selfupdate.IsRelease(n.Version) || (n.Arch != "amd64" && n.Arch != "arm64") {
				m.setNodeError(n.ID, "OTel requires a matching released agent on amd64 or arm64")
				continue
			}
			sum, err := m.stage(ctx, n.Version, n.Arch)
			if err != nil {
				m.setNodeError(n.ID, err.Error())
				continue
			}
			cmd.Sha256 = sum
			panelURL := ""
			if m.cfg.PanelURL != nil {
				panelURL = strings.TrimRight(m.cfg.PanelURL(), "/")
			}
			cmd.Url = panelURL + "/downloads/otel/" + n.Version + "/berth-otel-linux-" + n.Arch
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		res, err := m.cfg.Agents.Send(cctx, n.ID, &agentpb.PanelMessage{
			RequestId: ids.New("req"),
			Cmd:       &agentpb.PanelMessage_OtelPlugin{OtelPlugin: cmd},
		})
		cancel()
		if err != nil || !res.GetOk() {
			m.setNodeError(n.ID, "agent refused OTel plugin configuration; upgrade it and check isolation support")
			continue
		}
		m.mu.Lock()
		m.installed[n.ID] = want
		delete(m.nodeErrors, n.ID)
		m.mu.Unlock()
	}

	if !p.Enabled || len(connected) == 0 {
		return
	}

	// 2. Push least-privilege SetOtelConfig per node: an org's decrypted destination headers
	//    travel ONLY over mTLS and ONLY to nodes running instances of that org (or ingress
	//    nodes carrying edge_tracing routes for that org).
	m.syncConfigs(ctx, connected, p)
}

type svcEnvKey struct {
	serviceID string
	envID     string
}

func (m *Manager) syncConfigs(ctx context.Context, nodes []core.Node, p core.OTelPlatform) {
	live, err := m.cfg.Store.System().AllLiveInstances(ctx)
	if err != nil {
		m.cfg.Log.Warn("otel sync: list live instances", "err", err)
		return
	}
	domains, err := m.cfg.Store.System().AllDomains(ctx)
	if err != nil {
		m.cfg.Log.Warn("otel sync: list domains", "err", err)
		return
	}

	nodeOrgs := map[string]map[string]bool{}
	nodeLivePairs := map[string]map[string]map[svcEnvKey]bool{}
	for _, inst := range live {
		if inst.State == core.InstanceDraining || inst.NodeID == "" || inst.OrgID == "" {
			continue
		}
		if nodeOrgs[inst.NodeID] == nil {
			nodeOrgs[inst.NodeID] = map[string]bool{}
		}
		nodeOrgs[inst.NodeID][inst.OrgID] = true
		if inst.ServiceID != "" && inst.EnvironmentID != "" {
			if nodeLivePairs[inst.NodeID] == nil {
				nodeLivePairs[inst.NodeID] = map[string]map[svcEnvKey]bool{}
			}
			if nodeLivePairs[inst.NodeID][inst.OrgID] == nil {
				nodeLivePairs[inst.NodeID][inst.OrgID] = map[svcEnvKey]bool{}
			}
			nodeLivePairs[inst.NodeID][inst.OrgID][svcEnvKey{serviceID: inst.ServiceID, envID: inst.EnvironmentID}] = true
		}
	}

	// Build edge routes (for edge_tracing: true) and ingress org/service sets (including
	// browser_rum and disabled services) for ingress and preparing-ingress nodes.
	var edgeRoutes []*agentpb.OtelEdgeRoute
	edgeOrgs := map[string]bool{}
	ingressActivePairs := map[string]map[svcEnvKey]bool{}
	ingressDisabledPairs := map[string]map[svcEnvKey]bool{}
	addPair := func(dst map[string]map[svcEnvKey]bool, orgID string, k svcEnvKey) {
		if k.serviceID == "" || k.envID == "" {
			return
		}
		if dst[orgID] == nil {
			dst[orgID] = map[svcEnvKey]bool{}
		}
		dst[orgID][k] = true
	}

	type orgMeta struct {
		svcs map[string]*core.Service
		envs map[string]*core.Environment
		prjs map[string]*core.Project
	}
	cache := map[string]*orgMeta{}
	getMeta := func(orgID string) *orgMeta {
		if om, ok := cache[orgID]; ok {
			return om
		}
		om := &orgMeta{svcs: map[string]*core.Service{}, envs: map[string]*core.Environment{}, prjs: map[string]*core.Project{}}
		cache[orgID] = om
		return om
	}
	for _, dom := range domains {
		if dom.StorageEndpoint || dom.StorageBucket != "" || dom.OrgID == "" || dom.ServiceID == "" {
			continue
		}
		os := m.cfg.Store.Org(dom.OrgID)
		om := getMeta(dom.OrgID)
		pair := svcEnvKey{serviceID: dom.ServiceID, envID: dom.EnvironmentID}
		svc, ok := om.svcs[dom.ServiceID]
		if !ok {
			var err error
			svc, err = os.Service(ctx, dom.ServiceID)
			if err != nil {
				om.svcs[dom.ServiceID] = nil
				addPair(ingressDisabledPairs, dom.OrgID, pair)
				continue
			}
			om.svcs[dom.ServiceID] = svc
		}
		if svc == nil {
			addPair(ingressDisabledPairs, dom.OrgID, pair)
			continue
		}
		if svc.Platform != "" {
			continue
		}
		if svc.Deleting {
			addPair(ingressDisabledPairs, dom.OrgID, pair)
			continue
		}
		env, ok := om.envs[dom.EnvironmentID]
		if !ok {
			var err error
			env, err = os.Environment(ctx, dom.EnvironmentID)
			if err != nil {
				om.envs[dom.EnvironmentID] = nil
				addPair(ingressDisabledPairs, dom.OrgID, pair)
				continue
			}
			om.envs[dom.EnvironmentID] = env
		}
		if env == nil || env.Status == core.EnvDeleted {
			addPair(ingressDisabledPairs, dom.OrgID, pair)
			continue
		}
		eff := resolveEffectiveServiceOTel(ctx, os, svc, env)
		effSvc := withEffectiveOTel(svc, eff)
		active, _, _, _, err := m.effectiveServiceOTel(ctx, os, p, effSvc, env)
		if err != nil || !active || eff == nil || (!eff.EdgeTracing && !eff.BrowserRUM) {
			addPair(ingressDisabledPairs, dom.OrgID, pair)
			continue
		}
		edgeOrgs[dom.OrgID] = true
		addPair(ingressActivePairs, dom.OrgID, pair)
		if eff.EdgeTracing {
			prj, ok := om.prjs[svc.ProjectID]
			if !ok {
				prj, _ = os.Project(ctx, svc.ProjectID)
				om.prjs[svc.ProjectID] = prj
			}
			prjSlug := ""
			if prj != nil {
				prjSlug = prj.Slug
			}
			edgeRoutes = append(edgeRoutes, &agentpb.OtelEdgeRoute{
				Router:          routing.DomainRouterPrefix + unsafeRouterChars.ReplaceAllString(dom.ID, "_") + "@file",
				OrgId:           dom.OrgID,
				ProjectId:       svc.ProjectID,
				ProjectSlug:     prjSlug,
				EnvironmentId:   env.ID,
				EnvironmentName: env.Name,
				EnvironmentKind: string(env.Kind),
				ServiceId:       svc.ID,
				ServiceName:     effectiveServiceName(effSvc),
			})
		}
	}
	slices.SortFunc(edgeRoutes, func(a, b *agentpb.OtelEdgeRoute) int {
		return strings.Compare(a.Router, b.Router)
	})

	marshalOpts := proto.MarshalOptions{Deterministic: true}
	for _, n := range nodes {
		isIngress := n.Ingress || n.PreparingIngress()
		orgSet := map[string]bool{}
		for orgID := range nodeOrgs[n.ID] {
			orgSet[orgID] = true
		}
		var nodeEdge []*agentpb.OtelEdgeRoute
		if isIngress {
			if len(edgeRoutes) > 0 {
				nodeEdge = edgeRoutes
			}
			for orgID := range edgeOrgs {
				orgSet[orgID] = true
			}
			for orgID := range ingressDisabledPairs {
				orgSet[orgID] = true
			}
		}
		var orgIDs []string
		for orgID := range orgSet {
			orgIDs = append(orgIDs, orgID)
		}
		slices.Sort(orgIDs)
		cfgMsg := &agentpb.SetOtelConfig{
			Orgs:       make([]*agentpb.OtelOrgConfig, 0, len(orgIDs)),
			EdgeRoutes: nodeEdge,
		}
		for _, orgID := range orgIDs {
			oc, err := m.buildOrgConfig(ctx, orgID, n.ID, p, nodeLivePairs[n.ID][orgID], isIngress, ingressActivePairs[orgID], ingressDisabledPairs[orgID])
			if err != nil {
				m.cfg.Log.Warn("otel sync: build org config", "org", orgID, "node", n.ID, "err", err)
				continue
			}
			if oc != nil {
				cfgMsg.Orgs = append(cfgMsg.Orgs, oc)
			}
		}
		raw, err := marshalOpts.Marshal(cfgMsg)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(raw)
		hash := hex.EncodeToString(sum[:])

		m.mu.Lock()
		same := m.configHash[n.ID] == hash
		m.mu.Unlock()
		if same {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		res, err := m.cfg.Agents.Send(cctx, n.ID, &agentpb.PanelMessage{
			RequestId: ids.New("req"),
			Cmd:       &agentpb.PanelMessage_OtelConfig{OtelConfig: cfgMsg},
		})
		cancel()
		if err != nil || !res.GetOk() {
			m.cfg.Log.Warn("otel sync: push config failed", "node", n.ID, "err", err)
			continue
		}
		m.mu.Lock()
		m.configHash[n.ID] = hash
		m.mu.Unlock()
	}
}

func (m *Manager) buildOrgConfig(
	ctx context.Context,
	orgID, forNodeID string,
	p core.OTelPlatform,
	livePairs map[svcEnvKey]bool,
	isIngress bool,
	ingressActive map[svcEnvKey]bool,
	ingressDisabled map[svcEnvKey]bool,
) (*agentpb.OtelOrgConfig, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	oc := &agentpb.OtelOrgConfig{
		OrgId:   org.ID,
		OrgSlug: org.Slug,
	}

	projects, err := os.Projects(ctx)
	if err != nil {
		return nil, err
	}
	emitted := map[svcEnvKey]bool{}
	anyActive := false
	for _, prj := range projects {
		svcs, err := os.Services(ctx, prj.ID)
		if err != nil {
			continue
		}
		envs, err := os.Environments(ctx, prj.ID)
		if err != nil {
			continue
		}
		for i := range svcs {
			svc := &svcs[i]
			if svc.Platform != "" {
				continue
			}
			for j := range envs {
				env := &envs[j]
				if env.CapabilityScope {
					continue
				}
				k := svcEnvKey{serviceID: svc.ID, envID: env.ID}
				hasLive := livePairs[k]
				hasIngressActive := isIngress && ingressActive[k]
				hasIngressDisabled := isIngress && ingressDisabled[k]
				if prj.Deleting || svc.Deleting || env.Status == core.EnvDeleted {
					if hasLive || hasIngressActive || hasIngressDisabled {
						oc.Services = append(oc.Services, &agentpb.OtelServicePolicy{
							ServiceId:     svc.ID,
							EnvironmentId: env.ID,
							Enabled:       false,
						})
						emitted[k] = true
					}
					continue
				}
				eff := resolveEffectiveServiceOTel(ctx, os, svc, env)
				effSvc := withEffectiveOTel(svc, eff)
				active, _, spec, _, err := m.effectiveServiceOTel(ctx, os, p, effSvc, env)
				if err == nil && active && spec != nil {
					if len(livePairs) > 0 || hasIngressActive {
						oc.Services = append(oc.Services, &agentpb.OtelServicePolicy{
							ServiceId:          svc.ID,
							EnvironmentId:      env.ID,
							ServiceName:        spec.ServiceName,
							TracesSamplerRatio: spec.TracesSamplerRatio,
							SlowThresholdMs:    spec.SlowThresholdMs,
							StoreNormalRatio:   spec.StoreNormalRatio,
							Signals:            spec.Signals,
							Enabled:            true,
						})
						emitted[k] = true
						anyActive = true
					} else if hasIngressDisabled {
						oc.Services = append(oc.Services, &agentpb.OtelServicePolicy{
							ServiceId:     svc.ID,
							EnvironmentId: env.ID,
							Enabled:       false,
						})
						emitted[k] = true
					}
					continue
				}
				if hasLive || hasIngressActive || hasIngressDisabled {
					oc.Services = append(oc.Services, &agentpb.OtelServicePolicy{
						ServiceId:     svc.ID,
						EnvironmentId: env.ID,
						Enabled:       false,
					})
					emitted[k] = true
				}
			}
		}
	}

	// Emit explicit disabled policies for any running instance or ingress domain whose
	// service/environment row was already removed, so berth-otel rejects stale tokens.
	for k := range livePairs {
		if !emitted[k] {
			oc.Services = append(oc.Services, &agentpb.OtelServicePolicy{
				ServiceId:     k.serviceID,
				EnvironmentId: k.envID,
				Enabled:       false,
			})
			emitted[k] = true
		}
	}
	if isIngress {
		for k := range ingressDisabled {
			if !emitted[k] {
				oc.Services = append(oc.Services, &agentpb.OtelServicePolicy{
					ServiceId:     k.serviceID,
					EnvironmentId: k.envID,
					Enabled:       false,
				})
				emitted[k] = true
			}
		}
	}
	slices.SortFunc(oc.Services, func(a, b *agentpb.OtelServicePolicy) int {
		if c := strings.Compare(a.ServiceId, b.ServiceId); c != 0 {
			return c
		}
		return strings.Compare(a.EnvironmentId, b.EnvironmentId)
	})

	// Only push decrypted destination secrets to nodes that have at least one active
	// OTel policy for this org.
	if anyActive {
		dests, err := os.OTelDestinations(ctx)
		if err != nil {
			return nil, err
		}
		for _, d := range dests {
			if !d.Enabled {
				continue
			}
			endpoint := d.Endpoint
			if d.TargetType == core.OTelTargetService {
				addr, err := m.resolveServiceBackend(ctx, orgID, d.TargetServiceID, d.TargetPort, forNodeID)
				if err != nil || addr == "" {
					continue // target service has no reachable live backend for this node yet
				}
				endpoint = addr
			}
			hdrs, err := m.openHeaders(ctx, orgID, d.ID)
			if err != nil {
				m.cfg.Log.Warn("otel sync: open destination headers failed", "org", orgID, "dest", d.ID, "err", err)
				continue
			}
			oc.Destinations = append(oc.Destinations, &agentpb.OtelDestConfig{
				Id:              d.ID,
				TargetType:      d.TargetType,
				Protocol:        d.Protocol,
				Endpoint:        endpoint,
				Headers:         hdrs,
				Signals:         d.Signals,
				ProjectIds:      d.ProjectIDs,
				IncludePreviews: d.IncludePreviews,
				Enabled:         d.Enabled,
			})
		}
	}

	return oc, nil
}

func isLoopbackAddr(addr string) bool {
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		u := ip.Unmap()
		return u.IsLoopback() || u.IsUnspecified()
	}
	return false
}

// resolveServiceBackend finds a panel-verified backend host:port for a same-org target service.
// It resolves ONLY the service's primary port (BackendAddr) or an explicitly published extra port
// (ExtraBackends[port]), never arbitrary ports on the host. When forNodeID is non-empty, loopback
// addresses are only returned for instances running on that same node.
func (m *Manager) resolveServiceBackend(ctx context.Context, orgID, serviceID string, port int, forNodeID string) (string, error) {
	if m.cfg.BackendResolver != nil {
		return m.cfg.BackendResolver.ResolveOTelBackend(ctx, orgID, serviceID, port)
	}
	if port < 1 || port > 65535 {
		return "", core.ErrNotFound
	}
	os := m.cfg.Store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return "", err
	}
	if svc.Deleting || svc.Platform != "" {
		return "", core.ErrNotFound
	}
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return "", err
	}
	var prodEnvID string
	for _, e := range envs {
		if e.Kind == core.EnvProduction && !e.CapabilityScope {
			prodEnvID = e.ID
			break
		}
	}
	if prodEnvID == "" {
		return "", core.ErrNotFound
	}
	insts, err := os.ServiceInstances(ctx, serviceID, prodEnvID)
	if err != nil {
		return "", err
	}
	for _, inst := range insts {
		if inst.State != core.InstanceHealthy {
			continue
		}
		var addr string
		if svc.Port > 0 && port == svc.Port && inst.BackendAddr != "" {
			addr = inst.BackendAddr
		} else if a, ok := inst.ExtraBackends[port]; ok && a != "" {
			addr = a
		}
		if addr == "" {
			continue
		}
		if isLoopbackAddr(addr) && forNodeID != "" && forNodeID != inst.NodeID {
			continue
		}
		return addr, nil
	}
	return "", core.ErrNotFound
}

type warmPruner interface {
	PruneOrgWithWarm(ctx context.Context, orgID, orgSlug string, retentionDays, warmRetentionDays int, maxBytes int64, now time.Time) (int64, error)
}

func (m *Manager) pruneOrgStore(ctx context.Context, orgID, orgSlug string, p core.OTelPlatform, maxBytes int64, now time.Time) (int64, error) {
	if wp, ok := m.cfg.Telemetry.(warmPruner); ok {
		return wp.PruneOrgWithWarm(ctx, orgID, orgSlug, p.RetentionDays, p.WarmRetentionDays, maxBytes, now)
	}
	return m.cfg.Telemetry.PruneOrg(ctx, orgID, orgSlug, p.RetentionDays, maxBytes, now)
}

// PruneAllOrgs sweeps every org's isolated traces.db/metrics.db/stats-*.db under the configured
// retention_days, warm_retention_days and max_storage_mb_per_org limits.
func (m *Manager) PruneAllOrgs(ctx context.Context) {
	if m.cfg.Telemetry == nil || m.cfg.Store == nil {
		return
	}
	p, err := m.Settings(ctx)
	if err != nil {
		return
	}
	orgs, err := m.cfg.Store.System().ListOrgs(ctx)
	if err != nil {
		return
	}
	maxBytes := int64(p.MaxStorageMBPerOrg) << 20
	now := m.now()
	for _, o := range orgs {
		if ctx.Err() != nil {
			return
		}
		if !validOrgSlug(o.Slug) {
			continue
		}
		if _, err := m.pruneOrgStore(ctx, o.ID, o.Slug, p, maxBytes, now); err != nil {
			m.cfg.Log.Warn("otel prune org failed", "org", o.ID, "err", err)
		}
	}
}

func (m *Manager) pruneOneOrg(ctx context.Context, orgID, orgSlug string) {
	if m.cfg.Telemetry == nil || !validOrgSlug(orgSlug) {
		return
	}
	p, err := m.Settings(ctx)
	if err != nil {
		p = core.DefaultOTelPlatform()
	}
	maxBytes := int64(p.MaxStorageMBPerOrg) << 20
	if _, err := m.pruneOrgStore(ctx, orgID, orgSlug, p, maxBytes, m.now()); err != nil {
		m.cfg.Log.Warn("otel async prune failed", "org", orgID, "err", err)
	}
}

// RefreshDynamicSampling runs the low-frequency moejs otel_sampling hook for services that
// configure SamplingScript. Failures or timeouts fall back cleanly to static service config.
func (m *Manager) RefreshDynamicSampling(ctx context.Context) {
	if m.cfg.Moe == nil || m.cfg.Store == nil {
		return
	}
	p, err := m.Settings(ctx)
	if err != nil || !p.Enabled {
		return
	}
	orgs, err := m.cfg.Store.System().ListOrgs(ctx)
	if err != nil {
		return
	}
	runner := moehooks.Runner{Execute: m.cfg.Moe.Execute}
	now := m.now()
	changed := false

	for _, org := range orgs {
		if ctx.Err() != nil {
			return
		}
		os := m.cfg.Store.Org(org.ID)
		projects, err := os.Projects(ctx)
		if err != nil {
			continue
		}
		for _, prj := range projects {
			if prj.Deleting {
				continue
			}
			svcs, err := os.Services(ctx, prj.ID)
			if err != nil {
				continue
			}
			envs, err := os.Environments(ctx, prj.ID)
			if err != nil {
				continue
			}
			for i := range svcs {
				svc := &svcs[i]
				if svc.Deleting || svc.Platform != "" {
					continue
				}
				scriptID := ""
				if svc.OTel != nil {
					scriptID = strings.TrimSpace(svc.OTel.SamplingScript)
				}
				if scriptID == "" {
					for j := range envs {
						if m.clearDynamicOverride(svc.ID + ":" + envs[j].ID) {
							changed = true
						}
					}
					continue
				}
				ver, err := os.ScriptVersion(ctx, scriptID)
				if err != nil || ver == nil || ver.ProjectID != svc.ProjectID || ver.Kind != "otel_sampling" {
					for j := range envs {
						if m.clearDynamicOverride(svc.ID + ":" + envs[j].ID) {
							changed = true
						}
					}
					continue
				}
				for j := range envs {
					env := &envs[j]
					if env.Status == core.EnvDeleted || env.CapabilityScope {
						continue
					}
					key := svc.ID + ":" + env.ID
					var rpm, errRate, p95MS float64
					if m.cfg.Telemetry != nil && validOrgSlug(org.Slug) {
						if red, err := m.cfg.Telemetry.QueryRED(ctx, org.ID, org.Slug, svc.ID, env.ID, now.Add(-5*time.Minute), now); err == nil && red != nil {
							rpm = float64(red.TotalRequests) / 5.0
							errRate = red.ErrorRate
							p95MS = red.P95MS
						}
					}
					var depAgeSec int64 = -1
					if liveDep, err := os.LiveDeployment(ctx, svc.ID, env.ID); err == nil && liveDep != nil && !liveDep.CreatedAt.IsZero() {
						depAgeSec = max(int64(now.Sub(liveDep.CreatedAt).Seconds()), 0)
					}
					curRatio := svc.OTel.EffectiveTracesSamplerRatio(env.Kind)
					if ov, ok := m.getDynamicOverride(key, now); ok && ov.tracesSamplerRatio != nil {
						curRatio = *ov.tracesSamplerRatio
					}
					in := moehooks.OTelSamplingInput{
						ServiceID:              svc.ID,
						EnvironmentKind:        string(env.Kind),
						RecentDeploymentAgeSec: depAgeSec,
						RPM:                    rpm,
						ErrorRate:              errRate,
						P95MS:                  p95MS,
						CurrentRatio:           curRatio,
					}
					res, err := runner.OTelSampling(ctx, ver.Source, in)
					if err != nil {
						// Fallback to static service configuration on hook failure/timeout.
						if m.clearDynamicOverride(key) {
							changed = true
						}
						continue
					}
					ov := dynamicOverride{
						tracesSamplerRatio: res.TracesSamplerRatio,
						slowThresholdMS:    res.SlowThresholdMS,
						storeNormalRatio:   res.StoreNormalRatio,
						expiresAt:          now.Add(dynamicSampleTTL),
					}
					if m.setDynamicOverride(key, ov) {
						changed = true
					}
				}
			}
		}
	}
	if changed {
		m.NotifyConfigChanged()
	}
}

func (m *Manager) getDynamicOverride(key string, now time.Time) (dynamicOverride, bool) {
	m.dynMu.RLock()
	ov, ok := m.dynPolicy[key]
	m.dynMu.RUnlock()
	if !ok || now.After(ov.expiresAt) {
		return dynamicOverride{}, false
	}
	return ov, true
}

func (m *Manager) setDynamicOverride(key string, next dynamicOverride) bool {
	m.dynMu.Lock()
	defer m.dynMu.Unlock()
	prev, had := m.dynPolicy[key]
	m.dynPolicy[key] = next
	if !had {
		return true
	}
	return !sameFloatPtr(prev.tracesSamplerRatio, next.tracesSamplerRatio) ||
		!sameIntPtr(prev.slowThresholdMS, next.slowThresholdMS) ||
		!sameFloatPtr(prev.storeNormalRatio, next.storeNormalRatio)
}

func (m *Manager) clearDynamicOverride(key string) bool {
	m.dynMu.Lock()
	defer m.dynMu.Unlock()
	_, had := m.dynPolicy[key]
	delete(m.dynPolicy, key)
	return had
}

func sameFloatPtr(a, b *float64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func sameIntPtr(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// ClassifyErrorGroup resolves scriptVersionID as an org/project-scoped otel_error_group
// ScriptVersion and invokes the low-frequency moejs hook with a bounded cache and a
// per-service rate limit of 10 calls/minute.
func (m *Manager) ClassifyErrorGroup(ctx context.Context, orgID, serviceID, scriptVersionID string, in moehooks.OTelErrorGroupInput) (moehooks.OTelErrorGroupResult, bool) {
	if m.cfg.Moe == nil || m.cfg.Store == nil {
		return moehooks.OTelErrorGroupResult{}, false
	}
	scriptVersionID = strings.TrimSpace(scriptVersionID)
	if scriptVersionID == "" {
		return moehooks.OTelErrorGroupResult{}, false
	}
	os := m.cfg.Store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil || svc == nil || svc.Deleting || svc.Platform != "" {
		return moehooks.OTelErrorGroupResult{}, false
	}
	ver, err := os.ScriptVersion(ctx, scriptVersionID)
	if err != nil || ver == nil || ver.ProjectID != svc.ProjectID || ver.Kind != "otel_error_group" {
		return moehooks.OTelErrorGroupResult{}, false
	}
	res, ok, _ := m.classifyErrorGroupWithVersion(ctx, serviceID, ver, in, true)
	return res, ok
}

func (m *Manager) classifyErrorGroupWithVersion(ctx context.Context, serviceID string, ver *core.ScriptVersion, in moehooks.OTelErrorGroupInput, allowExec bool) (moehooks.OTelErrorGroupResult, bool, bool) {
	if m.cfg.Moe == nil || ver == nil || strings.TrimSpace(ver.Source) == "" {
		return moehooks.OTelErrorGroupResult{}, false, false
	}
	now := m.now()
	cacheKey := serviceID + "|" + ver.ID + "|" + ver.SHA256 + "|" + in.Operation + "|" + strconv.Itoa(in.HTTPStatus) + "|" + in.ErrorType + "|" + in.ErrorMessagePrefix

	m.errGroupMu.Lock()
	if entry, ok := m.errGroupCache[cacheKey]; ok && now.Before(entry.expiresAt) {
		m.errGroupMu.Unlock()
		return entry.result, true, false
	}
	if !allowExec {
		m.errGroupMu.Unlock()
		return moehooks.OTelErrorGroupResult{}, false, false
	}
	win := m.errGroupRate[serviceID]
	if win.windowStart.IsZero() || now.Sub(win.windowStart) >= time.Minute {
		win = svcRateWindow{windowStart: now, count: 0}
	}
	if win.count >= maxErrorGroupPerMin {
		m.errGroupMu.Unlock()
		return moehooks.OTelErrorGroupResult{}, false, false
	}
	win.count++
	m.errGroupRate[serviceID] = win
	m.errGroupMu.Unlock()

	res, err := (moehooks.Runner{Execute: m.cfg.Moe.Execute}).OTelErrorGroup(ctx, ver.Source, in)
	if err != nil {
		return moehooks.OTelErrorGroupResult{}, false, true
	}

	m.errGroupMu.Lock()
	if len(m.errGroupCache) >= maxErrorGroupCacheSize {
		for k, v := range m.errGroupCache {
			if now.After(v.expiresAt) || len(m.errGroupCache) >= maxErrorGroupCacheSize {
				delete(m.errGroupCache, k)
				if len(m.errGroupCache) < maxErrorGroupCacheSize {
					break
				}
			}
		}
	}
	m.errGroupCache[cacheKey] = errorGroupEntry{result: res, expiresAt: now.Add(15 * time.Minute)}
	m.errGroupMu.Unlock()
	return res, true, true
}
