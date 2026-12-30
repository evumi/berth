package agent

import (
	"github.com/evumi/berth/internal/agent/dbcontrol"
	"github.com/evumi/berth/internal/agent/health"
)

// The agent finds optional runtime features by type assertion on its runtime, which in
// production is the *meshRuntime wrapper, not *docker.Runtime. A method docker.Runtime gains
// but meshRuntime does not forward makes the feature silently "not available on this node"
// (instance diagnostics shipped that way once), so every interface asserted on the runtime is
// pinned here.
var (
	_ BackendSwitcher           = (*meshRuntime)(nil)
	_ ContainerRecoverer        = (*meshRuntime)(nil)
	_ DataRemover               = (*meshRuntime)(nil)
	_ EphemeralRunnerRuntime    = (*meshRuntime)(nil)
	_ Execer                    = (*meshRuntime)(nil)
	_ ImageWriterVerifier       = (*meshRuntime)(nil)
	_ InstanceDiagnoser         = (*meshRuntime)(nil)
	_ InstanceRemover           = (*meshRuntime)(nil)
	_ JobRunner                 = (*meshRuntime)(nil)
	_ NodeCleaner               = (*meshRuntime)(nil)
	_ RecoverableJobRunner      = (*meshRuntime)(nil)
	_ SandboxCodeRuntime        = (*meshRuntime)(nil)
	_ SandboxLifecycleRuntime   = (*meshRuntime)(nil)
	_ SandboxProcessRuntime     = (*meshRuntime)(nil)
	_ SandboxRuntime            = (*meshRuntime)(nil)
	_ SandboxStreamRuntime      = (*meshRuntime)(nil)
	_ SandboxWatchRuntime       = (*meshRuntime)(nil)
	_ StorageMeter              = (*meshRuntime)(nil)
	_ SystemMemoryReader        = (*meshRuntime)(nil)
	_ HeadscaleNamer            = (*meshRuntime)(nil)
	_ VolumeMeasurer            = (*meshRuntime)(nil)
	_ health.ContainerSecrets   = (*meshRuntime)(nil)
	_ health.ContainerRestarter = (*meshRuntime)(nil)
	_ dbcontrol.Redactor        = (*meshRuntime)(nil)
)
