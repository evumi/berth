// Package demo manages Berth's single-VM public demo mode: a dedicated non-admin demo
// organization with a shared eng-role demo account, read-only showcase projects
// (core.Project.DemoProtected), and a background sweeper that removes visitor-created
// services and projects once their TTL expires.
package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/nodecleanup"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	// SettingsKey holds the persisted demo workspace binding and TTL override in system_settings.
	SettingsKey = "demo_mode"

	DefaultTTL          = 4 * time.Hour
	MinTTL              = 1 * time.Hour
	MaxTTL              = 24 * time.Hour
	ProjectHardCapSlack = 1 * time.Hour

	DefaultSweepInterval       = 5 * time.Minute
	DefaultNodeCleanupCooldown = 30 * time.Minute

	DefaultOrgName   = "Demo Workspace"
	DefaultOrgSlug   = "demows"
	DefaultUserEmail = "demo@berth.demo"
	DefaultUserName  = "Demo User"

	// Per-service and per-sandbox resource guardrails for non-platform-admin callers in demo mode.
	MaxServiceMemoryMB = 1024
	MaxServiceCPUMilli = 1000
	MaxServiceReplicas = 1
	MaxSandboxCPUMilli = 1000
	MaxSandboxMemoryMB = 512
	MaxSandboxDiskMB   = 256
	MaxSandboxPids     = 256
	MaxSandboxTTL      = 1 * time.Hour
)

// DefaultDemoQuotas are applied when creating the demo organization. Platform admins can still
// tune them later through standard org quota settings.
var DefaultDemoQuotas = core.Org{
	MaxServices:         12,
	MaxMemoryMB:         4096,
	MaxCPUMilli:         4000,
	MaxPreviews:         2,
	MaxStaticSites:      12,
	MaxStaticMB:         100,
	MaxPublicPorts:      1, // public ports are additionally blocked for non-admins in demo mode
	MaxSandboxes:        2,
	MaxSandboxCPUMilli:  2000, // fits MaxSandboxes * MaxSandboxCPUMilli so creating/forking a 2nd sandbox works
	MaxSandboxMemoryMB:  1024, // fits MaxSandboxes * MaxSandboxMemoryMB
	MaxPausedSandboxes:  1,
	MaxSandboxStorageGB: 1,
}

var (
	// ErrDisabled is returned when the panel was not started with --demo-mode.
	ErrDisabled = errors.New("demo mode is disabled")
	// ErrNotSetup is returned when initial /setup has not completed yet.
	ErrNotSetup = errors.New("complete panel setup before initializing demo mode")
)

// InputError reports a validation error on admin demo settings updates.
type InputError struct {
	Field   string
	Message string
}

func (e *InputError) Error() string { return e.Message }

// OrgKeyGenerator wraps a fresh DEK for a new organization (*secrets.Box satisfies it).
type OrgKeyGenerator interface {
	NewOrgKey(orgID string) (*core.OrgKey, error)
}

// NodeCleanup triggers node image/build-cache maintenance after demo sweeps (*nodecleanup.Manager).
type NodeCleanup interface {
	RunNow() error
	Put(ctx context.Context, s nodecleanup.Settings) error
}

// Config configures a Manager.
type Config struct {
	Enabled             bool
	DefaultTTL          time.Duration
	SweepInterval       time.Duration
	NodeCleanupCooldown time.Duration
	Store               store.Store
	Keys                OrgKeyGenerator
	Teardown            core.Teardown
	NodeCleanup         NodeCleanup
	CleanSandboxes      func(ctx context.Context, orgID string, olderThan time.Time) (int, error)
	OnChanged           func() // e.g. certsChanged after teardowns
	Now                 func() time.Time
	Log                 *slog.Logger
}

// State is the persisted JSON document in system_settings[SettingsKey].
type State struct {
	OrgID      string `json:"org_id"`
	UserID     string `json:"user_id"`
	TTLSeconds int    `json:"ttl_seconds,omitempty"`
}

// SweepReport summarizes one cleanup sweep or manual cleanup run.
type SweepReport struct {
	RanAt                time.Time `json:"ran_at"`
	ProjectsDeleted      int       `json:"projects_deleted"`
	ServicesDeleted      int       `json:"services_deleted"`
	SandboxesDeleted     int       `json:"sandboxes_deleted,omitempty"`
	NodeCleanupTriggered bool      `json:"node_cleanup_triggered"`
	Warnings             []string  `json:"warnings,omitempty"`
}

