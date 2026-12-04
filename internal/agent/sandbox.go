package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/eastwest"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
)

const (
	sandboxFileConcurrency   = 8
	sandboxPerSandboxFileOps = 2
	sandboxMaxExecStreams    = 64
	sandboxRetryDelay        = 5 * time.Second
)

// SandboxRuntime is the sandbox container lifecycle and execution surface (*docker.Runtime).
type SandboxRuntime interface {
	CreateSandbox(ctx context.Context, req *agentpb.CreateSandbox, proxy *docker.SandboxProxyConfig, hooks *docker.SandboxCreateHooks) (*agentpb.CreateSandboxResult, error)
	DestroySandbox(ctx context.Context, sandboxID, orgID string) error
	DestroyExpiredSandbox(ctx context.Context, sandboxID, containerID string) error
	ListSandboxes(ctx context.Context) ([]*agentpb.RunningSandbox, error)
	ListAllowlistSandboxes(ctx context.Context) ([]docker.SandboxAllowlistContainer, error)
	SandboxExec(ctx context.Context, req *agentpb.SandboxExecStart, emit func(*agentpb.SandboxExecOutput) bool) error
	SandboxFileOp(ctx context.Context, req *agentpb.SandboxFileOp) (*agentpb.SandboxFileResult, error)
	SandboxContainerIP(ctx context.Context, sandboxID, orgID string) (netip.Addr, error)
	SandboxContainerIPs(ctx context.Context, sandboxID, orgID string) ([]netip.Addr, error)
	SandboxNetworkGateway(ctx context.Context) (netip.Addr, error)
	EnsureSandboxNetwork(ctx context.Context) (netip.Addr, error)
	EnsureSandboxNetworkFor(ctx context.Context, sandboxID string) (netName, bridgeName string, gw netip.Addr, err error)
	ReapOrphanSandboxNetworks(ctx context.Context) int
	SandboxSnapshot(ctx context.Context, req *agentpb.SandboxSnapshotOp) (*agentpb.SandboxSnapshotResult, error)
	SyncSandboxPool(ctx context.Context, req *agentpb.SandboxPoolSync) error
	SandboxStats(ctx context.Context) ([]*agentpb.SandboxStats, error)
	SandboxUsage(ctx context.Context, req *agentpb.SandboxUsage) (*agentpb.SandboxUsageResult, error)
}

// SandboxFirewall is the sandbox firewall part of *eastwest.Manager.
type SandboxFirewall interface {
	SandboxIsolation() bool
	SetSandboxProxy(ctx context.Context, port int, gw netip.Addr) error
	SetSandboxProxies(ctx context.Context, proxies []eastwest.BridgePort) error
	SetSandboxBlockedFwdIP(ctx context.Context, sandboxID string, ip netip.Addr) error
	SetSandboxBlockedFwdIPs(ctx context.Context, sandboxID string, ips []netip.Addr) error
	ClearSandboxBlockedFwdIP(ctx context.Context, sandboxID string) error
	ClearSandboxBlockedIPsByAddr(ctx context.Context, ips []netip.Addr) error
}

type sandboxDeadline struct {
	containerID  string
	deadlineUnix int64
	addedAt      time.Time
	retryAt      time.Time
}

type sandboxOpSlot struct {
	sem  chan struct{}
	refs int
}

// sandboxManager coordinates sandbox lifecycle, streaming execs, bounded per-sandbox and
// node-wide file/snapshot concurrency, the P1a preview forwarder, the lazy P1b allowlist
// egress proxy, and the sleeping local hard-deadline watchdog.
type sandboxManager struct {
	log     *slog.Logger
	rt      SandboxRuntime
	fw      SandboxFirewall
	isoFn   func() bool // fallback isolation check when fw is nil
	send    func(ctx context.Context, m *agentpb.AgentMessage) bool
	proxy   *sandboxEgressProxy
	preview *sandboxPreviewForwarder
	fileSem chan struct{}
	now     func() time.Time

	sbxOpMu  sync.Mutex
	sbxOpSem map[string]*sandboxOpSlot // sandboxID -> per-sandbox file/snapshot concurrency cap (2)

	execMu       sync.Mutex
	execs        map[string]context.CancelFunc            // streamID -> cancel
	sandboxExecs map[string]map[string]context.CancelFunc // sandboxID -> streamID -> cancel

	wdMu      sync.Mutex
	deadlines map[string]sandboxDeadline // sandboxID -> hard deadline
	wdWake    chan struct{}
}

