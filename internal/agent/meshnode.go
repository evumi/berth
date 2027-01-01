package agent

// P1 multi-node: mesh membership, the backend address switch after joining, the private
// registry's CA trust and image pushes through the local Docker daemon.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/authconfig"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/buildclient"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/mesh"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/sandboxdata"
	"github.com/evumi/berth/internal/agentpb"
)

// MeshFile records that this node joined the mesh, so a restart keeps publishing on the mesh IP.
const MeshFile = "mesh.json"

type meshState struct {
	LoginServer string    `json:"login_server"`
	MeshIP      string    `json:"mesh_ip"`
	JoinedAt    time.Time `json:"joined_at"`
}

func loadMeshState(dataDir string) (*meshState, bool) {
	b, err := os.ReadFile(filepath.Join(dataDir, MeshFile))
	if err != nil {
		return nil, false
	}
	var s meshState
	if json.Unmarshal(b, &s) != nil || s.MeshIP == "" {
		return nil, false
	}
	return &s, true
}

func saveMeshState(dataDir string, s *meshState) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dataDir, MeshFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dataDir, MeshFile))
}

// BackendSwitcher is implemented by runtimes that can move newly published ports to another
// address (the mesh IP after JoinMesh). Containers already running keep their old binding.
type BackendSwitcher interface {
	SetBackendIP(ctx context.Context, ip string) error
}

// meshRuntime wraps the Docker runtime so the backend IP can change after a mesh join without
// restarting the agent: docker.Runtime fixes its publish address at construction.
type meshRuntime struct {
	opts docker.Options

	mu   sync.RWMutex
	cur  *docker.Runtime
	jobs *docker.Runtime   // jobs have no backend port; keep their journal and watchdog stable
	old  []*docker.Runtime // kept open: in-flight calls may still use them

	headscale string // SetHeadscaleContainer; a runtime made by SetBackendIP gets it too
}

func newMeshRuntime(ctx context.Context, opts docker.Options) (*meshRuntime, error) {
	d, err := docker.New(ctx, opts)
	if err != nil {
		return nil, err
	}
	inf := d.Engine()
	opts.Verified = &inf // the engine behind the socket is identified once per agent run
	return &meshRuntime{opts: opts, cur: d, jobs: d}, nil
}

func (m *meshRuntime) rt() *docker.Runtime {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cur
}

// Exec implements Execer. Sandbox PTY terminals route to m.jobs (matching all other sandbox
// operations so redaction and warm-claim state stay on the same *docker.Runtime after mesh joins).
func (m *meshRuntime) Exec(ctx context.Context, req *agentpb.ExecStart) (*ExecHandle, error) {
	rt := m.rt()
	if req.GetSandboxId() != "" {
		rt = m.jobs
	}
	p, err := rt.Exec(ctx, req)
	if err != nil {
		return nil, err
	}
	return &ExecHandle{Proc: p, Argv: p.Argv, Redact: p.Redact}, nil
}

func (m *meshRuntime) SetBackendIP(ctx context.Context, ip string) error {
	opts := m.opts
	opts.BackendIP = ip
	opts.JobStateDir = ""
	d, err := docker.New(ctx, opts)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.old = append(m.old, m.cur)
	d.SetHeadscaleContainer(m.headscale)
	m.cur, m.opts = d, opts
	m.mu.Unlock()
	return nil
}

func (m *meshRuntime) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range m.old {
		_ = o.Close()
	}
	return m.cur.Close()
}

