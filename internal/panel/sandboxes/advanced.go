package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
)

// ProcessStartInput describes a managed background process to start in a running sandbox (P2e).
type ProcessStartInput struct {
	Argv []string          `json:"argv,omitempty"`
	Cmd  string            `json:"cmd,omitempty"`
	Cwd  string            `json:"cwd,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
	Tag  string            `json:"tag,omitempty"`
}

// CodeContextInput describes a stateful code-interpreter context to create (P2e).
type CodeContextInput struct {
	Language string            `json:"language,omitempty"`
	Cwd      string            `json:"cwd,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
}

// CodeRunInput describes a stateful code execution request (P2e).
type CodeRunInput struct {
	ContextID string            `json:"context_id,omitempty"`
	Language  string            `json:"language,omitempty"`
	Code      string            `json:"code"`
	Env       map[string]string `json:"env,omitempty"`
	TimeoutMS int               `json:"timeout_ms,omitempty"`
}

func (m *Manager) sendProcessOp(ctx context.Context, orgID, sandboxID string, op *agentpb.SandboxProcessOp) (*agentpb.SandboxProcessResult, error) {
	sbx, err := m.store.Org(orgID).Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if sbx.Status != core.SandboxRunning {
		return nil, &StateError{Message: fmt.Sprintf("sandbox is %s; processes require a running sandbox", sbx.Status)}
	}
	if m.agents == nil || sbx.NodeID == "" {
		return nil, &UnavailableError{Message: "sandbox agent is unavailable"}
	}
	op.SandboxId = sandboxID
	op.OrgId = orgID
	var envSecrets []string
	for k, v := range op.GetEnv() {
		if v != "" && !core.PublicLogVariable(k, v) {
			envSecrets = append(envSecrets, v)
		}
	}
	res, err := m.agents.Send(ctx, sbx.NodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_SandboxProcessOp{SandboxProcessOp: op},
	})
	if err != nil {
		return nil, mapAgentTransportErr("sandbox process", err)
	}
	if !res.GetOk() {
		return nil, mapAgentFailure(scrubSecrets(res.GetError(), envSecrets...))
	}
	m.touchActivity(ctx, orgID, sbx)
	return res.GetSandboxProcess(), nil
}

func (m *Manager) StartProcess(ctx context.Context, orgID, sandboxID string, in ProcessStartInput) (*core.SandboxProcess, error) {
	r, err := m.sendProcessOp(ctx, orgID, sandboxID, &agentpb.SandboxProcessOp{
		Op:   "start",
		Argv: in.Argv,
		Cmd:  in.Cmd,
		Cwd:  in.Cwd,
		Env:  in.Env,
		Tag:  in.Tag,
	})
	if err != nil {
		return nil, err
	}
	return protoProcToCore(r.GetProcess()), nil
}

func (m *Manager) ListProcesses(ctx context.Context, orgID, sandboxID string) ([]core.SandboxProcess, error) {
	r, err := m.sendProcessOp(ctx, orgID, sandboxID, &agentpb.SandboxProcessOp{Op: "list"})
	if err != nil {
		return nil, err
	}
	out := make([]core.SandboxProcess, 0, len(r.GetProcesses()))
	for _, p := range r.GetProcesses() {
		if cp := protoProcToCore(p); cp != nil {
			out = append(out, *cp)
		}
	}
	return out, nil
}

func (m *Manager) GetProcess(ctx context.Context, orgID, sandboxID, procID string) (*core.SandboxProcess, error) {
	r, err := m.sendProcessOp(ctx, orgID, sandboxID, &agentpb.SandboxProcessOp{Op: "get", ProcessId: procID})
	if err != nil {
		return nil, err
	}
	return protoProcToCore(r.GetProcess()), nil
}

func (m *Manager) ProcessLogs(ctx context.Context, orgID, sandboxID, procID string, tailBytes int) ([]byte, error) {
	r, err := m.sendProcessOp(ctx, orgID, sandboxID, &agentpb.SandboxProcessOp{Op: "logs", ProcessId: procID, TailBytes: int32(tailBytes)})
	if err != nil {
		return nil, err
	}
	return r.GetLogs(), nil
}