func newSandboxManager(
	log *slog.Logger,
	rt SandboxRuntime,
	fw SandboxFirewall,
	isoFn func() bool,
	backendIP func() string,
	proxyPolicy netguard.Policy,
	send func(context.Context, *agentpb.AgentMessage) bool,
) *sandboxManager {
	if log == nil {
		log = slog.Default()
	}
	var onProxy func(ctx context.Context, port int, gw netip.Addr) error
	var onProxies func(ctx context.Context, proxies []eastwest.BridgePort) error
	if fw != nil {
		onProxy = fw.SetSandboxProxy
		onProxies = fw.SetSandboxProxies
	}
	proxy := newSandboxEgressProxy(log, proxyPolicy, onProxy)
	proxy.onProxies = onProxies
	return &sandboxManager{
		log:          log,
		rt:           rt,
		fw:           fw,
		isoFn:        isoFn,
		send:         send,
		proxy:        proxy,
		preview:      newSandboxPreviewForwarder(log, backendIP),
		fileSem:      make(chan struct{}, sandboxFileConcurrency),
		sbxOpSem:     map[string]*sandboxOpSlot{},
		now:          time.Now,
		execs:        map[string]context.CancelFunc{},
		sandboxExecs: map[string]map[string]context.CancelFunc{},
		deadlines:    map[string]sandboxDeadline{},
		wdWake:       make(chan struct{}, 1),
	}
}

// SetProxyStateFile configures the root-only 0600 JSON persistence file for allowlist proxy recovery (C3).
func (m *sandboxManager) SetProxyStateFile(path string) {
	if m == nil || m.proxy == nil {
		return
	}
	m.proxy.opMu.Lock()
	m.proxy.stateFile = path
	m.proxy.opMu.Unlock()
}

// Restore ensures every surviving allowlist sandbox's IPv4/IPv6 addresses remain blocked in
// BERTH-SBX-FWD/IN and attempts to rebind the persisted allowlist proxy port(s) from disk (C3).
func (m *sandboxManager) Restore(ctx context.Context) {
	if m == nil || m.rt == nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	allowlistBoxes, err := m.rt.ListAllowlistSandboxes(rctx)
	if err != nil {
		m.log.Warn("list surviving allowlist sandboxes at startup failed", "err", err)
		return
	}
	surviving := make(map[string]bool, len(allowlistBoxes))
	for _, s := range allowlistBoxes {
		if s.SandboxID == "" {
			continue
		}
		surviving[s.SandboxID] = true
		if m.fw != nil && len(s.IPs) > 0 {
			if err := m.fw.SetSandboxBlockedFwdIPs(rctx, s.SandboxID, s.IPs); err != nil {
				m.log.Warn("re-block surviving allowlist sandbox failed", "sandbox", s.SandboxID, "err", err)
			}
		}
	}
	if err := m.proxy.Restore(rctx, surviving); err != nil {
		m.log.Warn("restore sandbox egress proxy failed; surviving allowlist sandboxes stay blocked fail-closed", "err", err)
	}
}

// ReapOrphanNetworks removes orphaned per-sandbox Podman bridge networks left behind by
// crashed or externally removed containers (C2).
func (m *sandboxManager) ReapOrphanNetworks(ctx context.Context) int {
	if m == nil || m.rt == nil {
		return 0
	}
	return m.rt.ReapOrphanSandboxNetworks(ctx)
}