func (m *meshRuntime) Capabilities(ctx context.Context) (docker.Capabilities, error) {
	return m.rt().Capabilities(ctx)
}
func (m *meshRuntime) ListManaged(ctx context.Context) ([]*agentpb.RunningContainer, error) {
	return m.rt().ListManaged(ctx)
}
func (m *meshRuntime) EnsureNetwork(ctx context.Context, req *agentpb.EnsureNetwork) error {
	return m.rt().EnsureNetwork(ctx, req)
}
func (m *meshRuntime) RunContainer(ctx context.Context, req *agentpb.RunContainer) (*agentpb.RunContainerResult, error) {
	return m.rt().RunContainer(ctx, req)
}
func (m *meshRuntime) StopContainer(ctx context.Context, req *agentpb.StopContainer) error {
	return m.rt().StopContainer(ctx, req)
}
func (m *meshRuntime) RemoveContainer(ctx context.Context, id string) error {
	return m.rt().RemoveContainer(ctx, id)
}
func (m *meshRuntime) RemoveInstance(ctx context.Context, instanceID string) error {
	return m.rt().RemoveInstance(ctx, instanceID)
}
func (m *meshRuntime) RecoverContainer(ctx context.Context, req *agentpb.RecoverContainer) (*agentpb.RecoverContainerResult, error) {
	return m.rt().RecoverContainer(ctx, req)
}
func (m *meshRuntime) RunJob(ctx context.Context, req *agentpb.RunJob, cancel <-chan struct{}, emit func(docker.LogLine)) (*agentpb.RunJobResult, error) {
	return m.jobs.RunJob(ctx, req, cancel, emit)
}
func (m *meshRuntime) RemoveJob(ctx context.Context, runID string) error {
	return m.jobs.RemoveJob(ctx, runID)
}
func (m *meshRuntime) ListJobs(ctx context.Context) ([]*agentpb.RunningJob, error) {
	return m.jobs.ListJobs(ctx)
}
func (m *meshRuntime) InspectJob(ctx context.Context, runID, orgID string) (*agentpb.JobStatus, error) {
	return m.jobs.InspectJob(ctx, runID, orgID)
}
func (m *meshRuntime) IsRecoverableJob(runID string) bool { return m.jobs.IsRecoverableJob(runID) }
func (m *meshRuntime) CancelJob(ctx context.Context, runID, orgID string) error {
	return m.jobs.CancelJob(ctx, runID, orgID)
}
func (m *meshRuntime) RemoveJobScoped(ctx context.Context, runID, orgID string) error {
	return m.jobs.RemoveJobScoped(ctx, runID, orgID)
}
func (m *meshRuntime) SetSnapshotDial(pol netguard.Policy) {
	m.jobs.SetSnapshotDial(pol)
}
func (m *meshRuntime) CreateSandbox(ctx context.Context, req *agentpb.CreateSandbox, proxy *docker.SandboxProxyConfig, hooks *docker.SandboxCreateHooks) (*agentpb.CreateSandboxResult, error) {
	return m.jobs.CreateSandbox(ctx, req, proxy, hooks)
}
func (m *meshRuntime) DestroySandbox(ctx context.Context, sandboxID, orgID string) error {
	return m.jobs.DestroySandbox(ctx, sandboxID, orgID)
}
func (m *meshRuntime) DestroyExpiredSandbox(ctx context.Context, sandboxID, containerID string) error {
	return m.jobs.DestroyExpiredSandbox(ctx, sandboxID, containerID)
}
func (m *meshRuntime) ListSandboxes(ctx context.Context) ([]*agentpb.RunningSandbox, error) {
	return m.jobs.ListSandboxes(ctx)
}
func (m *meshRuntime) ListAllowlistSandboxes(ctx context.Context) ([]docker.SandboxAllowlistContainer, error) {
	return m.jobs.ListAllowlistSandboxes(ctx)
}
func (m *meshRuntime) SandboxExec(ctx context.Context, req *agentpb.SandboxExecStart, emit func(*agentpb.SandboxExecOutput) bool) error {
	return m.jobs.SandboxExec(ctx, req, emit)
}
func (m *meshRuntime) SandboxFileOp(ctx context.Context, req *agentpb.SandboxFileOp) (*agentpb.SandboxFileResult, error) {
	return m.jobs.SandboxFileOp(ctx, req)
}
func (m *meshRuntime) SandboxPublishStatic(ctx context.Context, sandboxID, orgID, name string, dst io.Writer) (bool, error) {
	return m.jobs.SandboxPublishStatic(ctx, sandboxID, orgID, name, dst)
}
func (m *meshRuntime) SandboxStreamReadFile(ctx context.Context, sandboxID, orgID, filePath string, archiveTarGz bool, maxBytes int64, dst io.Writer) (int64, error) {
	return m.jobs.SandboxStreamReadFile(ctx, sandboxID, orgID, filePath, archiveTarGz, maxBytes, dst)
}
func (m *meshRuntime) SandboxStreamWriteFile(ctx context.Context, sandboxID, orgID, filePath string, mode int, archiveTarGz bool, maxBytes int64, src io.Reader) (int64, error) {
	return m.jobs.SandboxStreamWriteFile(ctx, sandboxID, orgID, filePath, mode, archiveTarGz, maxBytes, src)
}
func (m *meshRuntime) SandboxProcessOp(ctx context.Context, req *agentpb.SandboxProcessOp) (*agentpb.SandboxProcessResult, error) {
	return m.jobs.SandboxProcessOp(ctx, req)
}
func (m *meshRuntime) RestoreSandboxStartup(ctx context.Context, sandboxID, orgID string) {
	m.jobs.RestoreSandboxStartup(ctx, sandboxID, orgID)
}
func (m *meshRuntime) SandboxWatchFiles(ctx context.Context, sandboxID, orgID, dirPath string, debounce time.Duration, emit func(sandboxdata.WatchEvent) bool) error {
	return m.jobs.SandboxWatchFiles(ctx, sandboxID, orgID, dirPath, debounce, emit)
}
func (m *meshRuntime) SandboxCodeOp(ctx context.Context, req *agentpb.SandboxCodeOp) (*agentpb.SandboxCodeResult, error) {
	return m.jobs.SandboxCodeOp(ctx, req)
}
func (m *meshRuntime) SandboxContainerIP(ctx context.Context, sandboxID, orgID string) (netip.Addr, error) {
	return m.jobs.SandboxContainerIP(ctx, sandboxID, orgID)
}
func (m *meshRuntime) SandboxContainerIPs(ctx context.Context, sandboxID, orgID string) ([]netip.Addr, error) {
	return m.jobs.SandboxContainerIPs(ctx, sandboxID, orgID)
}
func (m *meshRuntime) SandboxNetworkGateway(ctx context.Context) (netip.Addr, error) {
	return m.jobs.SandboxNetworkGateway(ctx)
}
func (m *meshRuntime) EnsureSandboxNetwork(ctx context.Context) (netip.Addr, error) {
	return m.jobs.EnsureSandboxNetwork(ctx)
}
func (m *meshRuntime) EnsureSandboxNetworkFor(ctx context.Context, sandboxID string) (string, string, netip.Addr, error) {
	return m.jobs.EnsureSandboxNetworkFor(ctx, sandboxID)
}
func (m *meshRuntime) ReapOrphanSandboxNetworks(ctx context.Context) int {
	return m.jobs.ReapOrphanSandboxNetworks(ctx)
}
func (m *meshRuntime) SandboxSnapshot(ctx context.Context, req *agentpb.SandboxSnapshotOp) (*agentpb.SandboxSnapshotResult, error) {
	return m.jobs.SandboxSnapshot(ctx, req)
}
func (m *meshRuntime) SyncSandboxPool(ctx context.Context, req *agentpb.SandboxPoolSync) error {
	return m.jobs.SyncSandboxPool(ctx, req)
}
func (m *meshRuntime) SandboxStats(ctx context.Context) ([]*agentpb.SandboxStats, error) {
	return m.jobs.SandboxStats(ctx)
}
func (m *meshRuntime) SandboxUsage(ctx context.Context, req *agentpb.SandboxUsage) (*agentpb.SandboxUsageResult, error) {
	return m.jobs.SandboxUsage(ctx, req)
}
func (m *meshRuntime) ProbeSandboxCheckpoint(ctx context.Context) bool {
	return m.jobs.ProbeSandboxCheckpoint(ctx)
}
func (m *meshRuntime) StopSandbox(ctx context.Context, req *agentpb.StopSandbox) error {
	return m.jobs.StopSandbox(ctx, req)
}
func (m *meshRuntime) StartSandbox(ctx context.Context, req *agentpb.StartSandbox, proxy *docker.SandboxProxyConfig, hooks *docker.SandboxCreateHooks) (*agentpb.StartSandboxResult, error) {
	return m.jobs.StartSandbox(ctx, req, proxy, hooks)
}
func (m *meshRuntime) PauseSandbox(ctx context.Context, req *agentpb.PauseSandbox) (*agentpb.PauseSandboxResult, error) {
	return m.jobs.PauseSandbox(ctx, req)
}
func (m *meshRuntime) ResumeSandbox(ctx context.Context, req *agentpb.ResumeSandbox, proxy *docker.SandboxProxyConfig, hooks *docker.SandboxCreateHooks) (*agentpb.ResumeSandboxResult, error) {
	return m.jobs.ResumeSandbox(ctx, req, proxy, hooks)
}
func (m *meshRuntime) RevertSandbox(ctx context.Context, req *agentpb.RevertSandbox) error {
	return m.jobs.RevertSandbox(ctx, req)
}
func (m *meshRuntime) ForkSandbox(ctx context.Context, req *agentpb.ForkSandbox, proxy *docker.SandboxProxyConfig, hooks *docker.SandboxCreateHooks) (*agentpb.CreateSandboxResult, error) {
	return m.jobs.ForkSandbox(ctx, req, proxy, hooks)
}
func (m *meshRuntime) RemoveVolumes(ctx context.Context, req *agentpb.RemoveVolumes) ([]string, error) {
	return m.rt().RemoveVolumes(ctx, req)
}
func (m *meshRuntime) RemoveNetwork(ctx context.Context, req *agentpb.RemoveNetwork) error {
	return m.rt().RemoveNetwork(ctx, req)
}
func (m *meshRuntime) Cleanup(ctx context.Context, req *agentpb.NodeCleanup, protected []string) *agentpb.NodeCleanupResult {
	return m.rt().Cleanup(ctx, req, protected)
}
func (m *meshRuntime) RemoveOrphanVolume(ctx context.Context, name string) error {
	return m.rt().RemoveOrphanVolume(ctx, name)
}
func (m *meshRuntime) StorageUsage(ctx context.Context, req *agentpb.StorageReport, protected []string) (*docker.StorageUsage, error) {
	return m.rt().StorageUsage(ctx, req, protected)
}
func (m *meshRuntime) StorageCleanup(ctx context.Context, req *agentpb.StorageCleanup, protected []string) *agentpb.StorageCleanupResult {
	return m.rt().StorageCleanup(ctx, req, protected)
}
func (m *meshRuntime) BuildkitVolumes(ctx context.Context) ([]docker.BuildkitVolume, error) {
	return m.rt().BuildkitVolumes(ctx)
}
func (m *meshRuntime) VolumeUsage(ctx context.Context, names []string) (map[string]int64, time.Time, error) {
	return m.rt().VolumeUsage(ctx, names)
}

