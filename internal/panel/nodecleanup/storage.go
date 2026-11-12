package nodecleanup

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// The Storage page (System settings → Storage): per-node disk use from the agents'
// StorageReport, and cleanup through StorageCleanup with the node cleanup protection lists.

// storageTTL: reports are served from memory this long. The agent caches 30 s as well, so an
// open page costs one Docker disk usage walk per node and minute at most.
const storageTTL = time.Minute

// storageFreshMin: a forced refresh within this time of the last measurement is answered from
// the cache, so repeated clicks cannot keep every node walking its volumes.
const storageFreshMin = 10 * time.Second

type StorageCategory struct {
	Kind             string `json:"kind"`
	Bytes            int64  `json:"bytes"`
	ReclaimableBytes int64  `json:"reclaimable_bytes"`
	Count            int32  `json:"count"`
}

// ServiceUsage is one service's storage, summed over nodes. Names are resolved by the caller
// through the org-scoped store.
type ServiceUsage struct {
	OrgID             string   `json:"org_id"`
	ServiceID         string   `json:"service_id"`
	Nodes             []string `json:"nodes"`
	ImageBytes        int64    `json:"image_bytes"`
	VolumeBytes       int64    `json:"volume_bytes"`
	LogBytes          int64    `json:"log_bytes"`
	ContainerBytes    int64    `json:"container_bytes"`
	ReclaimableBytes  int64    `json:"reclaimable_bytes"`
	OrphanVolumeBytes int64    `json:"orphan_volume_bytes"`
}

func (s ServiceUsage) Total() int64 {
	return s.ImageBytes + s.VolumeBytes + s.LogBytes + s.ContainerBytes
}

type NodeStorage struct {
	NodeID         string            `json:"node_id"`
	Status         string            `json:"status"` // ok | offline | agent_too_old | failed
	Error          string            `json:"error,omitempty"`
	MeasuredAt     time.Time         `json:"measured_at"`
	DiskPath       string            `json:"disk_path"`
	DiskTotalBytes int64             `json:"disk_total_bytes"`
	DiskUsedBytes  int64             `json:"disk_used_bytes"`
	DiskFreeBytes  int64             `json:"disk_free_bytes"`
	Categories     []StorageCategory `json:"categories"`
	OrphanVolumes  []OrphanVolume    `json:"orphan_volumes"`
	Warnings       []string          `json:"warnings"`
	// Refreshing: a measurement runs in the background; status "measuring" until a node's
	// first one finishes.
	Refreshing bool `json:"refreshing"`
	// RefreshError: the last refresh failed; the numbers are the previous measurement's. The
	// node is not measured again for a minute unless a refresh is forced.
	RefreshError string `json:"refresh_error,omitempty"`
	services     []ServiceUsage
}

type StorageSchedule struct {
	Enabled  bool   `json:"enabled"`
	Weekdays []int  `json:"weekdays"`
	Hour     int    `json:"hour"`
	Minute   int    `json:"minute"`
	Timezone string `json:"timezone"`
}

type StorageView struct {
	Nodes           []NodeStorage   `json:"nodes"`
	Services        []ServiceUsage  `json:"services"`
	LogDays         int             `json:"log_days"`
	LogMB           int             `json:"log_mb"`
	KeepDeployments int             `json:"keep_deployments"`
	Schedule        StorageSchedule `json:"schedule"`
	Running         bool            `json:"running"`
}

type storageCache struct {
	mu       sync.Mutex
	nodes    map[string]NodeStorage // last good report per node
	failed   map[string]storageFailure
	gen      map[string]uint64 // bumped by forgetStorage
	inflight map[string][]chan NodeStorage
}

// storageFailure is a node's last failed measurement; it holds re-measuring off for a TTL.
type storageFailure struct {
	at time.Time
	r  NodeStorage
}

// protection is what every storage command carries: images and volume prefixes that must
// survive. A failed lookup refuses the command instead of sending incomplete lists.
func (m *Manager) protection(ctx context.Context, s Settings) ([]string, []string, error) {
	images, err := m.cfg.Store.RetainedImages(ctx, s.KeepDeployments)
	if err != nil {
		return nil, nil, fmt.Errorf("cleanup protection lists: %w", err)
	}
	scopes, err := m.cfg.Store.VolumeScopes(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("cleanup protection lists: %w", err)
	}
	return images, prefixes(scopes), nil
}

