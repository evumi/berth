// Package capabilities manages the opt-in project capabilities (cron, kv, queues, alarms) and
// the project's platform-managed Valkey behind kv, queues and alarms (ARCHITECTURE "Project
// capabilities and Valkey").
//
// The Valkey is a hidden database service of the project (core.Service.Platform = valkey) that
// runs in the production environment only, so the orchestrator gives it everything a database
// gets: a pinned node with its volume, recreate deploys, the Redis readiness probe, backups,
// teardown. Each environment gets its own ACL user whose keys and channels are confined to
// e:<env id>:, so a preview never reads production's keys. Apps reach Valkey through the
// agent's KV proxy on their own bridge gateway (BERTH_KV_URL), which forwards to the Valkey's
// backend binding on whatever node it runs.
package capabilities

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// DefaultMemoryMB is the default per-project Valkey maxmemory.
const DefaultMemoryMB = 64

// UserPurpose is the SealOrgSecret purpose of environment ACL passwords (id: the environment).
const UserPurpose = "valkey-user"

// Error is a refusal safe to show; the API maps Status and Code as they are.
type Error struct {
	Status  int
	Code    string
	Message string
	Field   string // the request field, for 422 invalid
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

var (
	// ErrConfirm: turning off the last Valkey-backed capability deletes its data; the project
	// name must be confirmed.
	ErrConfirm = &Error{Status: http.StatusUnprocessableEntity, Code: "confirm_required",
		Message: "Turning this off deletes the project's KV store and all its data. Confirm with the project name."}
	// ErrDisabled: the capability is off for the project.
	ErrDisabled = &Error{Status: http.StatusNotFound, Code: "capability_disabled", Message: "kv is not enabled for this project"}
	// ErrNotReady: the project's Valkey is not running (yet).
	ErrNotReady = &Error{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: "the project's KV store is not running yet"}
	errDeleting = &Error{Status: http.StatusConflict, Code: "conflict", Message: "the project's KV store is being deleted; try again shortly"}
	// errAnalyticsInUse: tracked services must be removed before analytics can be turned off.
	errAnalyticsInUse = &Error{Status: http.StatusConflict, Code: "analytics_in_use",
		Message: "Remove the project's services from analytics before turning it off."}
	errUnknown = &Error{Status: http.StatusNotFound, Code: "not_found", Message: "no such capability"}
)

// Sealer seals and opens org secrets (*secrets.Box).
type Sealer interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

// Sender delivers a command to a node's agent (agentsrv.Registry).
type Sender interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

// Teardown deletes a service with its containers and volumes (the orchestrator).
type Teardown interface {
	DeleteService(ctx context.Context, orgID, serviceID string) (*core.TeardownReport, error)
}

// Kicker wakes the orchestrator after a deployment was queued.
type Kicker interface{ Kick() }

// EnvPusher brings agents' caches of an environment up to date (config.Syncer).
type EnvPusher interface{ EnvChanged(orgID, envID string) }

// Manager is safe for concurrent use.
type Manager struct {
	Store    store.Store
	Box      Sealer
	Agents   Sender
	Teardown Teardown
	Deploys  Kicker
	Push     EnvPusher
	D2       D2Enabler
	// MessagesPerDay limits queue messages and alarms per environment and day (0: the
	// default, negative: none).
	MessagesPerDay int
	// MemoryMB is maxmemory of new project Valkeys (default DefaultMemoryMB).
	MemoryMB int
	// MaxRegions bounds the regions (cells) of a regional Valkey: 0 is core.MaxValkeyCells,
	// 1 turns regional mode off (it needs two).
	MaxRegions int
	// RegionWorkers counts the schedulable workers in each node region, so a cell is only
	// created where it can run (the scheduler's view; nil: online worker nodes with that label).
	RegionWorkers func(ctx context.Context) (map[string]int, error)
	// RegionalCells reports whether a node's agent understands regional Valkey cells and serves
	// the KV read port (agentsrv.Registry.SupportsRegionalCells): only those nodes' new
	// containers get BERTH_KV_READ_URL. nil: asked of the Agents wrapper's Inner when it can
	// say, else no node.
	RegionalCells func(nodeID string) bool
	// Image overrides the Valkey image (tests).
	Image string
	// OTelAvailable reports whether the platform berth-otel plugin is enabled. Nil: no gate.
	OTelAvailable func(context.Context) bool
	// OnOTelChanged is notified after a project toggles the otel capability so node OTel configs refresh.
	OnOTelChanged func(orgID string)
	Now   func() time.Time
	Log   *slog.Logger

	mu      sync.Mutex
	locks   map[string]*sync.Mutex // project -> lock
	applied map[string]string      // project -> fingerprint of the ACL users applied
	tearing map[string]bool        // project -> a teardown is running
	// pullSeen is the last answer of "a consumer pulled in this cell" (env|queue|region), kept
	// for when a cell does not answer (consumerroute.go).
	pullSeen map[string]bool
	bg       sync.WaitGroup
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func (m *Manager) memoryMB() int {
	if m.MemoryMB > 0 {
		return m.MemoryMB
	}
	return DefaultMemoryMB
}

func (m *Manager) lock(projectID string) func() {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = map[string]*sync.Mutex{}
	}
	l := m.locks[projectID]
	if l == nil {
		l = &sync.Mutex{}
		m.locks[projectID] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Wait blocks until background work (teardowns, pushes) finishes (tests, shutdown).
func (m *Manager) Wait() { m.bg.Wait() }

// State is one capability's state.
type State struct {
	Enabled bool `json:"enabled"`
}

// ValkeyView is the project's Valkey as the API shows it.
type ValkeyView struct {
	Status        string     `json:"status"` // none | provisioning | ready | failed | deleting
	Error         string     `json:"error"`
	MemoryLimitMB int        `json:"memory_limit_mb"`
	UsedBytes     int64      `json:"used_bytes"`
	NodeID        string     `json:"node_id"` // the primary's
	UpdatedAt     *time.Time `json:"updated_at"`
	// Members is the member count the owner chose (1, 3 or 5); MemberStatus lists the members
	// of a Valkey that runs several, with the node each runs on.
	Members      int                `json:"members"`
	MemberStatus []ValkeyMemberView `json:"member_status"`
	// DeploymentRegions is the Valkey service's region allow-list ([] = Auto).
	DeploymentRegions []string `json:"deployment_regions"`
	// Mode is single (one Valkey, the default) or regional (one per region). The fields above
	// describe the home cell; Cells lists every cell, the home cell first (one entry while
	// single). HomeRegion is the region the home cell runs in ("" when its node has no label).
	Mode       core.ValkeyMode  `json:"mode"`
	HomeRegion string           `json:"home_region"`
	Cells      []ValkeyCellView `json:"cells"`
}

// ValkeyMemberView is one member of a replicated project Valkey.
type ValkeyMemberView struct {
	Ordinal int         `json:"ordinal"`
	Role    core.DBRole `json:"role"` // primary | replica | syncing
	NodeID  string      `json:"node_id"`
	Running bool        `json:"running"` // a healthy container serves it
}

// View is GET .../capabilities.
type View struct {
	Storage   State      `json:"storage"`
	Analytics State      `json:"analytics"`
	OTel      State      `json:"otel"`
	Cron      State      `json:"cron"`
	KV        State      `json:"kv"`
	Queues    State      `json:"queues"`
	Alarms    State      `json:"alarms"`
	Valkey    ValkeyView `json:"valkey"`
	// D2 is the project's hidden libSQL database. It is not settable through PUT (Set refuses it).
	D2 State `json:"d2"`
}

// D2Enabler reports whether a project has its D2 database (internal/panel/d2).
type D2Enabler interface {
	Enabled(ctx context.Context, orgID, projectID string) (bool, error)
}

// Get returns the project's capabilities and Valkey.
func (m *Manager) Get(ctx context.Context, orgID, projectID string) (*View, error) {
	os := m.Store.Org(orgID)
	caps, err := os.ProjectCapabilities(ctx, projectID)
	if err != nil {
		return nil, err
	}
	v := &View{}
	for _, c := range caps {
		switch c {
		case core.CapabilityCron:
			v.Cron.Enabled = true
		case core.CapabilityKV:
			v.KV.Enabled = true
		case core.CapabilityQueues:
			v.Queues.Enabled = true
		case core.CapabilityAlarms:
			v.Alarms.Enabled = true
		case core.CapabilityStorage:
			v.Storage.Enabled = true
		case core.CapabilityAnalytics:
			v.Analytics.Enabled = true
		case core.CapabilityOTel:
			v.OTel.Enabled = true
		}
	}
	if m.D2 != nil {
		if v.D2.Enabled, err = m.D2.Enabled(ctx, orgID, projectID); err != nil {
			return nil, err
		}
	}
	v.Valkey = ValkeyView{Status: "none", MemoryLimitMB: m.memoryMB(), Members: 1, MemberStatus: []ValkeyMemberView{}, DeploymentRegions: []string{},
		Mode: core.ValkeySingle, Cells: []ValkeyCellView{}}
	pv, err := os.ProjectValkey(ctx, projectID)
	switch {
	case errors.Is(err, core.ErrNotFound):
		return v, nil
	case err != nil:
		return nil, err
	}
	at := pv.UpdatedAt
	v.Valkey = ValkeyView{Status: pv.Status, Error: pv.Error, MemoryLimitMB: pv.MemoryLimitMB, UsedBytes: pv.UsedBytes, UpdatedAt: &at,
		Members: 1, MemberStatus: []ValkeyMemberView{}, DeploymentRegions: []string{}, Mode: pv.Mode, HomeRegion: pv.HomeRegion}
	if v.Valkey.Mode == "" {
		v.Valkey.Mode = core.ValkeySingle
	}
	if t, err := m.target(ctx, os, pv); err == nil {
		v.Valkey.NodeID = t.nodeID
	}
	members, regions, ms, err := m.memberRows(ctx, os, homeCell(pv))
	if err != nil {
		return nil, err
	}
	if members > 0 {
		v.Valkey.Members, v.Valkey.DeploymentRegions, v.Valkey.MemberStatus = members, regions, ms
	}
	if v.Valkey.Cells, err = m.cellViews(ctx, os, pv, v.Valkey); err != nil {
		return nil, err
	}
	if v.Valkey.HomeRegion == "" && len(v.Valkey.Cells) > 0 {
		v.Valkey.HomeRegion = v.Valkey.Cells[0].Region // single: where its node is, when labelled
	}
	return v, nil
}

// memberRows reads a cell's member count, deployment regions and members from its hidden
// service. members is 0 while the service is gone (being deleted).
func (m *Manager) memberRows(ctx context.Context, os store.OrgStore, c *cell) (members int, regions []string, rows []ValkeyMemberView, err error) {
	rows, regions = []ValkeyMemberView{}, []string{}
	svc, err := os.Service(ctx, c.ServiceID)
	if errors.Is(err, core.ErrNotFound) {
		return 0, regions, rows, nil // being deleted
	}
	if err != nil {
		return 0, nil, nil, err
	}
	members = max(svc.Replicas, 1)
	if svc.DeploymentRegions != nil {
		regions = slices.Clone(svc.DeploymentRegions)
	}
	env, err := prodEnv(ctx, os, c.ProjectID)
	if err != nil {
		return 0, nil, nil, err
	}
	ms, err := os.DBMembers(ctx, svc.ID, env.ID)
	if err != nil {
		return 0, nil, nil, err
	}
	insts, err := os.ServiceInstances(ctx, svc.ID, env.ID)
	if err != nil {
		return 0, nil, nil, err
	}
	running := map[int]bool{}
	for _, i := range insts {
		if i.Member != databases.ProxyMember && i.State == core.InstanceHealthy && i.ContainerID != "" {
			running[i.Member] = true
		}
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].Ordinal < ms[j].Ordinal })
	for _, mb := range ms {
		rows = append(rows, ValkeyMemberView{Ordinal: mb.Ordinal, Role: mb.Role, NodeID: mb.NodeID, Running: running[mb.Ordinal]})
	}
	return members, regions, rows, nil
}

// Change is what a Set did (audit meta; no secrets).
type Change struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// Valkey: "provisioning" when this started the project's Valkey, "deleting" when it
	// started deleting it, "" otherwise.
	Valkey string `json:"valkey,omitempty"`
}

