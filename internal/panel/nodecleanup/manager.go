// Package nodecleanup schedules platform node maintenance and retains its latest results.
package nodecleanup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/diskguard"
	"github.com/evumi/berth/internal/panel/store"
)

var ErrUnavailable = errors.New("node cleanup is unavailable")

const settingsKey = "node_cleanup.settings"
const slotKey = "node_cleanup.last_slot"
const resultPrefix = "node_cleanup.last."

// earlyPrefix keys the last early (disk guard) image cleanup of a node. It is kept apart from the
// scheduled run's result, which the early run never replaces.
const earlyPrefix = "node_cleanup.early."

// Store is the system-only persistence needed by maintenance.
type Store interface {
	SystemSetting(context.Context, string) ([]byte, error)
	PutSystemSetting(context.Context, string, []byte) error
	ListNodes(context.Context) ([]core.Node, error)
	Node(context.Context, string) (*core.Node, error)
	RetainedImages(context.Context, int) ([]string, error)
	VolumeScopes(context.Context) ([]store.DeployScope, error)
}
type Agents interface {
	Connected(string) bool
	Send(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}
type Settings struct {
	Enabled           bool  `json:"enabled"`
	Weekdays          []int `json:"weekdays"`
	Hour              int   `json:"hour"`
	Minute            int   `json:"minute"`
	KeepDeployments   int   `json:"keep_deployments"`
	BuildCache        bool  `json:"build_cache"`
	BuildCacheKeepGB  int64 `json:"build_cache_keep_gb"`
	StoppedContainers bool  `json:"stopped_containers"`
	TempDirs          bool  `json:"temp_dirs"`
	// Container logs of each service instance: at most LogDays old and LogMB in size. The size
	// also caps Docker's json-file log of containers started after it is saved.
	LogDays int `json:"log_days"`
	LogMB   int `json:"log_mb"`
}

func Defaults() Settings {
	return Settings{Weekdays: []int{}, Hour: 3, KeepDeployments: 3, BuildCache: true, StoppedContainers: true, TempDirs: true, LogDays: 30, LogMB: 30}
}

type InputError struct{ Field, Message string }

func (e *InputError) Error() string { return e.Message }
func (s Settings) Validate() error {
	bad := func(field, message string) error { return &InputError{field, message} }
	switch {
	case s.Hour < 0 || s.Hour > 23:
		return bad("hour", "hour must be between 0 and 23")
	case s.Minute < 0 || s.Minute > 59:
		return bad("minute", "minute must be between 0 and 59")
	case s.KeepDeployments < 1 || s.KeepDeployments > 20:
		return bad("keep_deployments", "keep_deployments must be between 1 and 20")
	case s.BuildCacheKeepGB < 0 || s.BuildCacheKeepGB > 1048576:
		return bad("build_cache_keep_gb", "build_cache_keep_gb must be between 0 and 1048576")
	case s.LogDays < 1 || s.LogDays > 365:
		return bad("log_days", "log_days must be between 1 and 365")
	case s.LogMB < 1 || s.LogMB > 10240:
		return bad("log_mb", "log_mb must be between 1 and 10240")
	}
	seen := map[int]bool{}
	for _, d := range s.Weekdays {
		if d < 0 || d > 6 || seen[d] {
			return bad("weekdays", "weekdays must contain distinct numbers between 0 and 6")
		}
		seen[d] = true
	}
	return nil
}

type OrphanVolume struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
	CreatedAt string `json:"created_at"`
}
type Result struct {
	NodeID            string         `json:"node_id"`
	Status            string         `json:"status"`
	StartedAt         time.Time      `json:"started_at"`
	FinishedAt        time.Time      `json:"finished_at"`
	ContainersRemoved int32          `json:"containers_removed"`
	ImagesRemoved     int32          `json:"images_removed"`
	ImageBytes        int64          `json:"image_bytes"`
	BuildCacheBytes   int64          `json:"build_cache_bytes"`
	TempDirsRemoved   int32          `json:"temp_dirs_removed"`
	TempBytes         int64          `json:"temp_bytes"`
	LogFilesRemoved   int32          `json:"log_files_removed"`
	LogBytes          int64          `json:"log_bytes"`
	OrphanVolumes     []OrphanVolume `json:"orphan_volumes"`
	Warnings          []string       `json:"warnings"`
	Error             string         `json:"error,omitempty"`
}

func (r *Result) normalize() {
	if r.OrphanVolumes == nil {
		r.OrphanVolumes = []OrphanVolume{}
	}
	if r.Warnings == nil {
		r.Warnings = []string{}
	}
}