func (m *sandboxManager) Close() {
	if m == nil {
		return
	}
	m.execMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.execs))
	for _, c := range m.execs {
		cancels = append(cancels, c)
	}
	clear(m.execs)
	clear(m.sandboxExecs)
	m.execMu.Unlock()
	for _, c := range cancels {
		c()
	}
	m.preview.Close()
	m.proxy.Close()
}

// EgressIsolation reports whether BERTH-SBX-FWD/IN firewall chains are active.
func (m *sandboxManager) EgressIsolation() bool {
	if m == nil {
		return false
	}
	if m.fw != nil {
		return m.fw.SandboxIsolation()
	}
	if m.isoFn != nil {
		return m.isoFn()
	}
	return false
}

// ActiveCount reports the count of active sandboxes tracked on this node for Heartbeat.
func (m *sandboxManager) ActiveCount() int32 {
	if m == nil {
		return 0
	}
	m.wdMu.Lock()
	defer m.wdMu.Unlock()
	return int32(len(m.deadlines))
}

// ListSandboxes lists sandbox containers on this node for Hello, populates their live preview
// bindings (C4), and syncs the local watchdog.
func (m *sandboxManager) ListSandboxes(ctx context.Context) ([]*agentpb.RunningSandbox, error) {
	if m == nil || m.rt == nil {
		return nil, nil
	}
	listedAt := m.now()
	list, err := m.rt.ListSandboxes(ctx)
	if err != nil {
		return nil, err
	}
	m.syncDeadlines(list, listedAt)
	out := make([]*agentpb.RunningSandbox, 0, len(list))
	for _, s := range list {
		cp := proto.Clone(s).(*agentpb.RunningSandbox)
		cp.Previews = m.preview.ActivePreviews(cp.GetSandboxId())
		out = append(out, cp)
	}
	return out, nil
}

func (m *sandboxManager) syncDeadlines(list []*agentpb.RunningSandbox, listedAt time.Time) {
	m.wdMu.Lock()
	next := make(map[string]sandboxDeadline, len(list))
	for _, s := range list {
		if s.GetSandboxId() == "" || s.GetContainerId() == "" {
			continue
		}
		prev := m.deadlines[s.GetSandboxId()]
		addedAt := prev.addedAt
		if addedAt.IsZero() {
			addedAt = listedAt
		}
		next[s.GetSandboxId()] = sandboxDeadline{
			containerID:  s.GetContainerId(),
			deadlineUnix: s.GetDeadlineUnix(),
			addedAt:      addedAt,
			retryAt:      prev.retryAt,
		}
	}
	// Preserve any sandbox tracked concurrently while ListSandboxes was in flight.
	for id, prev := range m.deadlines {
		if _, exists := next[id]; !exists && prev.addedAt.After(listedAt) {
			next[id] = prev
		}
	}
	m.deadlines = next
	m.wdMu.Unlock()
	m.wakeWatchdog()
}

func (m *sandboxManager) seedDeadlines(list []*agentpb.RunningSandbox) {
	now := m.now()
	m.wdMu.Lock()
	for _, s := range list {
		id := s.GetSandboxId()
		if id == "" || s.GetContainerId() == "" {
			continue
		}
		if _, exists := m.deadlines[id]; !exists {
			m.deadlines[id] = sandboxDeadline{
				containerID:  s.GetContainerId(),
				deadlineUnix: s.GetDeadlineUnix(),
				addedAt:      now,
			}
		}
	}
	m.wdMu.Unlock()
	m.wakeWatchdog()
}

func (m *sandboxManager) trackDeadline(sandboxID, containerID string, deadlineUnix int64) {
	if sandboxID == "" || containerID == "" {
		return
	}
	m.wdMu.Lock()
	m.deadlines[sandboxID] = sandboxDeadline{containerID: containerID, deadlineUnix: deadlineUnix, addedAt: m.now()}
	m.wdMu.Unlock()
	m.wakeWatchdog()
}

func (m *sandboxManager) untrackDeadline(sandboxID string) {
	m.wdMu.Lock()
	delete(m.deadlines, sandboxID)
	m.wdMu.Unlock()
	m.wakeWatchdog()
}