func (m *Manager) SendProcessInput(ctx context.Context, orgID, sandboxID, procID string, data []byte) error {
	_, err := m.sendProcessOp(ctx, orgID, sandboxID, &agentpb.SandboxProcessOp{Op: "input", ProcessId: procID, StdinData: data})
	return err
}

func (m *Manager) SignalProcess(ctx context.Context, orgID, sandboxID, procID, signal string) error {
	_, err := m.sendProcessOp(ctx, orgID, sandboxID, &agentpb.SandboxProcessOp{Op: "signal", ProcessId: procID, Signal: signal})
	return err
}

func (m *Manager) KillProcess(ctx context.Context, orgID, sandboxID, procID string) error {
	_, err := m.sendProcessOp(ctx, orgID, sandboxID, &agentpb.SandboxProcessOp{Op: "kill", ProcessId: procID})
	return err
}

func (m *Manager) sendCodeOp(ctx context.Context, orgID, sandboxID string, op *agentpb.SandboxCodeOp) (*agentpb.SandboxCodeResult, error) {
	sbx, err := m.store.Org(orgID).Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if sbx.Status != core.SandboxRunning {
		return nil, &StateError{Message: fmt.Sprintf("sandbox is %s; code execution requires a running sandbox", sbx.Status)}
	}
	if m.agents == nil || sbx.NodeID == "" {
		return nil, &UnavailableError{Message: "sandbox agent is unavailable"}
	}
	op.SandboxId = sandboxID
	op.OrgId = orgID
	var envSecrets []string
	for k, v := range op.GetEnv() {
		if v != "" && !core.PublicLogVariable(k, v) {
			envSecrets = append(envSecrets, v)
		}
	}
	res, err := m.agents.Send(ctx, sbx.NodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_SandboxCodeOp{SandboxCodeOp: op},
	})
	if err != nil {
		return nil, mapAgentTransportErr("sandbox code interpreter", err)
	}
	if !res.GetOk() {
		return nil, mapAgentFailure(scrubSecrets(res.GetError(), envSecrets...))
	}
	m.touchActivity(ctx, orgID, sbx)
	if op.Op == "run_code" {
		m.RecordPanelExecDelta(sandboxID)
	}
	return res.GetSandboxCode(), nil
}

func (m *Manager) CreateCodeContext(ctx context.Context, orgID, sandboxID string, in CodeContextInput) (*core.SandboxCodeContext, error) {
	r, err := m.sendCodeOp(ctx, orgID, sandboxID, &agentpb.SandboxCodeOp{
		Op:       "create_context",
		Language: in.Language,
		Cwd:      in.Cwd,
		Env:      in.Env,
	})
	if err != nil {
		return nil, err
	}
	return protoCodeCtxToCore(r.GetContext()), nil
}

func (m *Manager) ListCodeContexts(ctx context.Context, orgID, sandboxID string) ([]core.SandboxCodeContext, error) {
	r, err := m.sendCodeOp(ctx, orgID, sandboxID, &agentpb.SandboxCodeOp{Op: "list_contexts"})
	if err != nil {
		return nil, err
	}
	out := make([]core.SandboxCodeContext, 0, len(r.GetContexts()))
	for _, c := range r.GetContexts() {
		if cc := protoCodeCtxToCore(c); cc != nil {
			out = append(out, *cc)
		}
	}
	return out, nil
}

func (m *Manager) DeleteCodeContext(ctx context.Context, orgID, sandboxID, ctxID string) error {
	_, err := m.sendCodeOp(ctx, orgID, sandboxID, &agentpb.SandboxCodeOp{Op: "delete_context", ContextId: ctxID})
	return err
}

func (m *Manager) RestartCodeContext(ctx context.Context, orgID, sandboxID, ctxID string) (*core.SandboxCodeContext, error) {
	r, err := m.sendCodeOp(ctx, orgID, sandboxID, &agentpb.SandboxCodeOp{Op: "restart_context", ContextId: ctxID})
	if err != nil {
		return nil, err
	}
	return protoCodeCtxToCore(r.GetContext()), nil
}