func (m *meshRuntime) DiagnoseInstance(ctx context.Context, req *agentpb.DiagnoseInstance) (*agentpb.DiagnoseInstanceResult, error) {
	return m.rt().DiagnoseInstance(ctx, req)
}

// The teardown commands must reach Docker through the runtime the agent really uses.
var (
	_ InstanceRemover     = (*meshRuntime)(nil)
	_ DataRemover         = (*meshRuntime)(nil)
	_ NodeCleaner         = (*meshRuntime)(nil)
	_ InstanceRemover     = (*docker.Runtime)(nil)
	_ DataRemover         = (*docker.Runtime)(nil)
	_ NodeCleaner         = (*docker.Runtime)(nil)
	_ VolumeMeasurer      = (*meshRuntime)(nil)
	_ VolumeMeasurer      = (*docker.Runtime)(nil)
	_ JobRunner           = (*meshRuntime)(nil)
	_ JobRunner           = (*docker.Runtime)(nil)
	_ CacheCleaner        = (*buildclient.Client)(nil)
	_ CacheMeter          = (*buildclient.Client)(nil)
	_ StorageMeter        = (*meshRuntime)(nil)
	_ StorageMeter        = (*docker.Runtime)(nil)
	_ SystemMemoryReader  = (*meshRuntime)(nil)
	_ SystemMemoryReader  = (*docker.Runtime)(nil)
	_ HeadscaleNamer      = (*docker.Runtime)(nil)
	_ ImageWriterVerifier = (*meshRuntime)(nil)
	_ ImageWriterVerifier = (*docker.Runtime)(nil)
	_ SandboxRuntime         = (*meshRuntime)(nil)
	_ SandboxRuntime         = (*docker.Runtime)(nil)
	_ EphemeralRunnerRuntime = (*meshRuntime)(nil)
	_ EphemeralRunnerRuntime = (*docker.Runtime)(nil)
)