// EarlyCleanup is the last image cleanup the disk guard started on a node ahead of the schedule
// (CleanImages), so an operator can see that it ran and what it did. Error is set when it
// failed, was refused, or was skipped (offline node, cleanup disabled).
type EarlyCleanup struct {
	NodeID        string    `json:"node_id"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
	ImagesRemoved int32     `json:"images_removed"`
	ImageBytes    int64     `json:"image_bytes"`
	Error         string    `json:"error,omitempty"`
}

type View struct {
	Settings Settings `json:"settings"`
	Running  bool     `json:"running"`
	Timezone string   `json:"timezone"`
	Results  []Result `json:"results"`
	// EarlyCleanups holds the last early image cleanup of each node that had one.
	EarlyCleanups []EarlyCleanup `json:"early_cleanups"`
}
type Config struct {
	Store       Store
	Agents      Agents
	Log         *slog.Logger
	Location    *time.Location
	NodeTimeout time.Duration
}
type Manager struct {
	cfg         Config
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex
	running     bool
	earlyActive map[string]chan struct{}
	closed      bool
	wg          sync.WaitGroup
	storage     storageCache
	// storageWait: see nodeStorage (tests shorten it).
	storageWait time.Duration
}

func New(ctx context.Context, c Config) *Manager {
	if c.Log == nil {
		c.Log = slog.Default()
	}
	if c.Location == nil {
		c.Location = time.Local
	}
	if c.NodeTimeout <= 0 {
		// Longer than the agent's own ten-minute cleanup budget, so its answer still arrives.
		c.NodeTimeout = 11 * time.Minute
	}
	ctx, cancel := context.WithCancel(ctx)
	return &Manager{cfg: c, ctx: ctx, cancel: cancel, earlyActive: map[string]chan struct{}{}, storageWait: storageWait}
}

// Close cancels accepted work and waits before the application's store is closed.
func (m *Manager) Close() { m.mu.Lock(); m.closed = true; m.cancel(); m.mu.Unlock(); m.wg.Wait() }
func (m *Manager) settings(ctx context.Context) (Settings, error) {
	return loadSettings(ctx, m.cfg.Store)
}

// loadSettings reads the stored settings over the defaults, so fields added later keep theirs.
func loadSettings(ctx context.Context, st SettingReader) (Settings, error) {
	s := Defaults()
	b, err := st.SystemSetting(ctx, settingsKey)
	if errors.Is(err, core.ErrNotFound) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err = json.Unmarshal(b, &s); err != nil {
		return s, err
	}
	if s.Weekdays == nil {
		s.Weekdays = []int{}
	}
	return s, s.Validate()
}

// SettingReader reads one system setting (store.SystemStore).
type SettingReader interface {
	SystemSetting(context.Context, string) ([]byte, error)
}

// LogMaxBytes is the per-container log cap new containers start with (Settings.LogMB). On a
// settings read error it is 0: the agent's default.
func LogMaxBytes(ctx context.Context, st SettingReader) int64 {
	s, err := loadSettings(ctx, st)
	if err != nil {
		return 0
	}
	return int64(s.LogMB) << 20
}

func (m *Manager) Put(ctx context.Context, s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if s.Weekdays == nil {
		s.Weekdays = []int{}
	}
	sort.Ints(s.Weekdays)
	return m.save(ctx, settingsKey, s)
}
func (m *Manager) save(ctx context.Context, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return m.cfg.Store.PutSystemSetting(ctx, key, b)
}
func (m *Manager) result(ctx context.Context, node string) (Result, error) {
	r := Result{}
	b, err := m.cfg.Store.SystemSetting(ctx, resultPrefix+node)
	if err != nil {
		return r, err
	}
	err = json.Unmarshal(b, &r)
	r.normalize()
	return r, err
}
func (m *Manager) Get(ctx context.Context) (*View, error) {
	s, err := m.settings(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := m.cfg.Store.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	running := m.running
	m.mu.Unlock()
	v := &View{Settings: s, Running: running, Timezone: m.cfg.Location.String(), Results: []Result{}, EarlyCleanups: []EarlyCleanup{}}
	for _, n := range nodes {
		if b, err := m.cfg.Store.SystemSetting(ctx, earlyPrefix+n.ID); err == nil {
			var e EarlyCleanup
			if json.Unmarshal(b, &e) == nil {
				v.EarlyCleanups = append(v.EarlyCleanups, e)
			}
		} else if !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		r, err := m.result(ctx, n.ID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		v.Results = append(v.Results, r)
	}
	sort.Slice(v.Results, func(i, j int) bool { return v.Results[i].NodeID < v.Results[j].NodeID })
	sort.Slice(v.EarlyCleanups, func(i, j int) bool { return v.EarlyCleanups[i].NodeID < v.EarlyCleanups[j].NodeID })
	return v, nil
}
func (m *Manager) acquire() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil {
		return ErrUnavailable
	}
	if m.running {
		return core.ErrConflict
	}
	m.running = true
	m.wg.Add(1)
	return nil
}
func (m *Manager) release() { m.mu.Lock(); m.running = false; m.mu.Unlock(); m.wg.Done() }
func (m *Manager) RunNow() error {
	if err := m.acquire(); err != nil {
		return err
	}
	s, err := m.settings(m.ctx)
	if err != nil {
		m.release()
		return err
	}
	go func() { defer m.release(); m.execute(s, fmt.Sprintf("manual-%d", time.Now().UnixNano())) }()
	return nil
}
func due(s Settings, now time.Time) bool {
	if !s.Enabled || now.Hour() != s.Hour || now.Minute() != s.Minute {
		return false
	}
	if len(s.Weekdays) == 0 {
		return true
	}
	for _, d := range s.Weekdays {
		if int(now.Weekday()) == d {
			return true
		}
	}
	return false
}
func (m *Manager) tick(now time.Time) error {
	s, err := m.settings(m.ctx)
	if err != nil {
		return err
	}
	now = now.In(m.cfg.Location)
	if !due(s, now) {
		return nil
	}
	if err := m.acquire(); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil
		}
		return err
	}
	launched := false
	defer func() {
		if !launched {
			m.release()
		}
	}()
	slot := now.Format("2006-01-02T15:04")
	b, err := m.cfg.Store.SystemSetting(m.ctx, slotKey)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	if string(b) == slot {
		return nil
	}
	// Persist before dispatch: a restart cannot repeat a destructive scheduled slot.
	if err := m.cfg.Store.PutSystemSetting(m.ctx, slotKey, []byte(slot)); err != nil {
		return err
	}
	launched = true
	go func() { defer m.release(); m.execute(s, slot) }()
	return nil
}
func (m *Manager) Run(ctx context.Context) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := m.tick(time.Now()); err != nil {
			m.cfg.Log.Error("node cleanup schedule", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-m.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// CleanImages removes unused images from one node ahead of the scheduled cleanup, for a node
// whose disk is nearly full. It is the same request as the scheduled run's image step, built
// from the same keep list (live, in-flight and the last successful deployments) with the same
// agent-side rules (images used by a container, pinned platform images and images younger than
// an hour stay), and nothing else: no build cache, stopped containers, temp dirs or logs. The
// agent refuses it while another cleanup runs there. It does not replace the node's stored
// last result, which stays the scheduled run's. With node cleanup disabled it deletes nothing
// and returns diskguard.ErrCleanupDisabled.
func (m *Manager) CleanImages(ctx context.Context, nodeID string) error {
	m.mu.Lock()
	if m.closed || m.ctx.Err() != nil {
		m.mu.Unlock()
		return ErrUnavailable
	}
	if m.running || m.earlyActive[nodeID] != nil {
		m.mu.Unlock()
		return core.ErrConflict
	}
	if m.earlyActive == nil {
		m.earlyActive = map[string]chan struct{}{}
	}
	ch := make(chan struct{})
	m.earlyActive[nodeID] = ch
	m.wg.Add(1)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.earlyActive, nodeID)
		close(ch)
		m.mu.Unlock()
		m.wg.Done()
	}()
	rec := EarlyCleanup{NodeID: nodeID, StartedAt: time.Now().UTC()}
	err := m.cleanImages(ctx, nodeID, &rec)
	rec.FinishedAt = time.Now().UTC()
	if err != nil {
		rec.Error = err.Error()
	}
	// Recorded for every attempt, so an operator sees one that failed or was skipped as well.
	// The request's context may be cancelled with the run; the record is not.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if serr := m.save(sctx, earlyPrefix+nodeID, rec); serr != nil {
		m.cfg.Log.Warn("record early image cleanup", "node", nodeID, "err", serr)
	}
	return err
}

func (m *Manager) cleanImages(ctx context.Context, nodeID string, rec *EarlyCleanup) error {
	if m.cfg.Agents == nil || !m.cfg.Agents.Connected(nodeID) {
		return errors.New("node is offline")
	}
	s, err := m.settings(ctx)
	if err != nil {
		return err
	}
	// The scheduled run's switch governs this one too: with cleanup off nothing is deleted
	// (the node.disk_high alert still tells the operator). The request below is the scheduled
	// run's image step, scope included (none: every unused image not in the keep list).
	if !s.Enabled {
		return diskguard.ErrCleanupDisabled
	}
	// Read at the moment of the request: an image a deployment recorded since the scheduled
	// run's snapshot is kept too.
	images, err := m.cfg.Store.RetainedImages(ctx, s.KeepDeployments)
	if err != nil {
		return fmt.Errorf("cleanup protection list: %w", err)
	}
	callCtx, cancel := context.WithTimeout(ctx, m.cfg.NodeTimeout)
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	defer cancel()
	res, err := m.cfg.Agents.Send(callCtx, nodeID, &agentpb.PanelMessage{RequestId: fmt.Sprintf("cleanup-images-%s-%d", nodeID, time.Now().UnixNano()),
		Cmd: &agentpb.PanelMessage_NodeCleanup{NodeCleanup: &agentpb.NodeCleanup{KeepImages: images, PruneImages: true}}})
	if err != nil {
		return fmt.Errorf("node cleanup request: %w", err)
	}
	if res == nil {
		return errors.New("node returned no cleanup result")
	}
	if !res.Ok {
		if msg := strings.TrimSpace(res.GetError()); msg != "" {
			return errors.New(msg)
		}
		return errors.New("node refused image cleanup")
	}
	if c := res.GetNodeCleanup(); c != nil {
		rec.ImagesRemoved, rec.ImageBytes = c.ImagesRemoved, c.ImageBytes
		m.cfg.Log.Info("early image cleanup", "node", nodeID, "images_removed", c.ImagesRemoved, "image_bytes", c.ImageBytes)
	}
	return nil
}

func prefixes(scopes []store.DeployScope) []string {
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		out = append(out, strings.ToLower("berth-"+s.OrgID+"-"+s.ServiceID+"-"+s.EnvironmentID+"-"))
	}
	return out
}
func (m *Manager) execute(s Settings, slot string) {
	nodes, err := m.cfg.Store.ListNodes(m.ctx)
	if err != nil {
		m.cfg.Log.Error("node cleanup list nodes", "err", err)
		return
	}
	base := &agentpb.NodeCleanup{PruneImages: true, PruneBuildCache: s.BuildCache, BuildCacheKeepBytes: s.BuildCacheKeepGB * (1 << 30), PruneStoppedContainers: s.StoppedContainers, ReportOrphanVolumes: true}
	if s.TempDirs {
		base.TempDirMaxAgeSeconds = 24 * 60 * 60
	}
	base.LogMaxAgeSeconds, base.LogMaxBytes = int64(s.LogDays)*24*60*60, int64(s.LogMB)<<20
	for _, n := range nodes {
		m.mu.Lock()
		earlyDone := m.earlyActive[n.ID]
		m.mu.Unlock()
		if earlyDone != nil {
			select {
			case <-earlyDone:
			case <-m.ctx.Done():
				return
			}
		}
		r := Result{NodeID: n.ID, Status: "failed", StartedAt: time.Now().UTC()}
		r.normalize()
		// Read for each node: the ones before it may have taken many minutes, and a deployment
		// recorded meanwhile (a rollback) needs its image kept.
		images, known, protectErr := m.protection(m.ctx, s)
		if protectErr != nil {
			m.cfg.Log.Error("node cleanup protection snapshot", "node", n.ID, "err", protectErr)
		}
		switch {
		case m.cfg.Agents == nil || !m.cfg.Agents.Connected(n.ID):
			r.Status = "offline"
			r.Error = "node is offline"
		case protectErr != nil:
			r.Error = "cleanup protection lists could not be loaded"
		default:
			req := proto.Clone(base).(*agentpb.NodeCleanup)
			req.KeepImages, req.KnownVolumePrefixes = images, known
			ctx, cancel := context.WithTimeout(m.ctx, m.cfg.NodeTimeout)
			res, err := m.cfg.Agents.Send(ctx, n.ID, &agentpb.PanelMessage{RequestId: "cleanup-" + slot + "-" + n.ID, Cmd: &agentpb.PanelMessage_NodeCleanup{NodeCleanup: req}})
			cancel()
			if err != nil {
				r.Error = "node cleanup request failed"
				if errors.Is(err, context.DeadlineExceeded) {
					r.Error = "node cleanup timed out"
				}
			} else if res == nil {
				r.Error = "node returned no cleanup result"
			} else if !res.Ok {
				r.Error = "node refused cleanup"
				msg := strings.ToLower(res.Error)
				if strings.Contains(msg, "unknown command") || strings.Contains(msg, "unsupported command") {
					r.Status = "agent_too_old"
					r.Error = "agent does not support node cleanup"
				}
			} else if c := res.GetNodeCleanup(); c != nil {
				r.Status = "ok"
				r.ContainersRemoved = c.ContainersRemoved
				r.ImagesRemoved = c.ImagesRemoved
				r.ImageBytes = c.ImageBytes
				r.BuildCacheBytes = c.BuildCacheBytes
				r.TempDirsRemoved = c.TempDirsRemoved
				r.TempBytes = c.TempBytes
				r.LogFilesRemoved = c.LogFilesRemoved
				r.LogBytes = c.LogBytes
				r.Warnings = append(r.Warnings, c.Warnings...)
				for _, v := range c.OrphanVolumes {
					if v != nil {
						r.OrphanVolumes = append(r.OrphanVolumes, OrphanVolume{Name: v.Name, SizeBytes: v.SizeBytes, CreatedAt: v.CreatedAt})
					}
				}
			} else {
				r.Error = "node returned no cleanup result"
			}
		}
		r.FinishedAt = time.Now().UTC()
		// Shutdown cancels agent work, but still gives its final result a bounded persistence window.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(m.ctx), 5*time.Second)
		if err := m.save(ctx, resultPrefix+n.ID, r); err != nil {
			m.cfg.Log.Error("save node cleanup result", "node", n.ID, "err", err)
		}
		cancel()
	}
}

// volumeName is the agent's service volume form: service and environment ids may carry a
// second part (svc_<org slug>_<rand>). Three-part environment ids (env_resources_prj_<id>,
// the project resources environment) match neither this nor the agent's form, so their
// volumes are never deletable here.
//
// An anonymous volume (an image's VOLUME declaration; the engine's 64-hex id) is deletable too
// once it is reported as an orphan: no container mounts it and it is over an hour old.
var volumeName = regexp.MustCompile(`^(?:berth-[a-z]+_[a-z0-9]{1,64}-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?-[a-zA-Z0-9][a-zA-Z0-9_.-]*|[0-9a-f]{64})$`)

func (m *Manager) DeleteVolume(ctx context.Context, node, name, confirm string) error {
	if name != confirm {
		return &InputError{"confirm", "confirmation must match the volume name"}
	}
	if !volumeName.MatchString(name) {
		return &InputError{"name", "invalid service volume name"}
	}
	if err := m.acquire(); err != nil {
		return err
	}
	defer m.release()
	if _, err := m.cfg.Store.Node(ctx, node); err != nil {
		return err
	}
	r, err := m.result(ctx, node)
	if err != nil {
		return err
	}
	found := false
	for _, v := range r.OrphanVolumes {
		if v.Name == name {
			found = true
		}
	}
	if !found {
		return core.ErrNotFound
	}
	scopes, err := m.cfg.Store.VolumeScopes(ctx)
	if err != nil {
		return err
	}
	for _, p := range prefixes(scopes) {
		if strings.HasPrefix(name, p) {
			return core.ErrConflict
		}
	}
	if m.cfg.Agents == nil || !m.cfg.Agents.Connected(node) {
		return ErrUnavailable
	}
	callCtx, cancel := context.WithTimeout(ctx, m.cfg.NodeTimeout)
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	defer cancel()
	res, err := m.cfg.Agents.Send(callCtx, node, &agentpb.PanelMessage{RequestId: fmt.Sprintf("cleanup-volume-%d-%s", time.Now().UnixNano(), node), Cmd: &agentpb.PanelMessage_RemoveOrphanVolume{RemoveOrphanVolume: &agentpb.RemoveOrphanVolume{Name: name}}})
	if err != nil {
		return fmt.Errorf("remove orphan volume: %w", err)
	}
	if res == nil || !res.Ok {
		return core.ErrConflict
	}
	kept := make([]OrphanVolume, 0, len(r.OrphanVolumes))
	for _, v := range r.OrphanVolumes {
		if v.Name != name {
			kept = append(kept, v)
		}
	}
	r.OrphanVolumes = kept
	return m.save(ctx, resultPrefix+node, r)
}

// LogRetention shares the platform log policy with Edge history. Do not silently
// prune with defaults on read errors: an unavailable setting must not erase history.
func LogRetention(ctx context.Context, st SettingReader) (days int, maxBytes int64, err error) {
	s, err := loadSettings(ctx, st)
	return s.LogDays, int64(s.LogMB) << 20, err
}
