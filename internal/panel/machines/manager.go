// Package machines implements Berth's unified cloud VM lifecycle engine:
// Intent-First provisioning, pluggable CloudProvider execution, Pool + Lease
// allocation across multiple workloads (builders, workers, GitHub runners, sandboxes),
// single-use HTTPS bootstrap secret exchange, billing-boundary-aware idle reclamation,
// orphan VM reconciliation, and cost-guard kill switches.
package machines

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	credSealPurpose   = "cloud-provider"
	killSwitchKey     = "cloud_compute.kill_switch"
	panelIDSettingKey = "cloud_compute.panel_id"

	defaultBootstrapTTL     = 10 * time.Minute
	defaultBootTimeout      = 10 * time.Minute
	defaultIdleTTL          = 5 * time.Minute
	defaultMaxLifetime      = 6 * time.Hour
	hourlyReclaimBuffer              = 5 * time.Minute
	hourlyReuseMinRemaining          = 10 * time.Minute
	orphanCreationGrace              = 2 * time.Minute
	consecutiveFailureAlertThreshold = 3
	maxWarmProvisionPerSweep         = 2
	providerCatalogCacheTTL          = 15 * time.Minute
	maxProviderTypesCacheEntries     = 256
)

var (
	ErrKillSwitchActive   = errors.New("machines: cloud provisioning is paused by kill switch")
	ErrNoEligiblePool     = errors.New("machines: no enabled machine pool with available capacity")
	ErrPoolAtCapacity     = errors.New("machines: machine pool reached max_instances")
	ErrProviderAtCapacity = errors.New("machines: cloud provider reached instance or hourly creation limit")
)