// Storage reports every node's disk use. fresh measures again (at most every ten seconds).
func (m *Manager) Storage(ctx context.Context, fresh bool) (*StorageView, error) {
	s, err := m.settings(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := m.cfg.Store.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	images, known, err := m.protection(ctx, s)
	if err != nil {
		return nil, err
	}
	req := &agentpb.StorageReport{KeepImages: images, KnownVolumePrefixes: known, BuildCacheKeepBytes: s.BuildCacheKeepGB << 30,
		LogMaxAgeSeconds: int64(s.LogDays) * 24 * 60 * 60, LogMaxBytes: int64(s.LogMB) << 20, Fresh: fresh}
	out := make([]NodeStorage, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = m.nodeStorage(ctx, n.ID, req)
		}()
	}
	wg.Wait()
	m.mu.Lock()
	running := m.running
	m.mu.Unlock()
	v := &StorageView{Nodes: out, Services: []ServiceUsage{}, LogDays: s.LogDays, LogMB: s.LogMB, KeepDeployments: s.KeepDeployments, Running: running,
		Schedule: StorageSchedule{Enabled: s.Enabled, Weekdays: s.Weekdays, Hour: s.Hour, Minute: s.Minute, Timezone: m.cfg.Location.String()}}
	byKey := map[string]*ServiceUsage{}
	for _, n := range out {
		for _, su := range n.services {
			k := su.OrgID + "/" + su.ServiceID
			agg := byKey[k]
			if agg == nil {
				agg = &ServiceUsage{OrgID: su.OrgID, ServiceID: su.ServiceID, Nodes: []string{}}
				byKey[k] = agg
			}
			agg.Nodes = append(agg.Nodes, n.NodeID)
			agg.ImageBytes += su.ImageBytes
			agg.VolumeBytes += su.VolumeBytes
			agg.LogBytes += su.LogBytes
			agg.ContainerBytes += su.ContainerBytes
			agg.ReclaimableBytes += su.ReclaimableBytes
			agg.OrphanVolumeBytes += su.OrphanVolumeBytes
		}
	}
	for _, su := range byKey {
		v.Services = append(v.Services, *su)
	}
	sort.Slice(v.Services, func(i, j int) bool {
		if a, b := v.Services[i].Total(), v.Services[j].Total(); a != b {
			return a > b
		}
		return v.Services[i].OrgID+v.Services[i].ServiceID < v.Services[j].OrgID+v.Services[j].ServiceID
	})
	sort.Slice(v.Nodes, func(i, j int) bool { return v.Nodes[i].NodeID < v.Nodes[j].NodeID })
	return v, nil
}

// storageWait is how long a request waits for a measurement it started (a node never
// measured, or a forced refresh) before it answers with what it has; the measurement goes on
// in the background and the page polls.
const storageWait = 15 * time.Second

// nodeStorage answers from the cache, refreshing an expired entry in the background. Only a
// node without a usable entry, or a forced refresh, waits (at most storageWait). A failed
// refresh is not retried for storageTTL (unless forced): its error is shown with the last good
// numbers, and nothing is "refreshing" meanwhile, so the page stops polling.
func (m *Manager) nodeStorage(ctx context.Context, node string, req *agentpb.StorageReport) NodeStorage {
	if m.cfg.Agents == nil || !m.cfg.Agents.Connected(node) {
		return NodeStorage{NodeID: node, Status: "offline", Error: "node is offline", Categories: []StorageCategory{}, OrphanVolumes: []OrphanVolume{}, Warnings: []string{}}
	}
	c := &m.storage
	// Deciding and joining (or starting) a measurement under one lock: a measurement that
	// finishes in between must not be followed by a second one that ignores its backoff.
	c.mu.Lock()
	cached, ok := c.nodes[node]
	failure, failed := c.failed[node]
	if ok {
		age := time.Since(cached.MeasuredAt)
		if age < storageFreshMin || !req.GetFresh() && age < storageTTL {
			c.mu.Unlock()
			return cached
		}
	}
	if failed {
		since := time.Since(failure.at)
		if since < storageFreshMin || !req.GetFresh() && since < storageTTL {
			c.mu.Unlock()
			return withFailure(cached, ok, failure.r)
		}
	}
	done, start := c.joinLocked(node)
	c.mu.Unlock()
	if start {
		m.startRefresh(node, req)
	}
	wait := m.storageWait
	if ok && !req.GetFresh() {
		wait = 0 // stale but usable: answer now
	}
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case r := <-done:
			if r.Status != "ok" {
				return withFailure(cached, ok, r)
			}
			return r
		case <-t.C:
		case <-ctx.Done():
		}
	}
	if ok {
		cached.Refreshing = true
		return cached
	}
	return NodeStorage{NodeID: node, Status: "measuring", Refreshing: true, Categories: []StorageCategory{}, OrphanVolumes: []OrphanVolume{}, Warnings: []string{}}
}