// Status is the platform admin view of demo mode.
type Status struct {
	Enabled           bool         `json:"enabled"`
	Initialized       bool         `json:"initialized"`
	OrgID             string       `json:"org_id,omitempty"`
	OrgSlug           string       `json:"org_slug,omitempty"`
	OrgName           string       `json:"org_name,omitempty"`
	UserID            string       `json:"user_id,omitempty"`
	UserEmail         string       `json:"user_email,omitempty"`
	TTLSeconds        int          `json:"ttl_seconds"`
	ProtectedProjects int          `json:"protected_projects"`
	TemporaryProjects int          `json:"temporary_projects"`
	TemporaryServices int          `json:"temporary_services"`
	LastSweep         *SweepReport `json:"last_sweep,omitempty"`
}

// Manager coordinates demo workspace initialization, fast identity checks, and TTL cleanup.
type Manager struct {
	cfg Config
	log *slog.Logger
	now func() time.Time

	initMu  sync.Mutex
	sweepMu sync.Mutex

	mu          sync.RWMutex
	state       State
	loaded      bool
	lastSweep   *SweepReport
	lastNodeRun time.Time
}

// New constructs a Manager. When cfg.Enabled is false, Enabled() returns false and no background
// sweeps run.
func New(cfg Config) *Manager {
	if cfg.DefaultTTL <= 0 {
		cfg.DefaultTTL = DefaultTTL
	}
	if cfg.DefaultTTL < MinTTL {
		cfg.DefaultTTL = MinTTL
	}
	if cfg.DefaultTTL > MaxTTL {
		cfg.DefaultTTL = MaxTTL
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = DefaultSweepInterval
	}
	if cfg.NodeCleanupCooldown <= 0 {
		cfg.NodeCleanupCooldown = DefaultNodeCleanupCooldown
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return &Manager{cfg: cfg, log: log, now: nowFn}
}

// Enabled reports whether demo mode was enabled at panel startup.
func (m *Manager) Enabled() bool { return m != nil && m.cfg.Enabled }

// TTL returns the active expiration duration for non-protected demo resources.
func (m *Manager) TTL() time.Duration {
	if m == nil {
		return DefaultTTL
	}
	m.mu.RLock()
	sec := m.state.TTLSeconds
	m.mu.RUnlock()
	if sec > 0 {
		d := time.Duration(sec) * time.Second
		if d >= MinTTL && d <= MaxTTL {
			return d
		}
	}
	return m.cfg.DefaultTTL
}

// DemoUserID returns the cached public demo user id ("" until initialized).
func (m *Manager) DemoUserID() string {
	if !m.Enabled() {
		return ""
	}
	m.mu.RLock()
	id := m.state.UserID
	m.mu.RUnlock()
	return id
}

// DemoOrgID returns the cached public demo org id ("" until initialized).
func (m *Manager) DemoOrgID() string {
	if !m.Enabled() {
		return ""
	}
	m.mu.RLock()
	id := m.state.OrgID
	m.mu.RUnlock()
	return id
}

// IsDemoUser reports whether userID is the shared public demo account.
func (m *Manager) IsDemoUser(userID string) bool {
	if !m.Enabled() || userID == "" {
		return false
	}
	id := m.DemoUserID()
	return id != "" && id == userID
}

// IsDemoOrg reports whether orgID is the public demo organization.
func (m *Manager) IsDemoOrg(orgID string) bool {
	if !m.Enabled() || orgID == "" {
		return false
	}
	id := m.DemoOrgID()
	return id != "" && id == orgID
}

// Load refreshes cached state from system_settings without creating anything. Safe to call at
// panel startup before /setup has run.
func (m *Manager) Load(ctx context.Context) error {
	if !m.Enabled() || m.cfg.Store == nil {
		return nil
	}
	st, ok, err := m.readState(ctx, m.cfg.Store)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	m.mu.Lock()
	m.state = st
	m.loaded = true
	m.mu.Unlock()
	return nil
}

func (m *Manager) readState(ctx context.Context, st store.Store) (State, bool, error) {
	b, err := st.System().SystemSetting(ctx, SettingsKey)
	if errors.Is(err, core.ErrNotFound) {
		return State{}, false, nil
	}
	if err != nil {
		return State{}, false, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return State{}, false, fmt.Errorf("demo state: %w", err)
	}
	return s, true, nil
}

func (m *Manager) saveState(ctx context.Context, st store.Store, s State) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return st.System().PutSystemSetting(ctx, SettingsKey, b)
}

