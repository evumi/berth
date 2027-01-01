package sandboxes

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	sandboxHomeDir       = "/home/user"
	startupStatusTimeout = 3 * time.Second
)

// startupSpec is a validated startup process together with its plain env, which never leaves this
// package except sealed or inside the agent command.
type startupSpec struct {
	spec   *core.SandboxStartup
	env    map[string]string
	redact []string
}

// newStartup validates the startup process of a create request; nil input yields an empty spec.
func newStartup(in *core.SandboxStartupInput) (startupSpec, error) {
	if in == nil {
		return startupSpec{}, nil
	}
	if len(in.Argv) == 0 || in.Argv[0] == "" {
		return startupSpec{}, invalid("startup.argv", "startup.argv must name a program")
	}
	if len(in.Argv) > maxExecArgs {
		return startupSpec{}, invalid("startup.argv", fmt.Sprintf("startup.argv has more than %d elements", maxExecArgs))
	}
	total := 0
	for _, a := range in.Argv {
		if strings.ContainsRune(a, 0) {
			return startupSpec{}, invalid("startup.argv", "startup.argv contains a NUL byte")
		}
		total += len(a)
	}
	if total > maxExecCmdBytes {
		return startupSpec{}, invalid("startup.argv", fmt.Sprintf("startup.argv exceeds %d bytes", maxExecCmdBytes))
	}
	cwd := in.Cwd
	if cwd == "" {
		cwd = sandboxHomeDir
	}
	if len(cwd) > maxFilePathLen || !path.IsAbs(cwd) || path.Clean(cwd) != cwd || strings.ContainsRune(cwd, 0) {
		return startupSpec{}, invalid("startup.cwd", "startup.cwd must be a clean absolute path")
	}
	restart := in.Restart
	if restart == "" {
		restart = core.SandboxRestartAlways
	}
	switch restart {
	case core.SandboxRestartNever, core.SandboxRestartOnFailure, core.SandboxRestartAlways:
	default:
		return startupSpec{}, invalid("startup.restart", "startup.restart must be never, on-failure, or always")
	}
	meta, redact, err := validateEnv(in.Env, "startup.env")
	if err != nil {
		return startupSpec{}, err
	}
	return startupSpec{
		spec:   &core.SandboxStartup{Argv: slices.Clone(in.Argv), Cwd: cwd, Env: meta, Restart: restart},
		env:    maps.Clone(in.Env),
		redact: redact,
	}, nil
}

func (s startupSpec) proto() *agentpb.SandboxStartup {
	if s.spec == nil {
		return nil
	}
	return &agentpb.SandboxStartup{Argv: s.spec.Argv, Cwd: s.spec.Cwd, Env: s.env, Restart: string(s.spec.Restart)}
}

func (m *Manager) sealStartupEnv(ctx context.Context, orgID, sandboxID string, s startupSpec) (ct, nonce []byte, err error) {
	if len(s.env) == 0 {
		return nil, nil, nil
	}
	if m.secrets == nil {
		return nil, nil, &UnavailableError{Message: "secret encryption is unavailable"}
	}
	raw, err := json.Marshal(s.env)
	if err != nil {
		return nil, nil, fmt.Errorf("encode sandbox startup env: %w", err)
	}
	ct, nonce, err = m.secrets.SealOrgSecret(ctx, orgID, sandboxStartupEnvPurpose, sandboxID, raw)
	clear(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("seal sandbox startup env: %w", err)
	}
	return ct, nonce, nil
}

// openStartup rebuilds the startup process of a saved sandbox for the next start.
func (m *Manager) openStartup(ctx context.Context, orgID string, sbx *core.Sandbox) (startupSpec, error) {
	if sbx.Startup == nil {
		return startupSpec{}, nil
	}
	var env map[string]string
	if len(sbx.StartupEnvCiphertext) > 0 {
		if m.secrets == nil {
			return startupSpec{}, &UnavailableError{Message: "secret decryption is unavailable"}
		}
		raw, err := m.secrets.OpenOrgSecret(ctx, orgID, sandboxStartupEnvPurpose, sbx.ID, sbx.StartupEnvCiphertext, sbx.StartupEnvNonce)
		if err != nil {
			return startupSpec{}, fmt.Errorf("open sandbox startup env: %w", err)
		}
		err = json.Unmarshal(raw, &env)
		clear(raw)
		if err != nil {
			return startupSpec{}, fmt.Errorf("decode sandbox startup env: %w", err)
		}
	}
	return newStartup(&core.SandboxStartupInput{Argv: sbx.Startup.Argv, Cwd: sbx.Startup.Cwd, Env: env, Restart: sbx.Startup.Restart})
}

// AttachStartupStatus reads the startup process state from the node into sbx. Unlike process
// operations it does not count as activity, so watching a sandbox never keeps it awake.
func (m *Manager) AttachStartupStatus(ctx context.Context, sbx *core.Sandbox) {
	if sbx == nil || sbx.Startup == nil {
		return
	}
	st := *sbx.Startup
	st.Status = &core.SandboxStartupStatus{State: "stopped"}
	sbx.Startup = &st
	if sbx.Status != core.SandboxRunning {
		return
	}
	st.Status.State = "unknown"
	if m.agents == nil || sbx.NodeID == "" {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, startupStatusTimeout)
	defer cancel()
	res, err := m.agents.Send(cctx, sbx.NodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_SandboxProcessOp{SandboxProcessOp: &agentpb.SandboxProcessOp{
			SandboxId: sbx.ID, OrgId: sbx.OrgID, Op: "get", ProcessId: core.SandboxStartupProcessID,
		}},
	})
	if err != nil || !res.GetOk() {
		return
	}
	p := protoProcToCore(res.GetSandboxProcess().GetProcess())
	if p == nil {
		return
	}
	st.Status.State = p.Status
	st.Status.RestartCount = p.RestartCount
	st.Status.StartedAt = p.StartedAt
	st.Status.ExitedAt = p.ExitedAt
	st.Status.NextRestartAt = p.NextRestartAt
	if !p.ExitedAt.IsZero() {
		code := p.ExitCode
		st.Status.ExitCode = &code
	}
}