// withFailure is the last good entry with the failed refresh's error, or the failure itself
// when there is none.
func withFailure(cached NodeStorage, ok bool, f NodeStorage) NodeStorage {
	if !ok {
		return f
	}
	cached.Refreshing = false
	cached.RefreshError = f.Error
	if cached.RefreshError == "" {
		cached.RefreshError = "storage report failed"
	}
	return cached
}

// joinLocked adds a waiter for the node's measurement; start reports that none runs yet and
// the caller must start it (c.mu held).
func (c *storageCache) joinLocked(node string) (done <-chan NodeStorage, start bool) {
	out := make(chan NodeStorage, 1) // buffered: nobody needs to wait
	if c.inflight == nil {
		c.inflight = map[string][]chan NodeStorage{}
	}
	waiters, running := c.inflight[node]
	c.inflight[node] = append(waiters, out)
	return out, !running
}

// startRefresh measures a node in the background (one at a time per node, see joinLocked) and
// hands the result to every waiter. It always asks the agent for a fresh measurement: the
// agent's own cache may predate a forced refresh this one now serves.
func (m *Manager) startRefresh(node string, req *agentpb.StorageReport) {
	c := &m.storage
	c.mu.Lock()
	gen := c.gen[node]
	c.mu.Unlock()
	finish := func(r NodeStorage) {
		c.mu.Lock()
		waiters := c.inflight[node]
		delete(c.inflight, node)
		c.mu.Unlock()
		for _, w := range waiters {
			w <- r
		}
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		finish(NodeStorage{NodeID: node, Status: "failed", Error: "node cleanup is unavailable", Categories: []StorageCategory{}, OrphanVolumes: []OrphanVolume{}, Warnings: []string{}})
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	req = proto.Clone(req).(*agentpb.StorageReport)
	req.Fresh = true
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(m.ctx, 3*time.Minute)
		r := m.measureNode(ctx, node, req)
		cancel()
		c.mu.Lock()
		// A cleanup since the measurement started (forgetStorage) makes its numbers stale.
		if c.gen[node] == gen {
			if r.Status == "ok" {
				if c.nodes == nil {
					c.nodes = map[string]NodeStorage{}
				}
				c.nodes[node] = r
				delete(c.failed, node)
			} else {
				if c.failed == nil {
					c.failed = map[string]storageFailure{}
				}
				c.failed[node] = storageFailure{at: time.Now(), r: r}
			}
		}
		waiters := c.inflight[node]
		delete(c.inflight, node)
		c.mu.Unlock()
		for _, w := range waiters {
			w <- r
		}
	}()
}