// Ensure idempotently initializes the demo organization and public demo user once /setup is
// complete, and returns the live demo user and org id.
func (m *Manager) Ensure(ctx context.Context) (*core.User, string, error) {
	if !m.Enabled() {
		return nil, "", ErrDisabled
	}
	if m.cfg.Store == nil || m.cfg.Keys == nil {
		return nil, "", fmt.Errorf("demo mode dependencies unavailable")
	}

	m.initMu.Lock()
	defer m.initMu.Unlock()

	firstOrgID, err := m.cfg.Store.System().FirstOrgID(ctx)
	if errors.Is(err, core.ErrNotFound) {
		return nil, "", ErrNotSetup
	}
	if err != nil {
		return nil, "", err
	}

	saved, hasSaved, err := m.readState(ctx, m.cfg.Store)
	if err != nil {
		return nil, "", err
	}

	// Verify whether the stored org and user are still intact and separate from First Org.
	if hasSaved && saved.OrgID != "" && saved.OrgID != firstOrgID && saved.UserID != "" {
		if _, orgErr := m.cfg.Store.Org(saved.OrgID).Get(ctx); orgErr == nil {
			if u, uErr := m.cfg.Store.System().UserByID(ctx, saved.UserID); uErr == nil {
				if err := m.reconcileMemberships(ctx, firstOrgID, saved.OrgID, u.ID); err != nil {
					return nil, "", err
				}
				m.mu.Lock()
				m.state = saved
				m.loaded = true
				m.mu.Unlock()
				return u, saved.OrgID, nil
			}
		}
	}

	// Collect current platform admins (First Org owners) so they own the Demo Org too.
	adminIDs, err := m.platformAdminIDs(ctx, firstOrgID)
	if err != nil {
		return nil, "", err
	}
	if len(adminIDs) == 0 {
		return nil, "", ErrNotSetup
	}

	var demoUser *core.User
	var demoOrg *core.Org
	now := m.now().UTC()
	// Keep TTLSeconds=0 unless explicitly overridden by UpdateTTL so restarting with a new
	// --demo-ttl flag takes effect automatically.
	ttlSec := saved.TTLSeconds

	err = m.cfg.Store.Tx(ctx, func(tx store.Store) error {
		// Demo Org must strictly sort after First Org in FirstOrgID() even if the host clock
		// stepped backward between /setup and demo initialization.
		firstOrg, err := tx.Org(firstOrgID).Get(ctx)
		if err != nil {
			return err
		}
		orgNow := now
		if !firstOrg.CreatedAt.IsZero() && !orgNow.After(firstOrg.CreatedAt) {
			orgNow = firstOrg.CreatedAt.Add(time.Second)
		}
		// Create or reuse a dedicated non-admin demo user with an empty password hash so
		// password login can never match or spend argon2id CPU.
		demoUser, err = m.ensureDemoUserTx(ctx, tx, firstOrgID, now)
		if err != nil {
			return err
		}
		demoOrg, err = m.createDemoOrgTx(ctx, tx, adminIDs[0], orgNow)
		if err != nil {
			return err
		}
		os := tx.Org(demoOrg.ID)
		for _, aid := range adminIDs[1:] {
			if err := os.AddMemberWithScope(ctx, aid, core.RoleOwner, core.ScopeAllProjects); err != nil && !errors.Is(err, core.ErrConflict) {
				return err
			}
		}
		if err := os.AddMemberWithScope(ctx, demoUser.ID, core.RoleEng, core.ScopeAllProjects); err != nil && !errors.Is(err, core.ErrConflict) {
			return err
		}
		saved = State{OrgID: demoOrg.ID, UserID: demoUser.ID, TTLSeconds: ttlSec}
		return m.saveState(ctx, tx, saved)
	})
	if err != nil {
		return nil, "", err
	}

	m.mu.Lock()
	m.state = saved
	m.loaded = true
	m.mu.Unlock()

	m.ensureNodeCleanupDefaults(ctx)
	m.log.Info("demo workspace initialized", "org", demoOrg.ID, "slug", demoOrg.Slug, "user", demoUser.ID, "ttl", m.TTL())
	return demoUser, demoOrg.ID, nil
}

