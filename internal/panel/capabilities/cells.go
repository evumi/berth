package capabilities

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// Regional Valkey cells (docs/proposals/regional-platform-services.md §2, ARCHITECTURE
// "Regional Valkey cells"). A project's Valkey is one cell in mode single. In mode regional it
// is several independent Valkeys, one per region: the project's original Valkey is the home cell
// (the project_valkeys row) and every other region has its own hidden service (a
// project_valkey_cells row) pinned to that region through deployment_regions. Cells never
// replicate; the environments' ACL users are one user and password applied to every cell.

var errNoCell = &Error{Status: http.StatusNotFound, Code: "not_found", Message: "the project's KV store has no cell in that region"}

func conflict(msg string) *Error {
	return &Error{Status: http.StatusConflict, Code: "conflict", Message: msg}
}

// cell is one Valkey of a project. The embedded row is the project's row projected onto the
// cell: ServiceID, Status, Error, MemoryLimitMB and UsedBytes are the cell's own, so everything
// written for a ProjectValkey (target, the readiness probe, the user fingerprint) works on a
// cell unchanged.
type cell struct {
	*store.ProjectValkey
	Region string // "" for the home cell of a project that was never regional
	Home   bool
}

func homeCell(pv *store.ProjectValkey) *cell {
	return &cell{ProjectValkey: pv, Region: pv.HomeRegion, Home: true}
}

func projectCell(pv *store.ProjectValkey, c *store.ProjectValkeyCell) *cell {
	p := *pv
	p.ServiceID, p.Status, p.Error, p.MemoryLimitMB, p.UsedBytes, p.UpdatedAt = c.ServiceID, c.Status, c.Error, c.MemoryLimitMB, c.UsedBytes, c.UpdatedAt
	return &cell{ProjectValkey: &p, Region: c.Region}
}

// key names the cell in the manager's maps: the project id for the home cell (as before cells
// existed), project/region for the others.
func (c *cell) key() string {
	if c.Home {
		return c.ProjectID
	}
	return c.ProjectID + "/" + c.Region
}

// suffix is appended to a deployment message to say which cell it is for.
func (c *cell) suffix() string {
	if c.Region == "" {
		return ""
	}
	return " in region " + c.Region
}

// cells lists the project's cells, the home cell first, then the others by region.
func (m *Manager) cells(ctx context.Context, os store.OrgStore, pv *store.ProjectValkey) ([]*cell, error) {
	rows, err := os.ProjectValkeyCells(ctx, pv.ProjectID)
	if err != nil {
		return nil, err
	}
	out := []*cell{homeCell(pv)}
	for i := range rows {
		out = append(out, projectCell(pv, &rows[i]))
	}
	return out, nil
}

// cellOf finds the cell in region: "" or the home region is the home cell. A project that is not
// regional has the home cell only.
func (m *Manager) cellOf(ctx context.Context, os store.OrgStore, pv *store.ProjectValkey, region string) (*cell, error) {
	if region == "" || region == pv.HomeRegion {
		return homeCell(pv), nil
	}
	if pv.Mode != core.ValkeyRegional {
		return nil, errNoCell
	}
	c, err := os.ProjectValkeyCell(ctx, pv.ProjectID, region)
	if errors.Is(err, core.ErrNotFound) {
		return nil, errNoCell
	}
	if err != nil {
		return nil, err
	}
	return projectCell(pv, c), nil
}

// cellOfService finds the cell a hidden service runs (core.ErrNotFound for none).
func (m *Manager) cellOfService(ctx context.Context, os store.OrgStore, pv *store.ProjectValkey, serviceID string) (*cell, error) {
	if pv.ServiceID == serviceID {
		return homeCell(pv), nil
	}
	rows, err := os.ProjectValkeyCells(ctx, pv.ProjectID)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].ServiceID == serviceID {
			return projectCell(pv, &rows[i]), nil
		}
	}
	return nil, core.ErrNotFound
}