// Set turns one capability on or off. Turning off the last of kv, queues and alarms deletes the
// project's Valkey and its data, so confirm must equal the project's name (ErrConfirm).
func (m *Manager) Set(ctx context.Context, orgID, projectID, name string, enabled bool, confirm, by string) (*View, *Change, error) {
	if name == core.CapabilityStorage || !slices.Contains(core.Capabilities, name) {
		return nil, nil, errUnknown
	}
	unlock := m.lock(projectID)
	defer unlock()
	os := m.Store.Org(orgID)
	p, err := os.Project(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	if p.Deleting {
		return nil, nil, fmt.Errorf("project %s is being deleted: %w", p.ID, core.ErrNotFound)
	}
	caps, err := os.ProjectCapabilities(ctx, p.ID)
	if err != nil {
		return nil, nil, err
	}
	ch := &Change{Name: name, Enabled: enabled}
	pv, err := os.ProjectValkey(ctx, p.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, nil, err
	}
	if enabled {
		if name == core.CapabilityOTel && m.OTelAvailable != nil && !m.OTelAvailable(ctx) {
			return nil, nil, &Error{Status: http.StatusConflict, Code: "plugin_disabled",
				Message: "Enable the OpenTelemetry plugin in Plugins before turning it on for a project."}
		}
		if core.ValkeyBacked(name) && pv != nil && pv.Status == store.ValkeyDeleting {
			return nil, nil, errDeleting
		}
		if err := os.SetProjectCapability(ctx, p.ID, name, true, by, m.now()); err != nil {
			return nil, nil, err
		}
		if core.ValkeyBacked(name) {
			switch {
			case pv == nil:
				if err := m.provision(ctx, orgID, p, by); err != nil {
					// Nothing runs without the Valkey: undo the switch.
					if !slices.Contains(caps, name) {
						_ = os.SetProjectCapability(context.WithoutCancel(ctx), p.ID, name, false, by, m.now())
					}
					return nil, nil, err
				}
				ch.Valkey = store.ValkeyProvisioning
			case pv.Status == store.ValkeyFailed:
				if err := m.redeploy(ctx, orgID, homeCell(pv), by); err != nil {
					return nil, nil, err
				}
				ch.Valkey = store.ValkeyProvisioning
			}
			// A regional project's failed cells are retried the same way ("turn it on again").
			if pv != nil && pv.Mode == core.ValkeyRegional && pv.Status != store.ValkeyDeleting {
				if err := m.retryCells(ctx, orgID, pv, by); err != nil {
					return nil, nil, err
				}
			}
		}
	} else {
		if name == core.CapabilityAnalytics {
			inUse, err := analyticsInUse(ctx, os, p.ID)
			if err != nil {
				return nil, nil, err
			}
			if inUse {
				return nil, nil, errAnalyticsInUse
			}
		}
		was := slices.Contains(caps, name)
		lastBacked := false
		if core.ValkeyBacked(name) && was && pv != nil {
			lastBacked = true
			for _, c := range caps {
				if c != name && core.ValkeyBacked(c) {
					lastBacked = false
				}
			}
		}
		if lastBacked && confirm != p.Name {
			return nil, nil, ErrConfirm
		}
		if err := os.SetProjectCapability(ctx, p.ID, name, false, by, m.now()); err != nil {
			return nil, nil, err
		}
		if lastBacked && pv.Status != store.ValkeyDeleting {
			if err := os.SetProjectValkeyStatus(ctx, p.ID, pv.ServiceID, nil, store.ValkeyDeleting, "", m.now()); err != nil {
				return nil, nil, err
			}
			// The cells go with it: the teardown deletes their services before any row.
			cells, err := os.ProjectValkeyCells(ctx, p.ID)
			if err != nil {
				return nil, nil, err
			}
			for _, c := range cells {
				if err := os.SetProjectValkeyCellStatus(ctx, p.ID, c.Region, c.ServiceID, nil, store.ValkeyDeleting, "", m.now()); err != nil {
					return nil, nil, err
				}
			}
			ch.Valkey = store.ValkeyDeleting
			m.startTeardown(orgID, p.ID, pv.ServiceID)
		}
	}
	m.pushProject(ctx, orgID, p.ID)
	if name == core.CapabilityOTel && m.OnOTelChanged != nil {
		m.OnOTelChanged(orgID)
	}
	v, err := m.Get(ctx, orgID, p.ID)
	return v, ch, err
}

// analyticsInUse reports whether any service of the project has an analytics binding.
func analyticsInUse(ctx context.Context, os store.OrgStore, projectID string) (bool, error) {
	bindings, err := os.AnalyticsBindings(ctx)
	if err != nil || len(bindings) == 0 {
		return false, err
	}
	services, err := os.Services(ctx, projectID)
	if err != nil {
		return false, err
	}
	inProject := make(map[string]bool, len(services))
	for _, svc := range services {
		inProject[svc.ID] = true
	}
	for _, b := range bindings {
		if inProject[b.ServiceID] {
			return true, nil
		}
	}
	return false, nil
}

// pushProject tells the agents about every environment of the project (kv on or off, a new
// backend): their KV proxies and /v1/kv follow at once.
func (m *Manager) pushProject(ctx context.Context, orgID, projectID string) {
	if m.Push == nil {
		return
	}
	envs, err := m.Store.Org(orgID).Environments(ctx, projectID)
	if err != nil {
		m.log().Warn("kv push", "project", projectID, "err", err)
		return
	}
	for _, e := range envs {
		m.Push.EnvChanged(orgID, e.ID)
	}
}