func (m *Manager) RunCode(ctx context.Context, orgID, sandboxID string, in CodeRunInput) (*core.SandboxCodeRunResult, error) {
	r, err := m.sendCodeOp(ctx, orgID, sandboxID, &agentpb.SandboxCodeOp{
		Op:        "run_code",
		ContextId: in.ContextID,
		Language:  in.Language,
		Code:      in.Code,
		Env:       in.Env,
		TimeoutMs: int32(in.TimeoutMS),
	})
	if err != nil {
		return nil, err
	}
	out := &core.SandboxCodeRunResult{
		Stdout:         r.GetStdout(),
		Stderr:         r.GetStderr(),
		ExecutionCount: int(r.GetExecutionCount()),
		DurationMS:     r.GetDurationMs(),
	}
	if r.GetContext() != nil {
		out.ContextID = r.GetContext().GetId()
	}
	for _, item := range r.GetResults() {
		out.Results = append(out.Results, core.SandboxCodeOutputItem{
			Text:       item.GetText(),
			HTML:       item.GetHtml(),
			Markdown:   item.GetMarkdown(),
			SVG:        item.GetSvg(),
			PNGBase64:  item.GetPngBase64(),
			JPEGBase64: item.GetJpegBase64(),
			JSON:       item.GetJson(),
		})
	}
	if r.GetError() != nil {
		out.Error = &core.SandboxCodeError{
			Name:      r.GetError().GetName(),
			Value:     r.GetError().GetValue(),
			Traceback: r.GetError().GetTraceback(),
		}
	}
	return out, nil
}

func mapAgentTransportErr(op string, err error) error {
	switch {
	case errors.Is(err, agentsrv.ErrNodeOffline):
		return &UnavailableError{Message: "sandbox worker node is offline", Err: err}
	case errors.Is(err, agentsrv.ErrSandboxesUnsupported):
		return &UnavailableError{Message: agentsrv.ErrSandboxesUnsupported.Error(), Err: err}
	case errors.Is(err, context.DeadlineExceeded):
		return &UnavailableError{Message: op + " timed out waiting for the worker node", Err: err}
	case errors.Is(err, context.Canceled):
		return &UnavailableError{Message: op + " was canceled", Err: err}
	default:
		return &UnavailableError{Message: op + " failed to reach worker node", Err: err}
	}
}

func mapAgentFailure(msg string) error {
	low := strings.ToLower(msg)
	if strings.Contains(low, "not found") {
		return core.ErrNotFound
	}
	if strings.Contains(low, "unsupported") || strings.Contains(low, "not supported") || strings.Contains(low, "not available") {
		return &UnavailableError{Message: msg}
	}
	return invalid("request", msg)
}

func protoProcToCore(p *agentpb.SandboxProcessInfo) *core.SandboxProcess {
	if p == nil {
		return nil
	}
	out := &core.SandboxProcess{

		ID:         p.GetId(),
		Tag:        p.GetTag(),
		CmdSummary: p.GetCmdSummary(),
		Status:     p.GetStatus(),
		ExitCode:   int(p.GetExitCode()),

		RestartCount: int(p.GetRestartCount()),
	}
	if p.GetNextRestartUnix() > 0 {
		out.NextRestartAt = time.Unix(p.GetNextRestartUnix(), 0).UTC()
	}
	if p.GetStartedUnix() > 0 {
		out.StartedAt = time.Unix(p.GetStartedUnix(), 0).UTC()
	}
	if p.GetExitedUnix() > 0 {
		out.ExitedAt = time.Unix(p.GetExitedUnix(), 0).UTC()
	}
	return out
}

func protoCodeCtxToCore(c *agentpb.SandboxCodeContext) *core.SandboxCodeContext {
	if c == nil {
		return nil
	}
	out := &core.SandboxCodeContext{
		ID:       c.GetId(),
		Language: c.GetLanguage(),
		Cwd:      c.GetCwd(),
		Status:   c.GetStatus(),
	}
	if c.GetCreatedUnix() > 0 {
		out.CreatedAt = time.Unix(c.GetCreatedUnix(), 0).UTC()
	}
	return out
}