func (m *meshRuntime) PullImage(ctx context.Context, image string, auth *agentpb.RegistryAuth) error {
	return m.rt().PullImage(ctx, image, auth)
}

// The dispatcher finds these by type assertion; without them production agents (which always
// wrap the runtime) report the checks unavailable.
func (m *meshRuntime) VerifyImageRevision(ctx context.Context, image, expected string) error {
	return m.rt().VerifyImageRevision(ctx, image, expected)
}
func (m *meshRuntime) VerifyImageWriter(ctx context.Context, image, writer string) error {
	return m.rt().VerifyImageWriter(ctx, image, writer)
}
func (m *meshRuntime) ContainerRunning(ctx context.Context, id string) (bool, string, error) {
	return m.rt().ContainerRunning(ctx, id)
}
func (m *meshRuntime) RestartCleanExit(ctx context.Context, id string) (bool, error) {
	return m.rt().RestartCleanExit(ctx, id)
}
func (m *meshRuntime) ContainerHealth(ctx context.Context, id string) (string, string, error) {
	return m.rt().ContainerHealth(ctx, id)
}
func (m *meshRuntime) ContainerEnv(ctx context.Context, id, key string) (string, bool, error) {
	return m.rt().ContainerEnv(ctx, id, key)
}
func (m *meshRuntime) ContainerSecrets(ctx context.Context, id string) ([]string, error) {
	return m.rt().ContainerSecrets(ctx, id)
}