// SecretBox seals and opens platform-level cloud provider credentials (internal/panel/secrets.Box).
type SecretBox interface {
	SealSystemSecret(purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenSystemSecret(purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

// NodeControl integrates with internal/panel/agentsrv for cluster join tokens and node removal.
type NodeControl interface {
	CreateMachineJoinToken(ctx context.Context, spec core.JoinToken) (plainToken string, err error)
	RemoveNode(ctx context.Context, nodeID string) error
}

// NodeDrainer integrates with deploy.Orchestrator to drain stateless workloads before teardown.
type NodeDrainer interface {
	DrainNodeForMachine(ctx context.Context, nodeID string) error
}

// PanelEndpoints provides the panel HTTPS URL, gRPC dial address, and CA SHA-256 fingerprint.
type PanelEndpoints interface {
	PanelURL() string
	GRPCAddr() string
	CAFingerprint() string
}

// StandaloneBootstrapHook is optionally wired by internal/panel/ghrunner so standalone runner
// VMs can receive their initial JIT config and cache settings during one-time bootstrap exchange.
type StandaloneBootstrapHook func(ctx context.Context, m *core.MachineInstance) (*StandaloneJobPayload, error)

// AlertFunc receives operational cloud-compute alerts (consecutive provision failures,
// orphaned VM deletions, emergency kill-switch terminations) without ever containing secrets.
type AlertFunc func(ctx context.Context, kind, message string, meta map[string]any)

// Config configures a Manager.
type Config struct {
	Store       store.Store
	Secrets     SecretBox
	Registry    *cloudprov.Registry
	Nodes       NodeControl
	Drainer     NodeDrainer
	Panel       PanelEndpoints
	HTTPClient  *http.Client
	Log         *slog.Logger
	Now         func() time.Time
	ReconcileIn time.Duration
	PanelID     string // optional override; persisted in system_settings if empty
	OnAlert     AlertFunc
}

// Manager coordinates cloud providers, machine pools, instances, leases, and reconciliation.
type Manager struct {
	st          store.Store
	secrets     SecretBox
	reg         *cloudprov.Registry
	nodes       NodeControl
	drainer     NodeDrainer
	panel       PanelEndpoints
	httpClient  *http.Client
	log         *slog.Logger
	nowFn       func() time.Time
	reconcileIn time.Duration
	onAlert     AlertFunc

	mu                  sync.Mutex
	allocMu             sync.Mutex
	panelIDMu           sync.Mutex
	panelID             string
	standaloneBootstrap StandaloneBootstrapHook
	failStreak          map[string]int

	cacheMu      sync.RWMutex
	driverCache  map[string]cachedDriver
	regionsCache map[string]cachedRegions
	typesCache   map[string]cachedInstanceTypes
}

type cachedDriver struct {
	fingerprint string
	drv         cloudprov.Provider
}

type cachedRegions struct {
	fingerprint string
	expiresAt   time.Time
	items       []cloudprov.RegionOption
}

type cachedInstanceTypes struct {
	fingerprint string
	expiresAt   time.Time
	items       []cloudprov.InstanceTypeOption
}

// New constructs a Manager.
func New(cfg Config) (*Manager, error) {
	if cfg.Store == nil {
		return nil, errors.New("machines: store is required")
	}
	if cfg.Secrets == nil {
		return nil, errors.New("machines: secrets box is required")
	}
	if cfg.Registry == nil {
		return nil, errors.New("machines: cloudprov registry is required")
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	recIn := cfg.ReconcileIn
	if recIn <= 0 {
		recIn = 90 * time.Second
	}
	return &Manager{
		st:          cfg.Store,
		secrets:     cfg.Secrets,
		reg:         cfg.Registry,
		nodes:       cfg.Nodes,
		drainer:     cfg.Drainer,
		panel:       cfg.Panel,
		httpClient:  cfg.HTTPClient,
		log:         log,
		nowFn:       nowFn,
		reconcileIn: recIn,
		onAlert:      cfg.OnAlert,
		panelID:      cfg.PanelID,
		failStreak:   map[string]int{},
		driverCache:  map[string]cachedDriver{},
		regionsCache: map[string]cachedRegions{},
		typesCache:   map[string]cachedInstanceTypes{},
	}, nil
}

func (m *Manager) emitAlert(ctx context.Context, kind, message string, meta map[string]any) {
	if m.onAlert == nil {
		return
	}
	m.onAlert(ctx, kind, message, meta)
}

func (m *Manager) recordProvisionResult(ctx context.Context, prov *core.CloudProvider, pool *core.MachinePool, err error) {
	m.mu.Lock()
	if err == nil {
		delete(m.failStreak, prov.ID)
		m.mu.Unlock()
		return
	}
	m.failStreak[prov.ID]++
	streak := m.failStreak[prov.ID]
	m.mu.Unlock()

	if streak >= consecutiveFailureAlertThreshold && streak%consecutiveFailureAlertThreshold == 0 {
		msg := fmt.Sprintf("Cloud provider %s (%s) failed to provision %d times in a row for pool %s: %s",
			prov.Name, prov.Kind, streak, pool.Name, safeErrString(err))
		m.emitAlert(ctx, "cloud.provision_failed", msg, map[string]any{
			"provider_id":   prov.ID,
			"provider_kind": prov.Kind,
			"pool_id":       pool.ID,
			"streak":        streak,
		})
	}
}

// SetStandaloneBootstrapHook attaches a hook invoked when a standalone_runner VM exchanges its bootstrap token.
func (m *Manager) SetStandaloneBootstrapHook(h StandaloneBootstrapHook) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.standaloneBootstrap = h
}

func (m *Manager) now() time.Time { return m.nowFn().UTC() }

// PanelID returns a stable lowercase identifier for this Berth panel used to tag cloud VMs.
func (m *Manager) PanelID(ctx context.Context) (string, error) {
	m.panelIDMu.Lock()
	defer m.panelIDMu.Unlock()
	if m.panelID != "" {
		return m.panelID, nil
	}

	raw, err := m.st.System().SystemSetting(ctx, panelIDSettingKey)
	if err == nil && len(raw) > 0 {
		var id string
		if json.Unmarshal(raw, &id) == nil && id != "" {
			m.panelID = id
			return id, nil
		}
	}
	id := "pnl-" + ids.Random(10)
	encoded, _ := json.Marshal(id)
	if err := m.st.System().PutSystemSetting(ctx, panelIDSettingKey, encoded); err != nil {
		return "", err
	}
	m.panelID = id
	return id, nil
}

// ---------- Cloud Provider Management ----------

// CreateProviderInput holds user-supplied cloud account fields (Credentials is sealed immediately).
type CreateProviderInput struct {
	Name              string
	Kind              core.CloudProviderKind
	ConfigJSON        string
	Credentials       []byte
	MaxInstances      int
	MaxCreatesPerHour int
	Enabled           bool
}

func (m *Manager) CreateProvider(ctx context.Context, in CreateProviderInput) (*core.CloudProvider, error) {
	if strings.TrimSpace(in.Name) == "" {
		return nil, fmt.Errorf("provider name is required: %w", core.ErrInvalid)
	}
	if !m.reg.Has(string(in.Kind)) {
		return nil, fmt.Errorf("unsupported cloud provider %q: %w", in.Kind, core.ErrInvalid)
	}
	if len(in.Credentials) == 0 {
		return nil, fmt.Errorf("credentials are required: %w", core.ErrInvalid)
	}
	if in.ConfigJSON == "" {
		in.ConfigJSON = "{}"
	}
	// Verify driver parses config + credentials before persisting.
	if _, err := m.reg.Build(in.Kind, in.ConfigJSON, in.Credentials, m.httpClient); err != nil {
		return nil, fmt.Errorf("invalid provider configuration: %w: %w", err, core.ErrInvalid)
	}
	id := ids.New(ids.CloudProvider)
	ct, nonce, err := m.secrets.SealSystemSecret(credSealPurpose, id, in.Credentials)
	if err != nil {
		return nil, err
	}
	if in.MaxInstances <= 0 {
		in.MaxInstances = 10
	}
	if in.MaxCreatesPerHour <= 0 {
		in.MaxCreatesPerHour = 30
	}
	t := m.now()
	p := &core.CloudProvider{
		ID:                    id,
		Name:                  strings.TrimSpace(in.Name),
		Kind:                  in.Kind,
		ConfigJSON:            in.ConfigJSON,
		CredentialsCiphertext: ct,
		CredentialsNonce:      nonce,
		CredentialsLast4:      cloudprov.Last4(in.Credentials),
		MaxInstances:          in.MaxInstances,
		MaxCreatesPerHour:     in.MaxCreatesPerHour,
		Enabled:               in.Enabled,
		CreatedAt:             t,
		UpdatedAt:             t,
	}
	if err := m.st.System().CreateCloudProvider(ctx, p); err != nil {
		return nil, err
	}
	return p, nil
}

// UpdateProviderInput updates an existing cloud provider (empty Credentials preserves existing).
type UpdateProviderInput struct {
	Name              *string
	ConfigJSON        *string
	Credentials       []byte
	MaxInstances      *int
	MaxCreatesPerHour *int
	Enabled           *bool
}

func (m *Manager) UpdateProvider(ctx context.Context, id string, in UpdateProviderInput) (*core.CloudProvider, error) {
	p, err := m.st.System().CloudProvider(ctx, id)
	if err != nil {
		return nil, err
	}
	if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
		p.Name = strings.TrimSpace(*in.Name)
	}
	if in.ConfigJSON != nil {
		p.ConfigJSON = *in.ConfigJSON
	}
	if in.MaxInstances != nil && *in.MaxInstances > 0 {
		p.MaxInstances = *in.MaxInstances
	}
	if in.MaxCreatesPerHour != nil && *in.MaxCreatesPerHour > 0 {
		p.MaxCreatesPerHour = *in.MaxCreatesPerHour
	}
	if in.Enabled != nil {
		p.Enabled = *in.Enabled
	}
	if len(in.Credentials) > 0 {
		if _, err := m.reg.Build(p.Kind, p.ConfigJSON, in.Credentials, m.httpClient); err != nil {
			return nil, fmt.Errorf("invalid credentials: %w: %w", err, core.ErrInvalid)
		}
		ct, nonce, err := m.secrets.SealSystemSecret(credSealPurpose, p.ID, in.Credentials)
		if err != nil {
			return nil, err
		}
		p.CredentialsCiphertext = ct
		p.CredentialsNonce = nonce
		p.CredentialsLast4 = cloudprov.Last4(in.Credentials)
	} else if in.ConfigJSON != nil {
		// Validate updated config_json against the driver even when credentials are unchanged.
		if _, err := m.buildDriverFresh(p); err != nil {
			return nil, fmt.Errorf("invalid provider configuration: %w: %w", err, core.ErrInvalid)
		}
	}
	p.UpdatedAt = m.now()
	if err := m.st.System().UpdateCloudProvider(ctx, p); err != nil {
		return nil, err
	}
	m.invalidateProviderCaches(p.ID)
	return p, nil
}

func (m *Manager) DeleteProvider(ctx context.Context, id string) error {
	active, err := m.st.System().CountActiveMachinesByProvider(ctx, id)
	if err != nil {
		return err
	}
	if active > 0 {
		return fmt.Errorf("provider still has %d active machines: %w", active, core.ErrConflict)
	}
	pools, err := m.st.System().ListMachinePools(ctx)
	if err != nil {
		return err
	}
	for _, pool := range pools {
		if pool.ProviderID == id {
			return fmt.Errorf("provider still has machine pool %s; delete pools first: %w", pool.Name, core.ErrConflict)
		}
	}
	if err := m.st.System().DeleteCloudProvider(ctx, id); err != nil {
		return err
	}
	m.invalidateProviderCaches(id)
	return nil
}

func providerCacheFingerprint(p *core.CloudProvider) string {
	h := sha256.New()
	_, _ = h.Write([]byte(p.ID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(p.Kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(p.ConfigJSON))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(p.CredentialsNonce)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(p.CredentialsCiphertext)
	return hex.EncodeToString(h.Sum(nil))
}

func (m *Manager) invalidateProviderCaches(id string) {
	m.cacheMu.Lock()
	delete(m.driverCache, id)
	delete(m.regionsCache, id)
	prefix := id + "\x00"
	for k := range m.typesCache {
		if strings.HasPrefix(k, prefix) {
			delete(m.typesCache, k)
		}
	}
	m.cacheMu.Unlock()
}

func (m *Manager) buildDriverFresh(p *core.CloudProvider) (cloudprov.Provider, error) {
	creds, err := m.secrets.OpenSystemSecret(credSealPurpose, p.ID, p.CredentialsCiphertext, p.CredentialsNonce)
	if err != nil {
		return nil, err
	}
	return m.reg.Build(p.Kind, p.ConfigJSON, creds, m.httpClient)
}

func (m *Manager) buildDriver(p *core.CloudProvider) (cloudprov.Provider, error) {
	fp := providerCacheFingerprint(p)
	m.cacheMu.RLock()
	if entry, ok := m.driverCache[p.ID]; ok && entry.fingerprint == fp {
		m.cacheMu.RUnlock()
		return entry.drv, nil
	}
	m.cacheMu.RUnlock()

	drv, err := m.buildDriverFresh(p)
	if err != nil {
		return nil, err
	}
	m.cacheMu.Lock()
	if cur, ok := m.driverCache[p.ID]; ok && cur.fingerprint == fp {
		m.cacheMu.Unlock()
		return cur.drv, nil
	}
	m.driverCache[p.ID] = cachedDriver{fingerprint: fp, drv: drv}
	m.cacheMu.Unlock()
	return drv, nil
}

// ValidateProvider tests credentials against the remote cloud API and records the result.
func (m *Manager) ValidateProvider(ctx context.Context, id string) error {
	p, err := m.st.System().CloudProvider(ctx, id)
	if err != nil {
		return err
	}
	drv, err := m.buildDriver(p)
	if err != nil {
		_ = m.st.System().UpdateCloudProviderValidation(ctx, id, m.now(), "credential decryption failed")
		return err
	}
	err = drv.Validate(ctx)
	errMsg := ""
	if err != nil {
		errMsg = safeErrString(err)
	}
	_ = m.st.System().UpdateCloudProviderValidation(ctx, id, m.now(), errMsg)
	return err
}

func (m *Manager) ListProviderRegions(ctx context.Context, id string) ([]cloudprov.RegionOption, error) {
	p, err := m.st.System().CloudProvider(ctx, id)
	if err != nil {
		return nil, err
	}
	fp := providerCacheFingerprint(p)
	now := m.now()
	m.cacheMu.RLock()
	if entry, ok := m.regionsCache[id]; ok && entry.fingerprint == fp && now.Before(entry.expiresAt) {
		out := append([]cloudprov.RegionOption(nil), entry.items...)
		m.cacheMu.RUnlock()
		return out, nil
	}
	m.cacheMu.RUnlock()

	drv, err := m.buildDriver(p)
	if err != nil {
		return nil, err
	}
	items, err := drv.ListRegions(ctx)
	if err != nil {
		return nil, err
	}
	cached := append([]cloudprov.RegionOption(nil), items...)
	m.cacheMu.Lock()
	m.regionsCache[id] = cachedRegions{fingerprint: fp, expiresAt: now.Add(providerCatalogCacheTTL), items: cached}
	m.cacheMu.Unlock()
	return items, nil
}

func (m *Manager) ListProviderInstanceTypes(ctx context.Context, id, region string) ([]cloudprov.InstanceTypeOption, error) {
	p, err := m.st.System().CloudProvider(ctx, id)
	if err != nil {
		return nil, err
	}
	fp := providerCacheFingerprint(p)
	now := m.now()
	cacheKey := id + "\x00" + region
	m.cacheMu.RLock()
	if entry, ok := m.typesCache[cacheKey]; ok && entry.fingerprint == fp && now.Before(entry.expiresAt) {
		out := append([]cloudprov.InstanceTypeOption(nil), entry.items...)
		m.cacheMu.RUnlock()
		return out, nil
	}
	m.cacheMu.RUnlock()

	drv, err := m.buildDriver(p)
	if err != nil {
		return nil, err
	}
	items, err := drv.ListInstanceTypes(ctx, region)
	if err != nil {
		return nil, err
	}
	cached := append([]cloudprov.InstanceTypeOption(nil), items...)
	m.cacheMu.Lock()
	if len(m.typesCache) >= maxProviderTypesCacheEntries {
		for k, v := range m.typesCache {
			if !now.Before(v.expiresAt) {
				delete(m.typesCache, k)
			}
		}
		if len(m.typesCache) >= maxProviderTypesCacheEntries {
			clear(m.typesCache)
		}
	}
	m.typesCache[cacheKey] = cachedInstanceTypes{fingerprint: fp, expiresAt: now.Add(providerCatalogCacheTTL), items: cached}
	m.cacheMu.Unlock()
	return items, nil
}

// ---------- Machine Pool Management ----------

func (m *Manager) CreatePool(ctx context.Context, p *core.MachinePool) error {
	if err := m.validatePool(ctx, p); err != nil {
		return err
	}
	t := m.now()
	p.CreatedAt = t
	p.UpdatedAt = t
	return m.st.System().CreateMachinePool(ctx, p)
}

func (m *Manager) UpdatePool(ctx context.Context, p *core.MachinePool) error {
	if err := m.validatePool(ctx, p); err != nil {
		return err
	}
	p.UpdatedAt = m.now()
	return m.st.System().UpdateMachinePool(ctx, p)
}

func (m *Manager) DeletePool(ctx context.Context, id string) error {
	active, err := m.st.System().CountActiveMachinesByPool(ctx, id)
	if err != nil {
		return err
	}
	if active > 0 {
		return fmt.Errorf("machine pool still has %d active machines: %w", active, core.ErrConflict)
	}
	return m.st.System().DeleteMachinePool(ctx, id)
}

func (m *Manager) validatePool(ctx context.Context, p *core.MachinePool) error {
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("pool name is required: %w", core.ErrInvalid)
	}
	if p.ProviderID == "" {
		return fmt.Errorf("provider_id is required: %w", core.ErrInvalid)
	}
	prov, err := m.st.System().CloudProvider(ctx, p.ProviderID)
	if err != nil {
		return err
	}
	if p.BootstrapMode != core.BootstrapBerthNode && p.BootstrapMode != core.BootstrapStandaloneRunner {
		return fmt.Errorf("invalid bootstrap_mode %q: %w", p.BootstrapMode, core.ErrInvalid)
	}
	if p.BootstrapMode == core.BootstrapStandaloneRunner {
		p.Roles.Runner = true
	}
	if p.InstanceType == "" {
		return fmt.Errorf("instance_type is required: %w", core.ErrInvalid)
	}
	if p.Arch == "" {
		p.Arch = "amd64"
	}
	if p.Arch != "amd64" && p.Arch != "arm64" {
		return fmt.Errorf("arch must be amd64 or arm64: %w", core.ErrInvalid)
	}
	if p.BillingUnit == "" {
		if drv, err := m.buildDriver(prov); err == nil {
			p.BillingUnit = drv.Capabilities().BillingUnit
		}
		if p.BillingUnit == "" {
			p.BillingUnit = core.BillingSecond
		}
	}
	if p.BillingUnit != core.BillingSecond && p.BillingUnit != core.BillingHour {
		return fmt.Errorf("invalid billing_unit %q: %w", p.BillingUnit, core.ErrInvalid)
	}
	if p.ReusePolicy == "" {
		p.ReusePolicy = core.ReuseEphemeralVM
	}
	if p.ReusePolicy != core.ReuseEphemeralVM && p.ReusePolicy != core.ReuseSameOrgHourly {
		return fmt.Errorf("invalid reuse_policy %q: %w", p.ReusePolicy, core.ErrInvalid)
	}
	if p.MinInstances < 0 || p.MaxInstances < 0 {
		return fmt.Errorf("min_instances and max_instances must be non-negative: %w", core.ErrInvalid)
	}
	if p.MaxInstances == 0 {
		p.MaxInstances = 5
	}
	if p.MinInstances > p.MaxInstances {
		return fmt.Errorf("min_instances must be between 0 and max_instances: %w", core.ErrInvalid)
	}
	if p.MinInstances > 0 && p.BootstrapMode == core.BootstrapStandaloneRunner {
		return fmt.Errorf("min_instances is only supported for berth_node pools, not standalone_runner pools: %w", core.ErrInvalid)
	}
	if p.IdleTTLSeconds <= 0 {
		p.IdleTTLSeconds = int(defaultIdleTTL.Seconds())
	}
	if p.MaxLifetimeSeconds <= 0 {
		p.MaxLifetimeSeconds = int(defaultMaxLifetime.Seconds())
	}
	if p.BootTimeoutSeconds <= 0 {
		p.BootTimeoutSeconds = int(defaultBootTimeout.Seconds())
	}
	if p.CostTier <= 0 {
		p.CostTier = 10 // elastic cloud pools default above static free nodes (0)
	}
	return nil
}

// ---------- Kill Switch ----------

func (m *Manager) KillSwitch(ctx context.Context) (core.CloudKillSwitch, error) {
	raw, err := m.st.System().SystemSetting(ctx, killSwitchKey)
	if errors.Is(err, core.ErrNotFound) {
		return core.CloudKillSwitch{}, nil
	}
	if err != nil {
		return core.CloudKillSwitch{}, err
	}
	var ks core.CloudKillSwitch
	if err := json.Unmarshal(raw, &ks); err != nil {
		return core.CloudKillSwitch{}, err
	}
	return ks, nil
}

func (m *Manager) SetKillSwitch(ctx context.Context, paused bool, reason, actorID string, terminateAll bool) (core.CloudKillSwitch, int, error) {
	ks := core.CloudKillSwitch{
		Paused:    paused,
		Reason:    strings.TrimSpace(reason),
		UpdatedBy: actorID,
		UpdatedAt: m.now(),
	}
	raw, err := json.Marshal(ks)
	if err != nil {
		return ks, 0, err
	}
	if err := m.st.System().PutSystemSetting(ctx, killSwitchKey, raw); err != nil {
		return ks, 0, err
	}
	terminated := 0
	if terminateAll {
		list, err := m.st.System().ListMachines(ctx, "", false)
		if err != nil {
			return ks, 0, err
		}
		// Protect enrolled berth_node machines that hold durable tenant data (volumes,
		// database members, live stateful instances, or persistent/volume sandboxes), fail-closed.
		liveByNode := make(map[string][]*core.Instance)
		live, liveErr := m.st.System().AllLiveInstances(ctx)
		if liveErr == nil {
			for i := range live {
				li := &live[i]
				if li.NodeID != "" {
					liveByNode[li.NodeID] = append(liveByNode[li.NodeID], li)
				}
			}
		}
		_, dataSandboxByNode, sbxErr := m.sandboxNodeState(ctx)
		if dataSandboxByNode == nil {
			dataSandboxByNode = map[string]bool{}
		}
		pins := sync.OnceValues(func() (map[string]bool, error) { return m.dataNodes(ctx) })
		for _, inst := range list {
			if inst.BootstrapMode == core.BootstrapBerthNode && inst.NodeID != "" {
				dataErr := liveErr
				if dataErr == nil {
					dataErr = sbxErr
				}
				if dataErr == nil {
					if _, sbxVol, nerr := m.checkNodeSandboxes(ctx, inst.NodeID); nerr != nil {
						dataErr = nerr
					} else if sbxVol {
						dataSandboxByNode[inst.NodeID] = true
					}
				}
				if m.holdsData(ctx, inst, liveByNode[inst.NodeID], dataSandboxByNode, dataErr, pins) {
					m.log.Warn("kill-switch skipping elastic machine holding tenant data", "machine", inst.ID, "node", inst.NodeID)
					continue
				}
			}
			if err := m.DeleteMachine(ctx, inst.ID); err != nil {
				m.log.Warn("kill-switch delete machine failed", "machine", inst.ID, "err", err)
				continue
			}
			terminated++
		}
		if terminated > 0 {
			m.emitAlert(ctx, "cloud.kill_switch_terminated",
				fmt.Sprintf("Cloud compute kill switch engaged: terminated %d elastic VM(s)", terminated),
				map[string]any{"terminated": terminated, "reason": ks.Reason, "actor": actorID})
		}
	}
	return ks, terminated, nil
}

// ---------- Unified Pool + Lease Acquire / Release ----------

// AcquireRequest asks the unified engine for elastic compute for any Berth workload.
type AcquireRequest struct {
	Consumer         string             // "builder" | "worker" | "github_runner" | "sandbox"
	ConsumerRef      string             // deployment ID, runner job ID, etc.
	OrgID            string             // tenant org ID (required for same_org_hourly reuse)
	BootstrapMode    core.BootstrapMode // berth_node | standalone_runner
	Role             string             // "builder" | "worker" | "runner" | "sandbox"
	Arch             string             // optional arch filter
	Region           string             // optional region filter
	PoolIDs          []string           // optional explicit pool preference list
	TTL              time.Duration      // lease expiry safeguard
	AllowReuseHourly bool               // reuse a warm same_org_hourly standalone VM if available
}

// AcquireResult identifies the allocated machine and active lease.
type AcquireResult struct {
	Machine *core.MachineInstance
	Pool    *core.MachinePool
	Lease   *core.MachineLease
	Reused  bool
}

// Acquire obtains an elastic machine and holds a durable lease on it.
// For standalone_runner with AllowReuseHourly, warm same_org_hourly VMs bound to req.OrgID
// with >= 10 minutes left in their paid billing hour are reused first at $0 marginal cost.
func (m *Manager) Acquire(ctx context.Context, req AcquireRequest) (*AcquireResult, error) {
	if req.Consumer == "" || req.ConsumerRef == "" {
		return nil, fmt.Errorf("consumer and consumer_ref are required: %w", core.ErrInvalid)
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	now := m.now()

	// Step 1: Try warm same_org_hourly reuse first (e.g. Vultr within the paid hour, same Org only).
	// Serialize lookup + lease creation under allocMu + Tx so concurrent jobs cannot claim the same VM.
	if req.BootstrapMode == core.BootstrapStandaloneRunner && req.AllowReuseHourly && req.OrgID != "" {
		var reused *AcquireResult
		m.allocMu.Lock()
		txErr := m.st.Tx(ctx, func(tx store.Store) error {
			warm, err := tx.System().FindReusableHourlyMachine(ctx, req.PoolIDs, req.OrgID, now, hourlyReuseMinRemaining)
			if err != nil {
				return nil
			}
			pool, err := tx.System().MachinePool(ctx, warm.PoolID)
			if err != nil || !pool.Enabled || (req.Arch != "" && pool.Arch != req.Arch) || (req.Region != "" && pool.Region != req.Region) {
				return nil
			}
			lease := &core.MachineLease{
				MachineID:   warm.ID,
				PoolID:      pool.ID,
				Consumer:    req.Consumer,
				ConsumerRef: req.ConsumerRef,
				OrgID:       req.OrgID,
				AcquiredAt:  now,
				ExpiresAt:   now.Add(ttl),
			}
			if err := tx.System().CreateMachineLease(ctx, lease); err != nil {
				return err
			}
			_ = tx.System().TransitionMachineState(ctx, warm.ID, core.MachineReady, core.MachineReady, store.MachineUpdate{LastActiveAt: &now})
			reused = &AcquireResult{Machine: warm, Pool: pool, Lease: lease, Reused: true}
			return nil
		})
		m.allocMu.Unlock()
		if txErr != nil {
			return nil, txErr
		}
		if reused != nil {
			return reused, nil
		}
	}

	// Step 2: Find cheapest eligible pool with capacity and provision a new cloud VM.
	pools, err := m.selectCandidatePools(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(pools) == 0 {
		return nil, ErrNoEligiblePool
	}
	var lastErr error
	for _, pool := range pools {
		inst, err := m.ProvisionMachine(ctx, ProvisionRequest{
			PoolID:     pool.ID,
			BoundOrgID: req.OrgID,
			// A VM built for work that may not take a warm one must not become one.
			SingleUse: pool.BootstrapMode == core.BootstrapStandaloneRunner && !req.AllowReuseHourly,
		})
		if err != nil {
			if errors.Is(err, ErrKillSwitchActive) {
				return nil, err
			}
			lastErr = err
			continue
		}
		lease := &core.MachineLease{
			MachineID:   inst.ID,
			PoolID:      pool.ID,
			Consumer:    req.Consumer,
			ConsumerRef: req.ConsumerRef,
			OrgID:       req.OrgID,
			AcquiredAt:  now,
			ExpiresAt:   now.Add(ttl),
		}
		if err := m.st.System().CreateMachineLease(ctx, lease); err != nil {
			_ = m.DeleteMachine(ctx, inst.ID)
			return nil, err
		}
		cp := pool
		return &AcquireResult{Machine: inst, Pool: &cp, Lease: lease, Reused: false}, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrNoEligiblePool
}

// Release frees a previously acquired lease and updates machine activity/job counts.
func (m *Manager) Release(ctx context.Context, leaseID, machineID, outcome string, completedJob bool) error {
	now := m.now()
	if leaseID != "" {
		if err := m.st.System().ReleaseMachineLease(ctx, leaseID, outcome, now); err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
	}
	if machineID != "" {
		upd := store.MachineUpdate{LastActiveAt: &now, IncJobsCompleted: completedJob}
		inst, err := m.st.System().Machine(ctx, machineID)
		if err == nil && !inst.State.IsTerminal() && inst.State != core.MachineDeleting {
			_ = m.st.System().TransitionMachineState(ctx, machineID, inst.State, inst.State, upd)
			// Ephemeral standalone runner VMs are destroyed immediately after their single job finishes.
			if inst.BootstrapMode == core.BootstrapStandaloneRunner && inst.ReusePolicy == core.ReuseEphemeralVM && completedJob {
				_ = m.DeleteMachine(ctx, machineID)
			}
		}
	}
	return nil
}

func (m *Manager) selectCandidatePools(ctx context.Context, req AcquireRequest) ([]core.MachinePool, error) {
	all, err := m.st.System().ListMachinePools(ctx)
	if err != nil {
		return nil, err
	}
	wantID := map[string]int{}
	for idx, id := range req.PoolIDs {
		wantID[id] = idx
	}
	var out []core.MachinePool
	for _, p := range all {
		if !p.Enabled {
			continue
		}
		if len(wantID) > 0 {
			if _, ok := wantID[p.ID]; !ok {
				continue
			}
		}
		if req.BootstrapMode != "" && p.BootstrapMode != req.BootstrapMode {
			continue
		}
		if req.Arch != "" && p.Arch != "" && p.Arch != req.Arch {
			continue
		}
		if req.Region != "" && p.Region != "" && p.Region != req.Region {
			continue
		}
		if req.Role != "" && !poolHasRole(p.Roles, req.Role) && !(req.Role == "runner" && p.BootstrapMode == core.BootstrapStandaloneRunner) {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(wantID) > 0 && wantID[out[i].ID] != wantID[out[j].ID] {
			return wantID[out[i].ID] < wantID[out[j].ID]
		}
		if out[i].CostTier != out[j].CostTier {
			return out[i].CostTier < out[j].CostTier
		}
		if out[i].HourlyCostCents != out[j].HourlyCostCents {
			return out[i].HourlyCostCents < out[j].HourlyCostCents
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func poolHasRole(r core.MachinePoolRoles, role string) bool {
	switch role {
	case "worker":
		return r.Worker
	case "builder":
		return r.Builder
	case "runner":
		return r.Runner
	case "sandbox":
		return r.Sandbox
	default:
		return true
	}
}

// ---------- Intent-First Provisioning & Teardown ----------

// ProvisionRequest explicitly creates one cloud VM in a pool.
type ProvisionRequest struct {
	PoolID     string
	BoundOrgID string
	// SingleUse makes the instance ephemeral and unbound whatever the pool's reuse_policy says.
	// Everything after creation reads the instance's policy, never the pool's.
	SingleUse bool
}

// ProvisionMachine enforces Kill Switch + pool/provider quotas, persists Intent before calling
// the cloud API, tags the VM for orphan tracking, and transitions it to booting.
func (m *Manager) ProvisionMachine(ctx context.Context, req ProvisionRequest) (*core.MachineInstance, error) {
	ks, err := m.KillSwitch(ctx)
	if err != nil {
		return nil, err
	}
	if ks.Paused {
		return nil, ErrKillSwitchActive
	}
	pool, err := m.st.System().MachinePool(ctx, req.PoolID)
	if err != nil {
		return nil, err
	}
	if !pool.Enabled {
		return nil, fmt.Errorf("machine pool %s is disabled: %w", pool.ID, core.ErrConflict)
	}
	prov, err := m.st.System().CloudProvider(ctx, pool.ProviderID)
	if err != nil {
		return nil, err
	}
	if !prov.Enabled {
		return nil, fmt.Errorf("cloud provider %s is disabled: %w", prov.ID, core.ErrConflict)
	}

	drv, err := m.buildDriver(prov)
	if err != nil {
		return nil, err
	}
	panelID, err := m.PanelID(ctx)
	if err != nil {
		return nil, err
	}

	now := m.now()
	machineID := ids.New(ids.Machine)
	bootToken, bootHash, err := newSecretToken()
	if err != nil {
		return nil, err
	}
	name := "berth-" + strings.ReplaceAll(machineID, "_", "-")

	reuse := pool.ReusePolicy
	if req.SingleUse {
		reuse = core.ReuseEphemeralVM
	}
	boundOrg := ""
	if pool.BootstrapMode == core.BootstrapStandaloneRunner && reuse == core.ReuseSameOrgHourly {
		boundOrg = req.BoundOrgID
	}

	inst := &core.MachineInstance{
		ID:                 machineID,
		PoolID:             pool.ID,
		ProviderID:         prov.ID,
		Name:               name,
		Region:             pool.Region,
		Arch:               pool.Arch,
		State:              core.MachineIntent,
		BootstrapMode:      pool.BootstrapMode,
		ReusePolicy:        reuse,
		BoundOrgID:         boundOrg,
		BootstrapTokenHash: bootHash,
		BootstrapExpiresAt: now.Add(defaultBootstrapTTL),
		HourlyCostCents:    pool.HourlyCostCents,
		CreatedAt:          now,
		LastActiveAt:       now,
		ExpiresAt:          now.Add(time.Duration(pool.MaxLifetimeSeconds) * time.Second),
	}

	// Atomically enforce quotas and persist Intent -> Creating before releasing allocMu for cloud I/O.
	m.allocMu.Lock()
	err = m.st.Tx(ctx, func(tx store.Store) error {
		poolActive, err := tx.System().CountActiveMachinesByPool(ctx, pool.ID)
		if err != nil {
			return err
		}
		if poolActive >= pool.MaxInstances {
			return ErrPoolAtCapacity
		}
		provActive, err := tx.System().CountActiveMachinesByProvider(ctx, prov.ID)
		if err != nil {
			return err
		}
		if provActive >= prov.MaxInstances {
			return ErrProviderAtCapacity
		}
		recentCreates, err := tx.System().CountRecentMachinesByProvider(ctx, prov.ID, now.Add(-time.Hour))
		if err != nil {
			return err
		}
		if recentCreates >= prov.MaxCreatesPerHour {
			return ErrProviderAtCapacity
		}
		// Intent-First: persist before hitting any cloud API so a crash never creates an untracked orphan.
		if err := tx.System().CreateMachine(ctx, inst); err != nil {
			return err
		}
		return tx.System().TransitionMachineState(ctx, inst.ID, core.MachineIntent, core.MachineCreating, store.MachineUpdate{})
	})
	m.allocMu.Unlock()
	if err != nil {
		return nil, err
	}

	var provCfg map[string]any
	if pool.ProviderConfigJSON != "" {
		_ = json.Unmarshal([]byte(pool.ProviderConfigJSON), &provCfg)
	}
	userData, err := m.renderUserData(pool, prov.Kind, bootToken)
	if err != nil {
		errMsg := safeErrString(err)
		_ = m.st.System().TransitionMachineState(ctx, inst.ID, core.MachineCreating, core.MachineFailed, store.MachineUpdate{LastError: &errMsg})
		return nil, err
	}
	labels := map[string]string{
		"berth-panel":   panelID,
		"berth-machine": inst.ID,
		"berth-pool":    pool.ID,
	}
	cloudInst, err := drv.CreateInstance(ctx, cloudprov.CreateInstanceRequest{
		Name:           inst.Name,
		Region:         pool.Region,
		Arch:           pool.Arch,
		InstanceType:   pool.InstanceType,
		ImageRef:       pool.ImageRef,
		Spot:           pool.Spot,
		UserData:       userData,
		Labels:         labels,
		ProviderConfig: provCfg,
	})
	if err != nil {
		m.recordProvisionResult(ctx, prov, pool, err)
		errMsg := safeErrString(err)
		failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = m.st.System().TransitionMachineState(failCtx, inst.ID, core.MachineCreating, core.MachineFailed, store.MachineUpdate{LastError: &errMsg})
		return nil, fmt.Errorf("provision cloud instance: %w", err)
	}
	m.recordProvisionResult(ctx, prov, pool, nil)

	// Persist ProviderInstanceID with WithoutCancel so a caller cancellation after CreateInstance
	// succeeded never loses track of the live cloud VM.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := m.st.System().TransitionMachineState(saveCtx, inst.ID, core.MachineCreating, core.MachineBooting, store.MachineUpdate{
		ProviderInstanceID: &cloudInst.ID,
		PublicIP:           &cloudInst.PublicIP,
	}); err != nil {
		// Could not record the cloud VM ID (e.g. concurrently deleted) — destroy immediately to prevent an orphan.
		_ = drv.DeleteInstance(saveCtx, cloudInst.ID)
		return nil, err
	}
	inst.State = core.MachineBooting
	inst.ProviderInstanceID = cloudInst.ID
	inst.PublicIP = cloudInst.PublicIP
	m.log.Info("cloud machine provisioned", "machine", inst.ID, "pool", pool.ID, "provider", prov.Kind, "provider_id", cloudInst.ID)
	return inst, nil
}

// OnNodeEnrolled links a newly enrolled berth-agent node to its owning MachineInstance.
func (m *Manager) OnNodeEnrolled(ctx context.Context, machineID, nodeID string) error {
	if machineID == "" || nodeID == "" {
		return nil
	}
	inst, err := m.st.System().Machine(ctx, machineID)
	if err != nil {
		return err
	}
	if inst.State != core.MachineCreating && inst.State != core.MachineBooting && inst.State != core.MachineReady {
		return fmt.Errorf("machine %s in state %s cannot enroll node: %w", machineID, inst.State, core.ErrConflict)
	}
	now := m.now()
	upd := store.MachineUpdate{
		NodeID:       &nodeID,
		ReadyAt:      &now,
		LastActiveAt: &now,
	}
	if inst.PublicIP == "" {
		if node, nerr := m.st.System().Node(ctx, nodeID); nerr == nil && node.PublicIP != "" && node.PublicIP != "0.0.0.0" {
			pubIP := node.PublicIP
			upd.PublicIP = &pubIP
		}
	}
	return m.st.System().TransitionMachineState(ctx, machineID, inst.State, core.MachineReady, upd)
}

// DrainMachine transitions a machine to draining and drains any stateless services if it is a Berth node.
func (m *Manager) DrainMachine(ctx context.Context, machineID string) error {
	inst, err := m.st.System().Machine(ctx, machineID)
	if err != nil {
		return err
	}
	if inst.State.IsTerminal() || inst.State == core.MachineDeleting {
		return nil
	}
	if inst.State != core.MachineDraining {
		if err := m.st.System().TransitionMachineState(ctx, inst.ID, inst.State, core.MachineDraining, store.MachineUpdate{}); err != nil {
			return err
		}
	}
	if inst.BootstrapMode == core.BootstrapBerthNode && inst.NodeID != "" && m.drainer != nil {
		if err := m.drainer.DrainNodeForMachine(ctx, inst.NodeID); err != nil {
			m.log.Warn("drain node for machine returned error", "machine", inst.ID, "node", inst.NodeID, "err", err)
		}
	}
	return nil
}

// DeleteMachine removes any enrolled Berth node (revoking mTLS cert & Headscale ACL) and destroys the cloud VM.
func (m *Manager) DeleteMachine(ctx context.Context, machineID string) error {
	inst, err := m.st.System().Machine(ctx, machineID)
	if err != nil {
		return err
	}
	if inst.State == core.MachineDeleted {
		return nil
	}
	if inst.State != core.MachineDeleting {
		_ = m.st.System().TransitionMachineState(ctx, inst.ID, inst.State, core.MachineDeleting, store.MachineUpdate{})
	}

	if inst.BootstrapMode == core.BootstrapBerthNode && inst.NodeID != "" && m.nodes != nil {
		if err := m.nodes.RemoveNode(ctx, inst.NodeID); err != nil && !errors.Is(err, core.ErrNotFound) {
			m.log.Warn("remove node before VM deletion failed", "machine", inst.ID, "node", inst.NodeID, "err", err)
		}
	}

	if inst.ProviderInstanceID != "" {
		prov, err := m.st.System().CloudProvider(ctx, inst.ProviderID)
		if err != nil {
			return err
		}
		drv, err := m.buildDriver(prov)
		if err != nil {
			return err
		}
		if err := drv.DeleteInstance(ctx, inst.ProviderInstanceID); err != nil {
			// Keep MachineDeleting so ReconcileOnce retries cloud deletion instead of abandoning a live VM.
			errMsg := safeErrString(err)
			_ = m.st.System().TransitionMachineState(ctx, inst.ID, core.MachineDeleting, core.MachineDeleting, store.MachineUpdate{LastError: &errMsg})
			return fmt.Errorf("delete cloud instance %s: %w", inst.ProviderInstanceID, err)
		}
	}
	now := m.now()
	if err := m.st.System().TransitionMachineState(ctx, inst.ID, core.MachineDeleting, core.MachineDeleted, store.MachineUpdate{DeletedAt: &now}); err != nil {
		if errors.Is(err, core.ErrConflict) {
			// Already transitioned concurrently.
			if cur, gerr := m.st.System().Machine(ctx, inst.ID); gerr == nil && cur.State == core.MachineDeleted {
				return nil
			}
		}
		return err
	}
	m.log.Info("cloud machine deleted", "machine", inst.ID, "provider_id", inst.ProviderInstanceID)
	return nil
}

func newSecretToken() (plain string, hash []byte, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", nil, err
	}
	plain = hex.EncodeToString(buf)
	sum := sha256.Sum256([]byte(plain))
	return plain, sum[:], nil
}

// HashToken hashes a bearer/bootstrap/runner token with SHA-256.
func HashToken(plain string) []byte {
	sum := sha256.Sum256([]byte(plain))
	return sum[:]
}

func safeErrString(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > 400 {
		s = s[:400]
	}
	return s
}