// measureNode asks the agent for a report (refreshStorage caches it).
func (m *Manager) measureNode(ctx context.Context, node string, req *agentpb.StorageReport) NodeStorage {
	r := NodeStorage{NodeID: node, Status: "failed", Categories: []StorageCategory{}, OrphanVolumes: []OrphanVolume{}, Warnings: []string{}}
	res, err := m.cfg.Agents.Send(ctx, node, &agentpb.PanelMessage{RequestId: fmt.Sprintf("storage-%d-%s", time.Now().UnixNano(), node), Cmd: &agentpb.PanelMessage_StorageReport{StorageReport: req}})
	switch {
	case err != nil:
		r.Error = "storage report request failed"
		if errors.Is(err, context.DeadlineExceeded) {
			r.Error = "storage report timed out"
		}
		return r
	case res == nil:
		r.Error = "node returned no storage report"
		return r
	case !res.Ok:
		if tooOld(res.Error) {
			r.Status, r.Error = "agent_too_old", "agent does not support storage reports"
		} else {
			r.Error = "node could not measure its storage"
			if res.Error != "" {
				r.Warnings = append(r.Warnings, res.Error)
			}
		}
		return r
	}
	rep := res.GetStorageReport()
	if rep == nil {
		r.Error = "node returned no storage report"
		return r
	}
	r.Status = "ok"
	r.MeasuredAt = time.Unix(rep.MeasuredAtUnix, 0).UTC()
	r.DiskPath, r.DiskTotalBytes, r.DiskUsedBytes, r.DiskFreeBytes = rep.DiskPath, rep.DiskTotalBytes, rep.DiskUsedBytes, rep.DiskFreeBytes
	for _, c := range rep.Categories {
		if c != nil {
			r.Categories = append(r.Categories, StorageCategory{Kind: c.Kind, Bytes: c.Bytes, ReclaimableBytes: c.ReclaimableBytes, Count: c.Count})
		}
	}
	for _, v := range rep.OrphanVolumes {
		if v != nil {
			r.OrphanVolumes = append(r.OrphanVolumes, OrphanVolume{Name: v.Name, SizeBytes: v.SizeBytes, CreatedAt: v.CreatedAt})
		}
	}
	r.Warnings = append(r.Warnings, rep.Warnings...)
	for _, s := range rep.Services {
		if s != nil && idForm.MatchString(s.OrgId) && idForm.MatchString(s.ServiceId) {
			r.services = append(r.services, ServiceUsage{OrgID: s.OrgId, ServiceID: s.ServiceId, ImageBytes: s.ImageBytes, VolumeBytes: s.VolumeBytes,
				LogBytes: s.LogBytes, ContainerBytes: s.ContainerBytes, ReclaimableBytes: s.ReclaimableBytes, OrphanVolumeBytes: s.OrphanVolumeBytes})
		}
	}
	if r.MeasuredAt.IsZero() || time.Since(r.MeasuredAt) > storageTTL {
		r.MeasuredAt = time.Now().UTC()
	}
	return r
}

// forgetStorage drops a node's entry after a cleanup; the generation makes a measurement
// that started before it discard its result instead of storing pre-cleanup numbers.
func (m *Manager) forgetStorage(node string) {
	c := &m.storage
	c.mu.Lock()
	if c.gen == nil {
		c.gen = map[string]uint64{}
	}
	c.gen[node]++
	delete(c.nodes, node)
	delete(c.failed, node)
	c.mu.Unlock()
}

func tooOld(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "unknown command") || strings.Contains(msg, "unsupported command")
}

var idForm = regexp.MustCompile(`^[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?$`)

// CleanupRequest is one Storage page cleanup: a node (empty: every node) and the steps. With
// OrgID and ServiceID only that service's images and logs are cleaned.
type CleanupRequest struct {
	NodeID     string `json:"node_id"`
	DryRun     bool   `json:"-"` // set by the endpoint (preview or cleanup), never by the body
	Images     bool   `json:"images"`
	BuildCache bool   `json:"build_cache"`
	Logs       bool   `json:"logs"`
	TempDirs   bool   `json:"temp_dirs"`
	OrgID      string `json:"org_id"`
	ServiceID  string `json:"service_id"`
}

func (r CleanupRequest) Validate() error {
	switch {
	case !r.Images && !r.BuildCache && !r.Logs && !r.TempDirs:
		return &InputError{"images", "choose at least one cleanup step"}
	case (r.OrgID == "") != (r.ServiceID == ""):
		return &InputError{"service_id", "org_id and service_id go together"}
	case r.ServiceID != "" && (!idForm.MatchString(r.OrgID) || !idForm.MatchString(r.ServiceID)):
		return &InputError{"service_id", "invalid service"}
	case r.ServiceID != "" && (r.BuildCache || r.TempDirs):
		return &InputError{"build_cache", "build cache and temporary directories are cleaned up for the whole node"}
	}
	return nil
}