// AddRedact implements dbcontrol.Redactor over the current *docker.Runtime (m.rt(), not a
// snapshot: a mesh join can swap cur, and a call after that must reach the live one).
func (m *meshRuntime) AddRedact(instanceID string, values []string) {
	m.rt().AddRedact(instanceID, values)
}
func (m *meshRuntime) Logs(ctx context.Context, req *agentpb.StreamLogs, emit func(docker.LogLine)) error {
	return m.rt().Logs(ctx, req, emit)
}
func (m *meshRuntime) Events(ctx context.Context, emit func(*agentpb.ContainerEvent)) error {
	return m.rt().Events(ctx, emit)
}
func (m *meshRuntime) Stats(ctx context.Context) ([]*agentpb.ContainerStats, error) {
	return m.rt().Stats(ctx)
}
func (m *meshRuntime) SystemMemory(ctx context.Context) (docker.SystemMemory, error) {
	return m.rt().SystemMemory(ctx)
}
func (m *meshRuntime) SetHeadscaleContainer(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.headscale = name
	m.cur.SetHeadscaleContainer(name)
}
func (m *meshRuntime) RunEphemeralRunner(ctx context.Context, req *agentpb.RunEphemeralRunner, opts docker.RunnerRuntimeOpts) (*agentpb.EphemeralRunnerResult, error) {
	return m.rt().RunEphemeralRunner(ctx, req, opts)
}
func (m *meshRuntime) StopEphemeralRunner(ctx context.Context, jobID, orgID string) error {
	return m.rt().StopEphemeralRunner(ctx, jobID, orgID)
}

// ---------- mesh membership ----------

// meshNode tracks this node's mesh address and relay state for Hello and Heartbeat.
type meshNode struct {
	joiner  *mesh.Joiner
	dataDir string
	rt      Runtime
	// prepareBoot makes the mesh address safe to publish on at the next boot (meshboot.go);
	// nil when the agent does not manage the host.
	prepareBoot func(context.Context)

	mu       sync.Mutex
	backend  string // current backend IP (what new ports publish on)
	explicit bool   // --backend-ip was given: never switch
	meshIP   string
	relayed  bool
	joined   bool
}

func (m *meshNode) snapshot() (backend, meshIP string, relayed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.backend, m.meshIP, m.relayed
}

// helloVersionBudget bounds the status read a Hello may wait for.
const helloVersionBudget = 3 * time.Second

// tailscaleVersion is the Tailscale version for Hello. Only the first one has to run
// `tailscale status`; later the mesh loop has read it.
func (m *meshNode) tailscaleVersion(ctx context.Context) string {
	if v := m.joiner.Version(); v != "" || m.joiner == nil {
		return v
	}
	ctx, cancel := context.WithTimeout(ctx, helloVersionBudget)
	defer cancel()
	_, _ = m.joiner.Status(ctx)
	return m.joiner.Version()
}