func (m *Manager) platformAdminIDs(ctx context.Context, firstOrgID string) ([]string, error) {
	ms, _, err := m.cfg.Store.Org(firstOrgID).Members(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, mem := range ms {
		if core.NormalizeRole(mem.Role) == core.RoleOwner {
			out = append(out, mem.UserID)
		}
	}
	sort.Strings(out)
	return out, nil
}

// reconcileMemberships keeps the demo user as eng (never owner) in Demo Org and ensures all
// current platform admins can access Demo Org as owner.
func (m *Manager) reconcileMemberships(ctx context.Context, firstOrgID, demoOrgID, demoUserID string) error {
	os := m.cfg.Store.Org(demoOrgID)
	mem, err := m.cfg.Store.System().Membership(ctx, demoOrgID, demoUserID)
	if errors.Is(err, core.ErrNotFound) {
		if err := os.AddMemberWithScope(ctx, demoUserID, core.RoleEng, core.ScopeAllProjects); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if core.NormalizeRole(mem.Role) != core.RoleEng || core.NormalizeAccessScope(mem.AccessScope) != core.ScopeAllProjects {
		if err := os.UpdateMember(ctx, demoUserID, core.RoleEng, core.ScopeAllProjects); err != nil {
			return err
		}
	}
	adminIDs, err := m.platformAdminIDs(ctx, firstOrgID)
	if err != nil {
		return err
	}
	for _, aid := range adminIDs {
		if aid == demoUserID {
			continue
		}
		if _, err := m.cfg.Store.System().Membership(ctx, demoOrgID, aid); errors.Is(err, core.ErrNotFound) {
			if err := os.AddMemberWithScope(ctx, aid, core.RoleOwner, core.ScopeAllProjects); err != nil && !errors.Is(err, core.ErrConflict) {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) ensureDemoUserTx(ctx context.Context, tx store.Store, firstOrgID string, now time.Time) (*core.User, error) {
	email := DefaultUserEmail
	if existing, err := tx.System().UserByEmail(ctx, email); err == nil {
		// Never repurpose an existing member of First Org as the public demo user.
		if _, merr := tx.System().Membership(ctx, firstOrgID, existing.ID); errors.Is(merr, core.ErrNotFound) && existing.PasswordHash == "" {
			return existing, nil
		}
		email = "demo-" + ids.Random(6) + "@berth.demo"
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	u := &core.User{
		ID:           ids.New(ids.User),
		Email:        email,
		Name:         DefaultUserName,
		PasswordHash: "", // intentionally empty: only /auth/demo-login can sign this user in
		CreatedAt:    now,
	}
	if err := tx.System().CreateUser(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

func (m *Manager) createDemoOrgTx(ctx context.Context, tx store.Store, ownerID string, now time.Time) (*core.Org, error) {
	candidates := []string{DefaultOrgSlug}
	for range 5 {
		candidates = append(candidates, ids.Random(6))
	}
	for _, slug := range candidates {
		if !ids.OrgSlug(slug) {
			continue
		}
		o := DefaultDemoQuotas
		o.ID = ids.New(ids.Org)
		o.Slug = slug
		o.Name = DefaultOrgName
		o.CreatedAt = now
		key, err := m.cfg.Keys.NewOrgKey(o.ID)
		if err != nil {
			return nil, err
		}
		err = tx.System().CreateOrg(ctx, &o, ownerID, key)
		if errors.Is(err, core.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &o, nil
	}
	return nil, fmt.Errorf("demo org: could not allocate slug")
}

// ensureNodeCleanupDefaults configures aggressive single-VM image/build-cache retention when the
// operator has not saved custom node cleanup settings yet.
func (m *Manager) ensureNodeCleanupDefaults(ctx context.Context) {
	if m.cfg.NodeCleanup == nil || m.cfg.Store == nil {
		return
	}
	if _, err := m.cfg.Store.System().SystemSetting(ctx, "node_cleanup.settings"); !errors.Is(err, core.ErrNotFound) {
		return
	}
	s := nodecleanup.Defaults()
	s.Enabled = true
	s.KeepDeployments = 1
	s.BuildCache = true
	s.BuildCacheKeepGB = 2
	s.StoppedContainers = true
	s.TempDirs = true
	s.LogDays = 3
	s.LogMB = 20
	if err := m.cfg.NodeCleanup.Put(ctx, s); err != nil {
		m.log.Warn("demo: configure default node cleanup settings", "err", err)
	}
}

// UpdateTTL updates the runtime TTL override (persisted in system_settings).
func (m *Manager) UpdateTTL(ctx context.Context, ttl time.Duration) error {
	if !m.Enabled() {
		return ErrDisabled
	}
	if ttl < MinTTL || ttl > MaxTTL {
		return &InputError{
			Field:   "ttl_seconds",
			Message: fmt.Sprintf("ttl_seconds must be between %d and %d (1h to 24h)", int(MinTTL.Seconds()), int(MaxTTL.Seconds())),
		}
	}
	m.initMu.Lock()
	defer m.initMu.Unlock()
	st, _, err := m.readState(ctx, m.cfg.Store)
	if err != nil {
		return err
	}
	st.TTLSeconds = int(ttl.Seconds())
	if err := m.saveState(ctx, m.cfg.Store, st); err != nil {
		return err
	}
	m.mu.Lock()
	m.state = st
	m.loaded = true
	m.mu.Unlock()
	return nil
}

// Status returns the current demo mode configuration and workspace counts for platform admins.
func (m *Manager) Status(ctx context.Context) (*Status, error) {
	out := &Status{
		Enabled:    m.Enabled(),
		TTLSeconds: int(m.TTL().Seconds()),
	}
	if !m.Enabled() {
		return out, nil
	}
	if err := m.Load(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	st := m.state
	if m.lastSweep != nil {
		cp := *m.lastSweep
		out.LastSweep = &cp
	}
	m.mu.RUnlock()

	if st.OrgID == "" || st.UserID == "" {
		return out, nil
	}
	org, err := m.cfg.Store.Org(st.OrgID).Get(ctx)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return out, nil
		}
		return nil, err
	}
	u, err := m.cfg.Store.System().UserByID(ctx, st.UserID)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return out, nil
		}
		return nil, err
	}
	out.Initialized = true
	out.OrgID = org.ID
	out.OrgSlug = org.Slug
	out.OrgName = org.Name
	out.UserID = u.ID
	out.UserEmail = u.Email

	os := m.cfg.Store.Org(org.ID)
	projects, err := os.Projects(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		if p.Deleting {
			continue
		}
		if p.DemoProtected {
			out.ProtectedProjects++
			continue
		}
		out.TemporaryProjects++
		svcs, err := os.Services(ctx, p.ID)
		if err != nil {
			continue
		}
		for _, svc := range svcs {
			if isUserService(&svc) {
				out.TemporaryServices++
			}
		}
	}
	return out, nil
}

// Run runs the background demo TTL sweeper until ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	if !m.Enabled() {
		return nil
	}
	t := time.NewTicker(m.cfg.SweepInterval)
	defer t.Stop()
	// Run one quick pass on startup to pick up expired resources across panel restarts.
	_ = m.Sweep(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			_ = m.Sweep(ctx)
		}
	}
}

// Sweep removes expired non-protected services and projects in the demo workspace, prunes
// expired sessions, and triggers node image/cache cleanup when needed.
func (m *Manager) Sweep(ctx context.Context) SweepReport {
	return m.sweep(ctx, false)
}

// CleanNow immediately removes every non-protected project and service in the demo workspace
// regardless of age, leaving First Org and demo_protected showcase projects untouched.
func (m *Manager) CleanNow(ctx context.Context) (SweepReport, error) {
	if !m.Enabled() {
		return SweepReport{}, ErrDisabled
	}
	if _, _, err := m.Ensure(ctx); err != nil {
		return SweepReport{}, err
	}
	return m.sweep(ctx, true), nil
}

func (m *Manager) sweep(ctx context.Context, forceAll bool) SweepReport {
	m.sweepMu.Lock()
	defer m.sweepMu.Unlock()

	now := m.now().UTC()
	rep := SweepReport{RanAt: now}
	if !m.Enabled() || m.cfg.Store == nil {
		return rep
	}

	// Best-effort prune of expired sessions so public demo traffic does not bloat SQLite.
	if err := m.cfg.Store.System().DeleteExpiredSessions(ctx, now); err != nil {
		m.log.Warn("demo sweep: prune expired sessions", "err", err)
	}

	firstOrgID, err := m.cfg.Store.System().FirstOrgID(ctx)
	if err != nil {
		// Setup not complete yet.
		return rep
	}
	_, demoOrgID, err := m.Ensure(ctx)
	if err != nil {
		if !errors.Is(err, ErrNotSetup) {
			m.log.Warn("demo sweep: ensure workspace", "err", err)
			rep.Warnings = append(rep.Warnings, err.Error())
		}
		return rep
	}
	// Defense in depth: never sweep the platform admin's First Org.
	if demoOrgID == "" || demoOrgID == firstOrgID {
		m.log.Error("demo sweep: refusing to sweep first organization", "org", demoOrgID)
		return rep
	}

	ttl := m.TTL()
	os := m.cfg.Store.Org(demoOrgID)
	projects, err := os.Projects(ctx)
	if err != nil {
		m.log.Warn("demo sweep: list projects", "org", demoOrgID, "err", err)
		rep.Warnings = append(rep.Warnings, err.Error())
		return rep
	}

	var deferredProjects []core.Project

	for _, p := range projects {
		if ctx.Err() != nil {
			break
		}
		if p.DemoProtected || p.Deleting {
			continue
		}
		svcs, err := os.Services(ctx, p.ID)
		if err != nil {
			m.log.Warn("demo sweep: list services", "project", p.ID, "err", err)
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("project %s: %v", p.Slug, err))
			continue
		}
		userSvcs := filterUserServices(svcs)
		projectAge := now.Sub(p.CreatedAt)
		wholeProjectDue := forceAll ||
			(len(userSvcs) == 0 && projectAge >= ttl) ||
			(projectAge >= ttl+ProjectHardCapSlack)

		if wholeProjectDue {
			if err := m.deleteProject(ctx, demoOrgID, p.ID); err != nil {
				if errors.Is(err, core.ErrConflict) {
					// Likely a shared database still referenced by another temporary project; retry on pass 2.
					deferredProjects = append(deferredProjects, p)
				} else if !errors.Is(err, core.ErrNotFound) {
					m.log.Warn("demo sweep: delete project", "project", p.ID, "err", err)
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("delete project %s: %v", p.Slug, err))
				}
			} else {
				rep.ProjectsDeleted++
				rep.ServicesDeleted += len(userSvcs)
			}
			continue
		}

		// Delete individual expired services inside a still-live temporary project.
		var expired []core.Service
		for _, svc := range userSvcs {
			if now.Sub(svc.CreatedAt) >= ttl {
				expired = append(expired, svc)
			}
		}
		if len(expired) == 0 {
			continue
		}
		orderServicesForDeletion(expired)
		deletedInProject := 0
		for _, svc := range expired {
			if ctx.Err() != nil {
				break
			}
			if err := m.deleteService(ctx, demoOrgID, svc.ID); err != nil {
				if !errors.Is(err, core.ErrNotFound) {
					m.log.Warn("demo sweep: delete service", "project", p.ID, "service", svc.ID, "err", err)
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("delete service %s: %v", svc.Slug, err))
				}
				continue
			}
			rep.ServicesDeleted++
			deletedInProject++
		}
		// If all user services in the project are now gone and the project itself has aged past
		// TTL, remove the empty project so its network and capability scopes are freed too.
		if deletedInProject > 0 && projectAge >= ttl {
			if rem, err := os.Services(ctx, p.ID); err == nil && len(filterUserServices(rem)) == 0 {
				if err := m.deleteProject(ctx, demoOrgID, p.ID); err == nil {
					rep.ProjectsDeleted++
				} else if !errors.Is(err, core.ErrNotFound) {
					deferredProjects = append(deferredProjects, p)
				}
			}
		}
	}

	// Second pass for projects deferred due to cross-project shared databases.
	for _, p := range deferredProjects {
		if ctx.Err() != nil {
			break
		}
		svcs, _ := os.Services(ctx, p.ID)
		userCount := len(filterUserServices(svcs))
		if err := m.deleteProject(ctx, demoOrgID, p.ID); err != nil {
			if !errors.Is(err, core.ErrNotFound) {
				m.log.Warn("demo sweep: delete deferred project", "project", p.ID, "err", err)
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("delete project %s: %v", p.Slug, err))
			}
			continue
		}
		rep.ProjectsDeleted++
		rep.ServicesDeleted += userCount
	}

	if m.cfg.CleanSandboxes != nil {
		var olderThan time.Time
		if !forceAll {
			olderThan = now.Add(-ttl)
		}
		if n, err := m.cfg.CleanSandboxes(ctx, demoOrgID, olderThan); err != nil {
			m.log.Warn("demo sweep: clean sandboxes", "org", demoOrgID, "err", err)
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("clean sandboxes: %v", err))
		} else {
			rep.SandboxesDeleted = n
		}
	}

	if rep.ProjectsDeleted > 0 || rep.ServicesDeleted > 0 || rep.SandboxesDeleted > 0 {
		if m.cfg.OnChanged != nil {
			m.cfg.OnChanged()
		}
		if m.cfg.NodeCleanup != nil {
			m.mu.RLock()
			dueNode := forceAll || m.lastNodeRun.IsZero() || now.Sub(m.lastNodeRun) >= m.cfg.NodeCleanupCooldown
			m.mu.RUnlock()
			if dueNode {
				if err := m.cfg.NodeCleanup.RunNow(); err == nil {
					rep.NodeCleanupTriggered = true
					m.mu.Lock()
					m.lastNodeRun = now
					m.mu.Unlock()
				} else if !errors.Is(err, core.ErrConflict) && !errors.Is(err, nodecleanup.ErrUnavailable) {
					m.log.Warn("demo sweep: trigger node cleanup", "err", err)
				}
			}
		}
		m.log.Info("demo sweep finished",
			"force", forceAll,
			"projects_deleted", rep.ProjectsDeleted,
			"services_deleted", rep.ServicesDeleted,
			"sandboxes_deleted", rep.SandboxesDeleted,
			"node_cleanup", rep.NodeCleanupTriggered)
	}

	m.mu.Lock()
	cp := rep
	m.lastSweep = &cp
	m.mu.Unlock()
	return rep
}