type CleanupResult struct {
	NodeID          string   `json:"node_id"`
	Status          string   `json:"status"`
	Error           string   `json:"error,omitempty"`
	Images          int32    `json:"images"`
	ImageBytes      int64    `json:"image_bytes"`
	BuildCacheBytes int64    `json:"build_cache_bytes"`
	LogFiles        int32    `json:"log_files"`
	LogBytes        int64    `json:"log_bytes"`
	TempDirs        int32    `json:"temp_dirs"`
	TempBytes       int64    `json:"temp_bytes"`
	Warnings        []string `json:"warnings"`
}

type CleanupView struct {
	DryRun     bool            `json:"dry_run"`
	TotalBytes int64           `json:"total_bytes"`
	Results    []CleanupResult `json:"results"`
}

// StorageCleanup previews (DryRun) or runs a cleanup. A run shares the node cleanup guard:
// core.ErrConflict while scheduled maintenance or another cleanup runs.
func (m *Manager) StorageCleanup(ctx context.Context, req CleanupRequest) (*CleanupView, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	s, err := m.settings(ctx)
	if err != nil {
		return nil, err
	}
	var nodes []string
	if req.NodeID != "" {
		if _, err := m.cfg.Store.Node(ctx, req.NodeID); err != nil {
			return nil, err
		}
		nodes = []string{req.NodeID}
	} else {
		all, err := m.cfg.Store.ListNodes(ctx)
		if err != nil {
			return nil, err
		}
		for _, n := range all {
			nodes = append(nodes, n.ID)
		}
	}
	if !req.DryRun {
		if err := m.acquire(); err != nil {
			return nil, err
		}
		defer m.release()
	}
	images, known, err := m.protection(ctx, s)
	if err != nil {
		return nil, err
	}
	cmd := &agentpb.StorageCleanup{DryRun: req.DryRun, KeepImages: images, KnownVolumePrefixes: known, Images: req.Images,
		BuildCache: req.BuildCache, BuildCacheKeepBytes: s.BuildCacheKeepGB << 30, TempDirs: req.TempDirs, OrgId: req.OrgID, ServiceId: req.ServiceID}
	if req.Logs {
		cmd.LogMaxAgeSeconds, cmd.LogMaxBytes = int64(s.LogDays)*24*60*60, int64(s.LogMB)<<20
	}
	v := &CleanupView{DryRun: req.DryRun, Results: make([]CleanupResult, len(nodes))}
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v.Results[i] = m.cleanupNode(ctx, n, cmd)
		}()
	}
	wg.Wait()
	for _, r := range v.Results {
		v.TotalBytes += r.ImageBytes + r.BuildCacheBytes + r.LogBytes + r.TempBytes
	}
	return v, nil
}

func (m *Manager) cleanupNode(ctx context.Context, node string, cmd *agentpb.StorageCleanup) CleanupResult {
	r := CleanupResult{NodeID: node, Status: "failed", Warnings: []string{}}
	if m.cfg.Agents == nil || !m.cfg.Agents.Connected(node) {
		r.Status, r.Error = "offline", "node is offline"
		return r
	}
	res, err := m.sendStorage(ctx, node, cmd)
	switch {
	case err != nil:
		r.Error = "storage cleanup request failed"
		if errors.Is(err, context.DeadlineExceeded) {
			r.Error = "storage cleanup timed out"
		}
		return r
	case res == nil:
		r.Error = "node returned no cleanup result"
		return r
	case !res.Ok:
		if tooOld(res.Error) {
			r.Status, r.Error = "agent_too_old", "agent does not support storage cleanup"
		} else {
			r.Error = "node refused cleanup"
			if res.Error != "" {
				r.Warnings = append(r.Warnings, res.Error)
			}
		}
		return r
	}
	c := res.GetStorageCleanup()
	if c == nil {
		r.Error = "node returned no cleanup result"
		return r
	}
	r.Status = "ok"
	r.Images, r.ImageBytes, r.BuildCacheBytes = c.Images, c.ImageBytes, c.BuildCacheBytes
	r.LogFiles, r.LogBytes, r.TempDirs, r.TempBytes = c.LogFiles, c.LogBytes, c.TempDirs, c.TempBytes
	r.Warnings = append(r.Warnings, c.Warnings...)
	return r
}