// join runs `tailscale up`, records the result and moves the backend address to the mesh IP.
func (m *meshNode) join(ctx context.Context, req *agentpb.JoinMesh, hostname string) (*agentpb.MeshResult, error) {
	if err := m.joiner.Join(ctx, &mesh.Request{
		LoginServer: req.GetLoginServer(), AuthKey: req.GetAuthKey(), Tags: req.GetTags(), Hostname: hostname,
	}); err != nil {
		return nil, err
	}
	var ip string
	var err error
	// tailscaled may need a moment after `up` returns to report its address.
	for range 20 {
		if ip, err = m.joiner.MeshIP(ctx); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if err != nil {
		return nil, fmt.Errorf("joined, but no mesh IP: %w", err)
	}
	if err := saveMeshState(m.dataDir, &meshState{LoginServer: req.GetLoginServer(), MeshIP: ip, JoinedAt: time.Now().UTC()}); err != nil {
		return nil, fmt.Errorf("save mesh state: %w", err)
	}
	if m.prepareBoot != nil {
		m.prepareBoot(ctx)
	}
	if err := m.useBackend(ctx, ip); err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	relayed, _, _ := m.joiner.Relayed(rctx)
	cancel()
	m.mu.Lock()
	m.meshIP, m.relayed, m.joined = ip, relayed, true
	m.mu.Unlock()
	return &agentpb.MeshResult{MeshIp: ip, Relayed: relayed}, nil
}

func (m *meshNode) useBackend(ctx context.Context, ip string) error {
	m.mu.Lock()
	explicit, cur := m.explicit, m.backend
	m.mu.Unlock()
	if explicit || cur == ip {
		return nil
	}
	if sw, ok := m.rt.(BackendSwitcher); ok {
		if err := sw.SetBackendIP(ctx, ip); err != nil {
			return fmt.Errorf("publish on the mesh IP: %w", err)
		}
	}
	m.mu.Lock()
	m.backend = ip
	m.mu.Unlock()
	return nil
}

// refresh re-reads the mesh IP and relay state (periodically, once joined).
func (m *meshNode) refresh(ctx context.Context) error {
	m.mu.Lock()
	joined := m.joined
	m.mu.Unlock()
	if !joined {
		// For the client's version only: a node without Tailscale is no error here.
		_, _ = m.joiner.Status(ctx)
		return nil
	}
	ip, err := m.joiner.MeshIP(ctx)
	if err != nil {
		return err
	}
	if err := m.useBackend(ctx, ip); err != nil {
		return err
	}
	relayed, checked, err := m.joiner.Relayed(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.meshIP = ip
	if checked > 0 {
		m.relayed = relayed
	}
	m.mu.Unlock()
	return nil
}

// meshHostname is the Headscale name for a node id (a DNS label).
func meshHostname(nodeID string) string {
	var b strings.Builder
	b.WriteString("berth-")
	for _, r := range strings.ToLower(nodeID) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := b.String()
	if len(s) > 63 {
		s = s[:63]
	}
	return strings.TrimRight(s, "-")
}

// ---------- private registry ----------

var registryHostRE = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?|\[[0-9A-Fa-f:.]+\]):[0-9]{1,5}$`)

// TrustRegistry writes the panel CA as <certsDir>/<server>/ca.crt so the local Docker daemon
// accepts the panel registry's certificate (Docker reads certs.d on every connection). The CA
// comes from node.json, which was pinned by fingerprint at enrollment.
func TrustRegistry(certsDir, server string, caPEM []byte) error {
	if !registryHostRE.MatchString(server) || strings.Contains(server, "..") {
		return fmt.Errorf("invalid registry address %q", server)
	}
	if len(caPEM) == 0 {
		return errors.New("no CA certificate")
	}
	dir := filepath.Join(certsDir, server)
	path := filepath.Join(dir, "ca.crt")
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, caPEM) {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, caPEM, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (d *dispatcher) trustRegistry(auth *agentpb.RegistryAuth) error {
	if auth.GetServer() == "" || d.certsDir == "" || d.caPEM == nil {
		return nil
	}
	return TrustRegistry(d.certsDir, auth.GetServer(), d.caPEM())
}

// ImagePusher pushes a locally loaded image (Deps.Pusher; default: the local Docker daemon).
type ImagePusher interface {
	PushImage(ctx context.Context, image string, auth *agentpb.RegistryAuth) error
}

// dockerPusher pushes through dockerd, which trusts the registry CA via certs.d. BuildKit runs
// in its own container and would need the CA in its config to push directly.
type dockerPusher struct{ cli *client.Client }

func newDockerPusher(ec engine.Config) (*dockerPusher, error) {
	cli, err := ec.NewClient()
	if err != nil {
		return nil, err
	}
	return &dockerPusher{cli: cli}, nil
}

func (p *dockerPusher) Close() error { return p.cli.Close() }

func (p *dockerPusher) PushImage(ctx context.Context, image string, auth *agentpb.RegistryAuth) error {
	enc := ""
	if auth != nil {
		var err error
		enc, err = authconfig.Encode(registry.AuthConfig{Username: auth.GetUsername(), Password: auth.GetPassword(), ServerAddress: auth.GetServer()})
		if err != nil {
			return err
		}
	}
	resp, err := p.cli.ImagePush(ctx, image, client.ImagePushOptions{RegistryAuth: enc})
	if err != nil {
		return fmt.Errorf("push %s: %w", image, err)
	}
	defer resp.Close()
	if err := resp.Wait(ctx); err != nil {
		return fmt.Errorf("push %s: %w", image, err)
	}
	return nil
}