// setStatus writes the cell's status with the store's compare-and-set (from, when non-empty,
// must contain the stored status).
func (m *Manager) setStatus(ctx context.Context, os store.OrgStore, c *cell, from []string, status, msg string) error {
	if c.Home {
		return os.SetProjectValkeyStatus(ctx, c.ProjectID, c.ServiceID, from, status, msg, m.now())
	}
	return os.SetProjectValkeyCellStatus(ctx, c.ProjectID, c.Region, c.ServiceID, from, status, msg, m.now())
}

func (m *Manager) setUsage(ctx context.Context, os store.OrgStore, c *cell, used int64) error {
	if c.Home {
		return os.SetProjectValkeyUsage(ctx, c.ProjectID, used, m.now())
	}
	return os.SetProjectValkeyCellUsage(ctx, c.ProjectID, c.Region, used, m.now())
}

// applyNewUser applies a new environment's ACL user to every ready cell that takes it (best
// effort, like the single-cell case: the reconcile retries what failed).
func (m *Manager) applyNewUser(ctx context.Context, os store.OrgStore, pv *store.ProjectValkey, envID string) {
	cells, err := m.cells(ctx, os, pv)
	if err != nil {
		m.log().Warn("valkey user", "environment", envID, "err", err)
		return
	}
	for _, c := range cells {
		if c.Status != store.ValkeyReady {
			continue
		}
		t, err := m.target(ctx, os, c.ProjectValkey)
		if err != nil {
			continue
		}
		if _, err := m.applyUsers(ctx, os, c, t); err != nil {
			m.log().Warn("valkey user", "environment", envID, "region", c.Region, "err", err)
		}
	}
}

// retryCells retries every failed cell other than home (the home cell has its own retry).
func (m *Manager) retryCells(ctx context.Context, orgID string, pv *store.ProjectValkey, by string) error {
	os := m.Store.Org(orgID)
	rows, err := os.ProjectValkeyCells(ctx, pv.ProjectID)
	if err != nil {
		return err
	}
	for i := range rows {
		if rows[i].Status == store.ValkeyFailed {
			if err := m.redeploy(ctx, orgID, projectCell(pv, &rows[i]), by); err != nil {
				return err
			}
		}
	}
	return nil
}

// ModeInput is PUT .../capabilities/valkey/mode.
type ModeInput struct {
	Mode core.ValkeyMode
	// Regions is the ordered region list of a regional KV store (home included; the order is the
	// fallback order of a node whose region has no cell).
	Regions []string
	// MembersPerCell is the member count (1, 3 or 5) of each cell this call creates (0: one).
	// Existing cells keep theirs; change one with SetMembers.
	MembersPerCell int
	// Confirm must be the project's name when the change deletes data: going back to single, or
	// dropping a region.
	Confirm string
}

// ModeChange is what SetMode did (audit meta; no secrets).
type ModeChange struct {
	Mode       core.ValkeyMode
	Previous   core.ValkeyMode
	HomeRegion string
	Regions    []string
	Added      []string // regions whose cell was created
	Removed    []string // regions whose cell is being deleted
}

var errConfirmCells = &Error{Status: http.StatusUnprocessableEntity, Code: "confirm_required",
	Message: "This deletes the KV data of the regions being removed. Confirm with the project name."}

func regionsErr(msg string) *Error {
	return &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Field: "regions", Message: msg}
}

func (m *Manager) maxRegions() int {
	if m.MaxRegions != 0 {
		return min(max(m.MaxRegions, 0), core.MaxValkeyCells)
	}
	return core.MaxValkeyCells
}

// regionWorkers counts the workers that can run a cell in each node region.
func (m *Manager) regionWorkers(ctx context.Context) (map[string]int, error) {
	if m.RegionWorkers != nil {
		return m.RegionWorkers(ctx)
	}
	nodes, err := m.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, n := range nodes {
		if n.Region != "" && n.Worker && n.Status == core.NodeOnline {
			out[n.Region]++
		}
	}
	return out, nil
}