func (m *sandboxManager) wakeWatchdog() {
	select {
	case m.wdWake <- struct{}{}:
	default:
	}
}

// RunWatchdog enforces local hard-deadline removal (berth.sandbox.deadline) even when the panel
// is unreachable. When zero sandboxes are tracked it blocks completely with zero timers/polling.
func (m *sandboxManager) RunWatchdog(ctx context.Context) {
	if m == nil || m.rt == nil {
		return
	}
	// Seed surviving sandbox containers after an agent restart.
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	if list, err := m.rt.ListSandboxes(sctx); err == nil && len(list) > 0 {
		m.seedDeadlines(list)
	}
	cancel()

	for {
		earliest, hasAny := m.nextWatchdogWake()
		if !hasAny {
			select {
			case <-ctx.Done():
				return
			case <-m.wdWake:
				continue
			}
		}
		wait := earliest.Sub(m.now())
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-m.wdWake:
				timer.Stop()
				continue
			case <-timer.C:
			}
		}
		m.reapExpired(ctx)
	}
}

func (m *sandboxManager) nextWatchdogWake() (time.Time, bool) {
	m.wdMu.Lock()
	defer m.wdMu.Unlock()
	var earliest time.Time
	for _, d := range m.deadlines {
		if d.deadlineUnix <= 0 {
			continue
		}
		t := time.Unix(d.deadlineUnix, 0)
		if !d.retryAt.IsZero() && d.retryAt.After(t) {
			t = d.retryAt
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	return earliest, !earliest.IsZero()
}

func (m *sandboxManager) reapExpired(ctx context.Context) {
	now := m.now()
	nowUnix := now.Unix()
	m.wdMu.Lock()
	type victim struct {
		sandboxID   string
		containerID string
	}
	var expired []victim
	for id, d := range m.deadlines {
		if d.deadlineUnix <= 0 || d.deadlineUnix > nowUnix {
			continue
		}
		if !d.retryAt.IsZero() && now.Before(d.retryAt) {
			continue
		}
		expired = append(expired, victim{sandboxID: id, containerID: d.containerID})
	}
	m.wdMu.Unlock()

	for _, v := range expired {
		// H4: force-remove container FIRST; only clear firewall blocked IPs / proxy / previews
		// AFTER container removal succeeds so an allowlist container never runs unblocked.
		rctx, rcancel := context.WithTimeout(ctx, 15*time.Second)
		err := m.rt.DestroyExpiredSandbox(rctx, v.sandboxID, v.containerID)
		rcancel()
		if err != nil {
			m.log.Warn("sandbox hard-deadline reap failed", "sandbox", v.sandboxID, "err", err)
			m.wdMu.Lock()
			if cur, ok := m.deadlines[v.sandboxID]; ok {
				cur.retryAt = m.now().Add(sandboxRetryDelay)
				m.deadlines[v.sandboxID] = cur
			}
			m.wdMu.Unlock()
			continue
		}
		m.cancelSandboxExecs(v.sandboxID)
		m.preview.UnexposeAll(v.sandboxID)
		m.proxy.Unregister(ctx, v.sandboxID)
		if m.fw != nil {
			_ = m.fw.ClearSandboxBlockedFwdIP(ctx, v.sandboxID)
		}
		m.log.Info("reaped expired sandbox at hard deadline", "sandbox", v.sandboxID)
		m.untrackDeadline(v.sandboxID)
	}
}

func (m *sandboxManager) Create(ctx context.Context, req *agentpb.CreateSandbox) (*agentpb.CreateSandboxResult, error) {
	if m == nil || m.rt == nil {
		return nil, errors.New("sandboxes are not available on this node")
	}
	netMode := req.GetNetworkMode()
	if netMode == "" {
		netMode = "isolated"
	}
	var proxyCfg *docker.SandboxProxyConfig
	var proxyExisted bool
	if netMode == "internet" || netMode == "allowlist" {
		if !m.EgressIsolation() {
			return nil, errors.New("sandbox egress isolation is not active on this node; only isolated sandboxes are allowed")
		}
		_, bridgeName, gw, err := m.rt.EnsureSandboxNetworkFor(ctx, req.GetSandboxId())
		if err != nil {
			return nil, err
		}
		if netMode == "allowlist" {
			proxyCfg, proxyExisted, err = m.proxy.registerOnBridge(ctx, req.GetSandboxId(), req.GetEgressAllowlist(), bridgeName, gw)
			if err != nil {
				return nil, err
			}
		}
	}

	// Enforce allowlist egress firewall rules strictly BEFORE any workspace snapshot is downloaded
	// or extracted, and tear down firewall/proxy entries only AFTER rollback removes the container (H4).
	var fwBlocked bool
	var rollbackRan bool
	hooks := &docker.SandboxCreateHooks{
		BeforeSnapshot: func(bctx context.Context, _ string, ips []netip.Addr) error {
			if netMode == "allowlist" && m.fw != nil {
				if len(ips) == 0 {
					return errors.New("allowlist sandbox has no container IP")
				}
				if err := m.fw.SetSandboxBlockedFwdIPs(bctx, req.GetSandboxId(), ips); err != nil {
					return fmt.Errorf("enforce allowlist egress firewall: %w", err)
				}
				fwBlocked = true
			} else if netMode == "internet" && m.fw != nil && len(ips) > 0 {
				// H4: if Docker/Podman reused an IP previously blocked for a vanished allowlist container,
				// clear any stale blocked entry for this internet sandbox's IPs.
				if err := m.fw.ClearSandboxBlockedIPsByAddr(bctx, ips); err != nil {
					m.log.Warn("clear stale blocked IP for internet sandbox failed", "sandbox", req.GetSandboxId(), "err", err)
				}
			}
			return nil
		},
		OnRollback: func(rctx context.Context) {
			rollbackRan = true
			if fwBlocked && m.fw != nil {
				_ = m.fw.ClearSandboxBlockedFwdIP(rctx, req.GetSandboxId())
			}
			if proxyCfg != nil && !proxyExisted {
				m.proxy.Unregister(rctx, req.GetSandboxId())
			}
		},
	}

	res, err := m.rt.CreateSandbox(ctx, req, proxyCfg, hooks)
	if err != nil {
		// If CreateSandbox failed before starting a container (so OnRollback did not run and
		// no firewall rule was installed), release any newly registered proxy entry.
		if !rollbackRan && !fwBlocked && proxyCfg != nil && !proxyExisted {
			m.proxy.Unregister(context.WithoutCancel(ctx), req.GetSandboxId())
		}
		return nil, err
	}

	m.trackDeadline(req.GetSandboxId(), res.GetContainerId(), req.GetHardDeadlineUnix())
	return res, nil
}

func (m *sandboxManager) Destroy(ctx context.Context, req *agentpb.DestroySandbox) error {
	if m == nil || m.rt == nil {
		return errors.New("sandboxes are not available on this node")
	}
	sbxID := req.GetSandboxId()
	orgID := req.GetOrgId()
	if sbxID == "" || orgID == "" {
		return errors.New("sandbox_id and org_id are required")
	}
	// H4: verify org ownership AND force-remove container FIRST before touching execs,
	// previews, proxy, firewall blocked IPs, or deadlines!
	if err := m.rt.DestroySandbox(ctx, sbxID, orgID); err != nil {
		return err
	}
	m.cancelSandboxExecs(sbxID)
	m.preview.UnexposeAll(sbxID)
	m.proxy.Unregister(ctx, sbxID)
	if m.fw != nil {
		_ = m.fw.ClearSandboxBlockedFwdIP(ctx, sbxID)
	}
	m.untrackDeadline(sbxID)
	return nil
}

func (m *sandboxManager) StartExec(sessCtx context.Context, streamID string, req *agentpb.SandboxExecStart) {
	if streamID == "" {
		m.log.Warn("sandbox exec start without request_id ignored")
		return
	}
	emit := func(o *agentpb.SandboxExecOutput) bool {
		o.StreamId = streamID
		return m.send(sessCtx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_SandboxExecOutput{SandboxExecOutput: o}})
	}
	if m == nil || m.rt == nil {
		emit(&agentpb.SandboxExecOutput{
			Eof:          true,
			ExitCode:     -1,
			ErrorCode:    "unavailable",
			ErrorMessage: "sandboxes are not available on this node",
		})
		return
	}

	execCtx, cancel := context.WithCancel(sessCtx)
	sbxID := req.GetSandboxId()

	m.execMu.Lock()
	if _, dup := m.execs[streamID]; dup {
		m.execMu.Unlock()
		cancel()
		return
	}
	if len(m.execs) >= sandboxMaxExecStreams {
		m.execMu.Unlock()
		cancel()
		emit(&agentpb.SandboxExecOutput{
			Eof:          true,
			ExitCode:     -1,
			ErrorCode:    "session_limit",
			ErrorMessage: "too many concurrent sandbox exec streams on this node",
		})
		return
	}
	m.execs[streamID] = cancel
	if sbxID != "" {
		if m.sandboxExecs[sbxID] == nil {
			m.sandboxExecs[sbxID] = map[string]context.CancelFunc{}
		}
		m.sandboxExecs[sbxID][streamID] = cancel
	}
	m.execMu.Unlock()

	go func() {
		defer func() {
			cancel()
			m.execMu.Lock()
			delete(m.execs, streamID)
			if sbxID != "" {
				delete(m.sandboxExecs[sbxID], streamID)
				if len(m.sandboxExecs[sbxID]) == 0 {
					delete(m.sandboxExecs, sbxID)
				}
			}
			m.execMu.Unlock()
		}()
		if err := m.rt.SandboxExec(execCtx, req, emit); err != nil {
			code, msg := sandboxExecErrorCode(err)
			emit(&agentpb.SandboxExecOutput{
				Eof:          true,
				ExitCode:     -1,
				ErrorCode:    code,
				ErrorMessage: msg,
			})
		}
	}()
}

func (m *sandboxManager) CancelExec(streamID string) {
	if m == nil || streamID == "" {
		return
	}
	m.execMu.Lock()
	cancel := m.execs[streamID]
	m.execMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *sandboxManager) cancelSandboxExecs(sandboxID string) {
	if m == nil || sandboxID == "" {
		return
	}
	m.execMu.Lock()
	var cancels []context.CancelFunc
	for _, c := range m.sandboxExecs[sandboxID] {
		cancels = append(cancels, c)
	}
	m.execMu.Unlock()
	for _, c := range cancels {
		c()
	}
}

func sandboxExecErrorCode(err error) (string, string) {
	switch {
	case errors.Is(err, docker.ErrSandboxNotFound):
		return "not_found", "sandbox container is not running on this node"
	case errors.Is(err, docker.ErrSandboxUtilityMissing):
		return "no_shell", "image lacks required shell/file utilities"
	case errors.Is(err, docker.ErrInvalid):
		return "invalid", err.Error()
	default:
		return "internal", "sandbox exec failed"
	}
}

// acquireSandboxOp enforces a per-sandbox concurrency cap (2) BEFORE acquiring the node-wide
// file/snapshot semaphore (8) so one tenant can never starve other sandboxes on the node (H5).
func (m *sandboxManager) acquireSandboxOp(ctx context.Context, sandboxID string) (func(), error) {
	var slot *sandboxOpSlot
	if sandboxID != "" {
		m.sbxOpMu.Lock()
		if m.sbxOpSem == nil {
			m.sbxOpSem = map[string]*sandboxOpSlot{}
		}
		slot = m.sbxOpSem[sandboxID]
		if slot == nil {
			slot = &sandboxOpSlot{sem: make(chan struct{}, sandboxPerSandboxFileOps)}
			m.sbxOpSem[sandboxID] = slot
		}
		slot.refs++
		m.sbxOpMu.Unlock()

		releaseRef := func() {
			m.sbxOpMu.Lock()
			slot.refs--
			if slot.refs == 0 {
				delete(m.sbxOpSem, sandboxID)
			}
			m.sbxOpMu.Unlock()
		}

		select {
		case slot.sem <- struct{}{}:
		case <-ctx.Done():
			releaseRef()
			return nil, ctx.Err()
		}
		select {
		case m.fileSem <- struct{}{}:
		case <-ctx.Done():
			<-slot.sem
			releaseRef()
			return nil, ctx.Err()
		}
		return func() {
			<-m.fileSem
			<-slot.sem
			releaseRef()
		}, nil
	}

	select {
	case m.fileSem <- struct{}{}:
		return func() { <-m.fileSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *sandboxManager) FileOp(ctx context.Context, req *agentpb.SandboxFileOp) (*agentpb.SandboxFileResult, error) {
	if m == nil || m.rt == nil {
		return nil, errors.New("sandboxes are not available on this node")
	}
	release, err := m.acquireSandboxOp(ctx, req.GetSandboxId())
	if err != nil {
		return nil, err
	}
	defer release()
	return m.rt.SandboxFileOp(ctx, req)
}

func (m *sandboxManager) ExposePort(ctx context.Context, req *agentpb.SandboxExposePort) (*agentpb.SandboxExposePortResult, error) {
	if m == nil || m.rt == nil {
		return nil, errors.New("sandboxes are not available on this node")
	}
	switch req.GetOp() {
	case "expose":
		ip, err := m.rt.SandboxContainerIP(ctx, req.GetSandboxId(), req.GetOrgId())
		if err != nil {
			return nil, err
		}
		hp, addr, err := m.preview.Expose(req.GetSandboxId(), req.GetOrgId(), int(req.GetContainerPort()), ip)
		if err != nil {
			return nil, err
		}
		return &agentpb.SandboxExposePortResult{HostPort: int32(hp), BackendAddr: addr}, nil
	case "unexpose":
		if err := m.preview.Unexpose(req.GetSandboxId(), req.GetOrgId(), int(req.GetContainerPort())); err != nil {
			return nil, err
		}
		return &agentpb.SandboxExposePortResult{}, nil
	default:
		return nil, fmt.Errorf("unsupported sandbox expose_port op %q", req.GetOp())
	}
}

func (m *sandboxManager) Snapshot(ctx context.Context, req *agentpb.SandboxSnapshotOp) (*agentpb.SandboxSnapshotResult, error) {
	if m == nil || m.rt == nil {
		return nil, errors.New("sandboxes are not available on this node")
	}
	release, err := m.acquireSandboxOp(ctx, req.GetSandboxId())
	if err != nil {
		return nil, err
	}
	defer release()
	return m.rt.SandboxSnapshot(ctx, req)
}

func (m *sandboxManager) SyncPool(ctx context.Context, req *agentpb.SandboxPoolSync) error {
	if m == nil || m.rt == nil {
		return errors.New("sandboxes are not available on this node")
	}
	return m.rt.SyncSandboxPool(ctx, req)
}

func (m *sandboxManager) Stats(ctx context.Context) []*agentpb.SandboxStats {
	if m == nil || m.rt == nil || m.ActiveCount() == 0 {
		return nil
	}
	stats, err := m.rt.SandboxStats(ctx)
	if err != nil {
		m.log.Debug("sample sandbox stats failed", "err", err)
		return nil
	}
	return stats
}

func (m *sandboxManager) Usage(ctx context.Context, req *agentpb.SandboxUsage) (*agentpb.SandboxUsageResult, error) {
	if m == nil || m.rt == nil {
		return nil, errors.New("sandboxes are not available on this node")
	}
	release, err := m.acquireSandboxOp(ctx, req.GetSandboxId())
	if err != nil {
		return nil, err
	}
	defer release()
	return m.rt.SandboxUsage(ctx, req)
}