func (m *Manager) deleteProject(ctx context.Context, orgID, projectID string) error {
	if m.cfg.Teardown != nil {
		_, err := m.cfg.Teardown.DeleteProject(ctx, orgID, projectID)
		return err
	}
	return m.cfg.Store.Org(orgID).DeleteProject(ctx, projectID)
}

func (m *Manager) deleteService(ctx context.Context, orgID, serviceID string) error {
	if m.cfg.Teardown != nil {
		_, err := m.cfg.Teardown.DeleteService(ctx, orgID, serviceID)
		return err
	}
	return m.cfg.Store.Org(orgID).DeleteService(ctx, serviceID)
}

func isUserService(s *core.Service) bool {
	if s.Deleting || s.OwnerServiceID != "" {
		return false
	}
	return s.Platform == "" || s.Platform == core.PlatformD2
}

func filterUserServices(svcs []core.Service) []core.Service {
	var out []core.Service
	for _, s := range svcs {
		if isUserService(&s) {
			out = append(out, s)
		}
	}
	return out
}

// orderServicesForDeletion puts shared-volume followers and app services ahead of volume owners
// and databases so teardown does not hit ErrConflict on dependent resources.
func orderServicesForDeletion(svcs []core.Service) {
	priority := func(s core.Service) int {
		for _, v := range s.Volumes {
			if v.FromService != "" {
				return 0 // shared-volume follower first
			}
		}
		if s.Source.Type == core.SourceDatabase || s.Platform == core.PlatformD2 {
			return 2 // databases last
		}
		return 1
	}
	sort.SliceStable(svcs, func(i, j int) bool {
		pi, pj := priority(svcs[i]), priority(svcs[j])
		if pi != pj {
			return pi < pj
		}
		return svcs[i].CreatedAt.Before(svcs[j].CreatedAt)
	})
}