// homeRegion is the region the home cell runs in: the recorded one, else the region of the node
// its primary runs on.
func (m *Manager) homeRegion(ctx context.Context, os store.OrgStore, pv *store.ProjectValkey) (string, error) {
	if pv.HomeRegion != "" {
		return pv.HomeRegion, nil
	}
	t, err := m.target(ctx, os, pv)
	if err != nil {
		return "", conflict("the KV store is not running; wait until it is ready before making it regional")
	}
	n, err := m.Store.System().Node(ctx, t.nodeID)
	if err != nil {
		return "", err
	}
	if n.Region == "" {
		return "", conflict("the node running the KV store has no region label; give the node a region first, then make the KV store regional")
	}
	return n.Region, nil
}

// SetMode switches the project's Valkey between one Valkey (single) and one per region
// (regional), asynchronously: new cells start provisioning and become ready on their own, and a
// failed one is retried by calling SetMode again with the same regions. The existing Valkey is
// the home cell and keeps its data and the alarms; a new cell starts empty. Calling it with the
// current regions changes nothing (it retries failed cells); a longer list adds cells, a shorter
// one drops cells with their data (confirm). Going back to single deletes every other cell.
func (m *Manager) SetMode(ctx context.Context, orgID, projectID string, in ModeInput, by string) (*ModeChange, error) {
	if !in.Mode.Valid() {
		return nil, &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Field: "mode", Message: "mode must be single or regional"}
	}
	unlock := m.lock(projectID)
	defer unlock()
	os := m.Store.Org(orgID)
	p, err := os.Project(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if p.Deleting {
		return nil, fmt.Errorf("project %s is being deleted: %w", p.ID, core.ErrNotFound)
	}
	pv, err := os.ProjectValkey(ctx, projectID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, conflict("the project has no KV store; turn on KV, queues or alarms first")
	}
	if err != nil {
		return nil, err
	}
	if pv.Status == store.ValkeyDeleting {
		return nil, errDeleting
	}
	if in.Mode == core.ValkeySingle {
		return m.toSingle(ctx, orgID, p, pv, in)
	}
	return m.toRegional(ctx, orgID, p, pv, in, by)
}