// sendStorage sends a storage cleanup with the node timeout. A run outlives the HTTP request
// that started it (the agent finishes it anyway) but not the manager.
func (m *Manager) sendStorage(ctx context.Context, node string, cmd *agentpb.StorageCleanup) (*agentpb.CommandResult, error) {
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cfg.NodeTimeout)
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	defer cancel()
	res, err := m.cfg.Agents.Send(callCtx, node, &agentpb.PanelMessage{RequestId: fmt.Sprintf("storage-cleanup-%d-%s", time.Now().UnixNano(), node), Cmd: &agentpb.PanelMessage_StorageCleanup{StorageCleanup: cmd}})
	if !cmd.DryRun {
		m.forgetStorage(node)
	}
	return res, err
}

// VolumeResult is a storage volume deletion (or its preview).
type VolumeResult struct {
	NodeID    string `json:"node_id"`
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
	Removed   bool   `json:"removed"`
	DryRun    bool   `json:"dry_run"`
}

// ErrNotOrphan: the volume is no longer an orphan on the node (a service uses its name again,
// a container mounts it, or it is gone).
var ErrNotOrphan = fmt.Errorf("volume is not an orphan: %w", core.ErrConflict)

// ErrVolumeFailed: the node checked the volume but could not inspect or remove it (Docker
// failed); nothing says it is in use.
var ErrVolumeFailed = errors.New("the node could not delete the volume")

// StorageDeleteVolume deletes one orphan service volume (dryRun: checks it and returns its
// size). Deletion needs confirm to be the exact volume name. The panel refuses names under a
// current service/environment prefix; the agent checks the same against the fresh list, and
// that no container mounts the volume, under its volume lock, and removes it without force.
func (m *Manager) StorageDeleteVolume(ctx context.Context, node, name, confirm string, dryRun bool) (*VolumeResult, error) {
	if !dryRun && name != confirm {
		return nil, &InputError{"confirm", "confirmation must match the volume name"}
	}
	if !volumeName.MatchString(name) {
		return nil, &InputError{"name", "invalid service volume name"}
	}
	if _, err := m.cfg.Store.Node(ctx, node); err != nil {
		return nil, err
	}
	if !dryRun {
		if err := m.acquire(); err != nil {
			return nil, err
		}
		defer m.release()
	}
	scopes, err := m.cfg.Store.VolumeScopes(ctx)
	if err != nil {
		return nil, err
	}
	known := prefixes(scopes)
	for _, p := range known {
		if strings.HasPrefix(name, p) {
			return nil, ErrNotOrphan
		}
	}
	if m.cfg.Agents == nil || !m.cfg.Agents.Connected(node) {
		return nil, ErrUnavailable
	}
	res, err := m.sendStorage(ctx, node, &agentpb.StorageCleanup{DryRun: dryRun, Volume: name, KnownVolumePrefixes: known})
	if err != nil {
		return nil, fmt.Errorf("remove orphan volume: %w", err)
	}
	if res == nil || !res.Ok {
		if res != nil && tooOld(res.Error) {
			return nil, ErrUnavailable
		}
		return nil, core.ErrConflict
	}
	c := res.GetStorageCleanup()
	switch {
	case c == nil:
		return nil, ErrVolumeFailed
	case c.VolumeRefused:
		return nil, ErrNotOrphan
	case c.VolumeRemoved != name:
		m.cfg.Log.Warn("storage volume deletion failed", "node", node, "volume", name, "warnings", c.Warnings)
		return nil, ErrVolumeFailed
	}
	out := &VolumeResult{NodeID: node, Name: name, SizeBytes: c.VolumeBytes, Removed: !dryRun, DryRun: dryRun}
	if !dryRun {
		m.dropReportedOrphan(ctx, node, name)
	}
	return out, nil
}

// dropReportedOrphan keeps the node maintenance result in step with a deletion here.
func (m *Manager) dropReportedOrphan(ctx context.Context, node, name string) {
	r, err := m.result(ctx, node)
	if err != nil {
		return
	}
	kept := make([]OrphanVolume, 0, len(r.OrphanVolumes))
	for _, v := range r.OrphanVolumes {
		if v.Name != name {
			kept = append(kept, v)
		}
	}
	if len(kept) == len(r.OrphanVolumes) {
		return
	}
	r.OrphanVolumes = kept
	if err := m.save(ctx, resultPrefix+node, r); err != nil {
		m.cfg.Log.Error("save node cleanup result", "node", node, "err", err)
	}
}