func (m *Manager) toSingle(ctx context.Context, orgID string, p *core.Project, pv *store.ProjectValkey, in ModeInput) (*ModeChange, error) {
	os := m.Store.Org(orgID)
	rows, err := os.ProjectValkeyCells(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	ch := &ModeChange{Mode: core.ValkeySingle, Previous: pv.Mode, HomeRegion: pv.HomeRegion, Regions: []string{}}
	if ch.Previous == "" {
		ch.Previous = core.ValkeySingle
	}
	if pv.Mode != core.ValkeyRegional && len(rows) == 0 {
		return ch, nil // already single
	}
	if len(rows) > 0 && in.Confirm != p.Name {
		return nil, errConfirmCells
	}
	err = m.Store.Tx(ctx, func(st store.Store) error {
		os := st.Org(orgID)
		// The mode flips first, so agents are sent the home backend before any cell goes away.
		if err := os.SetProjectValkeyMode(ctx, p.ID, core.ValkeySingle, "", nil, m.now()); err != nil {
			return err
		}
		for _, c := range rows {
			if c.Status != store.ValkeyDeleting {
				if err := os.SetProjectValkeyCellStatus(ctx, p.ID, c.Region, c.ServiceID, nil, store.ValkeyDeleting, "", m.now()); err != nil {
					return err
				}
			}
			ch.Removed = append(ch.Removed, c.Region)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.pushProject(ctx, orgID, p.ID)
	for _, c := range rows {
		m.startCellTeardown(orgID, p.ID, c.Region, c.ServiceID)
	}
	return ch, nil
}

func (m *Manager) toRegional(ctx context.Context, orgID string, p *core.Project, pv *store.ProjectValkey, in ModeInput, by string) (*ModeChange, error) {
	os := m.Store.Org(orgID)
	if m.maxRegions() < 2 {
		return nil, conflict("regional KV stores are turned off on this panel")
	}
	regions, err := core.NormalizeValkeyRegions(in.Regions)
	if err != nil {
		var re *core.RegionError
		if errors.As(err, &re) {
			return nil, regionsErr(re.Msg)
		}
		return nil, err
	}
	if len(regions) > m.maxRegions() {
		return nil, regionsErr(fmt.Sprintf("at most %d regions on this panel", m.maxRegions()))
	}
	members := in.MembersPerCell
	if members == 0 {
		members = 1
	}
	if !ValidMembers(members) {
		return nil, &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Field: "members_per_cell",
			Message: "members_per_cell must be 1, 3 or 5: an odd count lets a primary cut off from its replicas stop accepting writes"}
	}
	if pv.Mode != core.ValkeyRegional && pv.Status != store.ValkeyReady {
		return nil, conflict("the KV store is not ready; wait until it is, then make it regional")
	}
	home, err := m.homeRegion(ctx, os, pv)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(regions, home) {
		return nil, conflict(fmt.Sprintf("the existing KV store runs in region %s and its data does not move: include %s in regions", home, home))
	}
	rows, err := os.ProjectValkeyCells(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	have := map[string]store.ProjectValkeyCell{}
	for _, c := range rows {
		have[c.Region] = c
	}
	var add, remove, retry []string
	for _, r := range regions {
		c, ok := have[r]
		switch {
		case r == home:
		case !ok:
			add = append(add, r)
		case c.Status == store.ValkeyDeleting:
			return nil, errDeleting
		case c.Status == store.ValkeyFailed:
			retry = append(retry, r)
		}
	}
	for _, c := range rows {
		if !slices.Contains(regions, c.Region) && c.Status != store.ValkeyDeleting {
			remove = append(remove, c.Region)
		}
	}
	if len(remove) > 0 && in.Confirm != p.Name {
		return nil, errConfirmCells
	}
	if len(add) > 0 {
		workers, err := m.regionWorkers(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range add {
			if workers[r] < 1 {
				return nil, conflict(fmt.Sprintf("no schedulable worker in region %s: label an online worker node with it first", r))
			}
		}
	}
	ch := &ModeChange{Mode: core.ValkeyRegional, Previous: pv.Mode, HomeRegion: home, Regions: regions, Added: add, Removed: remove}
	if ch.Previous == "" {
		ch.Previous = core.ValkeySingle
	}
	queued := false
	err = m.Store.Tx(ctx, func(st store.Store) error {
		os := st.Org(orgID)
		if pv.Mode != core.ValkeyRegional || pv.HomeRegion != home || !slices.Equal(pv.Regions, regions) {
			if err := os.SetProjectValkeyMode(ctx, p.ID, core.ValkeyRegional, home, regions, m.now()); err != nil {
				return err
			}
		}
		for _, r := range add {
			svc := m.cellSpec(p.ID, pv.MemoryLimitMB, members, r)
			if err := os.CreateService(ctx, svc); err != nil {
				return err
			}
			if err := os.UpsertProjectValkeyCell(ctx, &store.ProjectValkeyCell{ProjectID: p.ID, Region: r, ServiceID: svc.ID,
				MemoryLimitMB: pv.MemoryLimitMB, CreatedAt: m.now()}); err != nil {
				return err
			}
			if err := os.SetBackupSchedule(ctx, svc.ID, databases.BuiltinBackupHour); err != nil {
				return err
			}
			if _, err := m.queue(ctx, os, p.ID, svc.ID, by, "Deployment queued: the project's KV store is being created in region "+r); err != nil {
				return err
			}
			queued = true
		}
		for _, r := range remove {
			c := have[r]
			if err := os.SetProjectValkeyCellStatus(ctx, p.ID, r, c.ServiceID, nil, store.ValkeyDeleting, "", m.now()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, r := range retry {
		c := have[r]
		if err := m.redeploy(ctx, orgID, projectCell(pv, &c), by); err != nil {
			return nil, err
		}
	}
	if queued && m.Deploys != nil {
		m.Deploys.Kick()
	}
	m.pushProject(ctx, orgID, p.ID)
	for _, r := range remove {
		m.startCellTeardown(orgID, p.ID, r, have[r].ServiceID)
	}
	return ch, nil
}

// ValkeyCellView is one cell of the project's Valkey as the API shows it. Cells[0] of a single
// project is the home cell and mirrors the top-level ValkeyView fields.
type ValkeyCellView struct {
	Region        string             `json:"region"` // "" while the home region is unknown
	Home          bool               `json:"home"`
	Status        string             `json:"status"` // provisioning | ready | failed | deleting
	Error         string             `json:"error"`
	MemoryLimitMB int                `json:"memory_limit_mb"`
	UsedBytes     int64              `json:"used_bytes"`
	NodeID        string             `json:"node_id"`  // the primary's
	NodeIDs       []string           `json:"node_ids"` // every node that runs a member
	Members       int                `json:"members"`
	MemberStatus  []ValkeyMemberView `json:"member_status"`
	UpdatedAt     *time.Time         `json:"updated_at"`
}

// cellView fills the view of one cell (the member rows of its hidden service).
func (m *Manager) cellView(ctx context.Context, os store.OrgStore, c *cell) (ValkeyCellView, error) {
	at := c.UpdatedAt
	v := ValkeyCellView{Region: c.Region, Home: c.Home, Status: c.Status, Error: c.Error, MemoryLimitMB: c.MemoryLimitMB, UsedBytes: c.UsedBytes,
		Members: 1, MemberStatus: []ValkeyMemberView{}, NodeIDs: []string{}, UpdatedAt: &at}
	if t, err := m.target(ctx, os, c.ProjectValkey); err == nil {
		v.NodeID = t.nodeID
	}
	n, _, ms, err := m.memberRows(ctx, os, c)
	if err != nil {
		return v, err
	}
	if n > 0 {
		v.Members = n
	}
	v.MemberStatus = ms
	for _, mb := range ms {
		if mb.NodeID != "" && !slices.Contains(v.NodeIDs, mb.NodeID) {
			v.NodeIDs = append(v.NodeIDs, mb.NodeID)
		}
	}
	sort.Strings(v.NodeIDs)
	return v, nil
}

// cellViews lists the cells the API shows, home first.
func (m *Manager) cellViews(ctx context.Context, os store.OrgStore, pv *store.ProjectValkey, home ValkeyView) ([]ValkeyCellView, error) {
	h := ValkeyCellView{Region: pv.HomeRegion, Home: true, Status: home.Status, Error: home.Error, MemoryLimitMB: home.MemoryLimitMB, UsedBytes: home.UsedBytes,
		NodeID: home.NodeID, Members: home.Members, MemberStatus: home.MemberStatus, UpdatedAt: home.UpdatedAt, NodeIDs: []string{}}
	for _, mb := range home.MemberStatus {
		if mb.NodeID != "" && !slices.Contains(h.NodeIDs, mb.NodeID) {
			h.NodeIDs = append(h.NodeIDs, mb.NodeID)
		}
	}
	sort.Strings(h.NodeIDs)
	if h.Region == "" {
		// A project that was never regional: show the region its node is in, when it has one.
		if t, err := m.target(ctx, os, pv); err == nil {
			if n, err := m.Store.System().Node(ctx, t.nodeID); err == nil {
				h.Region = n.Region
			}
		}
	}
	out := []ValkeyCellView{h}
	rows, err := os.ProjectValkeyCells(ctx, pv.ProjectID)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		v, err := m.cellView(ctx, os, projectCell(pv, &rows[i]))
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// CellRoute is how agents reach one ready cell: what EnvKV and EnvQueues carry for the node's
// cell, ready for the per-node push (docs/proposals/regional-platform-services.md §2.5).
type CellRoute struct {
	Region      string
	Home        bool
	Backend     string
	ReplicaAcks int32
	// Members and Probe are what EnvKV.members/probe carry: set only when the agents follow the
	// primary themselves (several members, no proxy).
	Members []*agentpb.DatabaseBackend
	Probe   *agentpb.RedisProbe
	// ReadMembers is every running member of the cell, the primary first, each with its node's
	// region: the candidates of EnvKV.read_members (a single project with members in several
	// regions has them too).
	ReadMembers []*agentpb.DatabaseBackend
}

// CellRoutes is the project's ready cells and how a node picks among them.
type CellRoutes struct {
	Mode  core.ValkeyMode
	Home  string      // the home cell's region ("" while unknown)
	Order []string    // the owner's region list (empty while single)
	Cells []CellRoute // ready cells only, the home cell first
}

// Pick is the cell a node in nodeRegion uses (nil when no cell is ready): its own region's, else
// the first region of the project's order that has one, else home; a single project has one.
func (r *CellRoutes) Pick(nodeRegion string) *CellRoute {
	if r == nil || len(r.Cells) == 0 {
		return nil
	}
	if r.Mode != core.ValkeyRegional {
		return &r.Cells[0]
	}
	regions := make([]string, len(r.Cells))
	for i, c := range r.Cells {
		regions[i] = c.Region
	}
	want := core.ValkeyCellRegion(nodeRegion, r.Order, regions, r.Home)
	for i := range r.Cells {
		if r.Cells[i].Region == want {
			return &r.Cells[i]
		}
	}
	return &r.Cells[0]
}

// HomeRoute is the home cell's route (nil while it is not ready): where the alarms live.
func (r *CellRoutes) HomeRoute() *CellRoute {
	if r != nil && len(r.Cells) > 0 && r.Cells[0].Home {
		return &r.Cells[0]
	}
	return nil
}

// CellRoutes returns the routes of the project's ready cells. A cell that is not ready, or has no
// healthy member, is left out, so a node falls back to the next one in the project's order. The
// project must have kv, queues or alarms on; ErrNotReady when it has no Valkey row.
func (m *Manager) CellRoutes(ctx context.Context, orgID, projectID string) (*CellRoutes, error) {
	os := m.Store.Org(orgID)
	pv, err := os.ProjectValkey(ctx, projectID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, ErrNotReady
	}
	if err != nil {
		return nil, err
	}
	cells, err := m.cells(ctx, os, pv)
	if err != nil {
		return nil, err
	}
	out := &CellRoutes{Mode: pv.Mode, Home: pv.HomeRegion, Order: slices.Clone(pv.Regions)}
	if out.Mode == "" {
		out.Mode = core.ValkeySingle
	}
	if out.Mode != core.ValkeyRegional {
		cells = cells[:1] // cells of a single project are being torn down
	}
	for _, c := range cells {
		if c.Status != store.ValkeyReady {
			continue
		}
		t, err := m.target(ctx, os, c.ProjectValkey)
		if err != nil {
			continue
		}
		r := CellRoute{Region: c.Region, Home: c.Home, Backend: t.backend, ReplicaAcks: int32(t.acks)}
		r.Members, r.Probe = m.forwarderProbe(ctx, os, c.ProjectValkey, t)
		for _, mb := range t.members {
			if mb.addr == "" {
				continue
			}
			b := &agentpb.DatabaseBackend{Addr: mb.addr, NodeId: mb.nodeID}
			if n, err := m.Store.System().Node(ctx, mb.nodeID); err == nil {
				b.Region = n.Region
			}
			r.ReadMembers = append(r.ReadMembers, b)
		}
		out.Cells = append(out.Cells, r)
	}
	return out, nil
}
