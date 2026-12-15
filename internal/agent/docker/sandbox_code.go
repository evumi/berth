package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

//go:embed berth_kerneld.py
var embeddedKernelDaemon []byte

const (
	sandboxKernelSocket      = "/tmp/.berth-kerneld.sock"
	sandboxMaxCodeOpsPerBox  = 4
	sandboxMaxCodeImageBytes = 2 << 20 // 2 MiB decoded PNG/JPEG cap
)

var (
	pngMagic  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	jpegMagic = []byte{0xff, 0xd8, 0xff}
)

// ErrSandboxCodeContextNotFound indicates the requested stateful code context does not exist.
var ErrSandboxCodeContextNotFound = errors.New("sandbox code context not found")

// Fixed constant Python probe that verifies an active Unix socket listener (unlinking stale sockets).
const sandboxKernelProbePy = `
import os, socket, sys
p = sys.argv[1]
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.settimeout(1.0)
try:
    s.connect(p)
    s.close()
    sys.exit(0)
except OSError:
    try:
        s.close()
    except OSError:
        pass
    try:
        if os.path.exists(p):
            os.unlink(p)
    except OSError:
        pass
    sys.exit(1)
`

// Fixed constant Python Unix-socket client executed inside the container; reads JSON payload on
// stdin (never argv) and prints JSON response on stdout. Exits 75 when the daemon socket is absent
// or unreachable so the agent can start/restart the daemon lazily without a separate probe exec.
const sandboxKernelClientPy = `
import socket, sys
sock_path = sys.argv[1]
payload = sys.stdin.buffer.read().strip() + b"\n"
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.settimeout(float(sys.argv[2]))
try:
    s.connect(sock_path)
except (FileNotFoundError, ConnectionRefusedError):
    s.close()
    sys.exit(75)
s.sendall(payload)
buf = bytearray()
while len(buf) < 8 * 1024 * 1024:
    chunk = s.recv(65536)
    if not chunk:
        break
    buf.extend(chunk)
    if b"\n" in chunk:
        break
s.close()
sys.stdout.buffer.write(buf.split(b"\n", 1)[0])
`

// Fixed constant shell launcher that starts berth_kerneld.py in the background on a local Unix
// socket (/tmp/.berth-kerneld.sock) if it is not already listening.
const sandboxKernelStartScript = `
sock="$1"
daemon="/usr/local/bin/berth_kerneld.py"
if [ ! -f "$daemon" ]; then
  daemon="/tmp/.berth-kerneld.py"
fi
if ! command -v python3 >/dev/null 2>&1; then
  exit 127
fi
nohup python3 "$daemon" "$sock" >/dev/null 2>&1 </dev/null &
i=0
while [ "$i" -lt 40 ]; do
  [ -S "$sock" ] && exit 0
  sleep 0.05
  i=$((i+1))
done
exit 1
`

// Fixed constant atomic staging script for embedded berth_kerneld.py (tmp path in $1).
const sandboxKernelStageScript = `set -e
tmp="$1"
cat > "$tmp"
chmod 0700 -- "$tmp"
mv -f -T -- "$tmp" /tmp/.berth-kerneld.py 2>/dev/null || mv -f -- "$tmp" /tmp/.berth-kerneld.py`

type kernelDaemonResp struct {
	Context        *kernelContextJSON  `json:"context,omitempty"`
	Contexts       []kernelContextJSON `json:"contexts,omitempty"`
	Stdout         string              `json:"stdout,omitempty"`
	Stderr         string              `json:"stderr,omitempty"`
	Results        []kernelOutputJSON  `json:"results,omitempty"`
	Error          *kernelErrorJSON    `json:"error,omitempty"`
	ExecutionCount int32               `json:"execution_count,omitempty"`
	DurationMS     int64               `json:"duration_ms,omitempty"`
	DaemonErr      string              `json:"_error,omitempty"`
	DaemonCode     string              `json:"_code,omitempty"`
}

type kernelContextJSON struct {
	ID          string `json:"id"`
	Language    string `json:"language"`
	Cwd         string `json:"cwd"`
	Status      string `json:"status"`
	CreatedUnix int64  `json:"created_unix"`
}

type kernelOutputJSON struct {
	Text       string `json:"text,omitempty"`
	HTML       string `json:"html,omitempty"`
	Markdown   string `json:"markdown,omitempty"`
	SVG        string `json:"svg,omitempty"`
	PNGBase64  string `json:"png_base64,omitempty"`
	JPEGBase64 string `json:"jpeg_base64,omitempty"`
	JSON       string `json:"json,omitempty"`
}

type kernelErrorJSON struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	Traceback string `json:"traceback"`
}

// SandboxCodeOp runs stateful code-interpreter operations inside a running sandbox over a
// container-local Unix socket (/tmp/.berth-kerneld.sock) with zero external network access.
func (r *Runtime) SandboxCodeOp(ctx context.Context, req *agentpb.SandboxCodeOp) (*agentpb.SandboxCodeResult, error) {
	sbxID := req.GetSandboxId()
	orgID := req.GetOrgId()
	if !sandboxIDRE.MatchString(sbxID) || !sandboxIDRE.MatchString(orgID) {
		return nil, invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	op := req.GetOp()
	if op == "run" {
		op = "run_code"
	}
	switch op {
	case "create_context", "list_contexts", "delete_context", "restart_context", "run_code":
	default:
		return nil, invalid("unsupported code op %q", op)
	}
	cwd := req.GetCwd()
	if cwd != "" && (!path.IsAbs(cwd) || path.Clean(cwd) != cwd || strings.ContainsRune(cwd, 0)) {
		return nil, invalid("cwd must be a clean absolute path")
	}
	timeoutMS := int(req.GetTimeoutMs())
	if timeoutMS <= 0 {
		timeoutMS = 30_000
	}
	if timeoutMS > core.MaxSandboxExecTimeoutMS {
		timeoutMS = core.MaxSandboxExecTimeoutMS
	}
	if len(req.GetCode()) > 256<<10 {
		return nil, invalid("code exceeds 256 KiB")
	}
	for k := range req.GetEnv() {
		if !envKeyRE.MatchString(k) {
			return nil, invalid("env key %q", k)
		}
	}

	r.sbxCodeMu.Lock()
	if r.sbxCodeInflight == nil {
		r.sbxCodeInflight = map[string]int{}
	}
	if r.sbxCodeInflight[sbxID] >= sandboxMaxCodeOpsPerBox {
		r.sbxCodeMu.Unlock()
		return nil, invalid("too many concurrent code interpreter requests on this sandbox (%d max)", sandboxMaxCodeOpsPerBox)
	}
	r.sbxCodeInflight[sbxID]++
	r.sbxCodeMu.Unlock()
	defer func() {
		r.sbxCodeMu.Lock()
		if r.sbxCodeInflight[sbxID]--; r.sbxCodeInflight[sbxID] <= 0 {
			delete(r.sbxCodeInflight, sbxID)
		}
		r.sbxCodeMu.Unlock()
	}()

	ins, err := r.runningSandboxContainer(ctx, sbxID, orgID)
	if err != nil {
		return nil, err
	}
	// Persist private env values introduced via create_context or run_code so subsequent
	// executions against the stateful kernel redact them even without resending env and across
	// agent restarts/reconnects while the container survives (Hard Rule 5).
	if (op == "create_context" || op == "run_code") && len(req.GetEnv()) > 0 {
		if reqSecrets := sandboxSecretsFromEnvMap(req.GetEnv()); len(reqSecrets) > 0 {
			if err := r.rememberSandboxSecrets(sbxID, reqSecrets); err != nil {
				return nil, err
			}
		}
	}
	// Construct redactor immediately so every error/context/image path obeys Hard Rule 5 (B2).
	red := r.sandboxRedactor(sbxID, ins, req.GetEnv())

	r.sbxCodeMu.Lock()
	daemonReady := r.sbxKernelReady[sbxID] == ins.ID
	r.sbxCodeMu.Unlock()

	if !daemonReady {
		if err := r.ensureSandboxKernelDaemon(ctx, sbxID, ins.ID); err != nil {
			return nil, err
		}
	}

	payloadObj := map[string]any{
		"op":         op,
		"context_id": req.GetContextId(),
		"language":   req.GetLanguage(),
		"cwd":        cwd,
		"code":       req.GetCode(),
		"env":        req.GetEnv(),
		"timeout_ms": timeoutMS,
	}
	payload, err := json.Marshal(payloadObj)
	if err != nil {
		return nil, err
	}

	callCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond+5*time.Second)
	defer cancel()
	sockTimeoutSec := fmt.Sprintf("%.2f", float64(timeoutMS)/1000.0+3.0)
	out, code, err := execIO(callCtx, r.cli, ins.ID, SandboxUser,
		[]string{"python3", "-c", sandboxKernelClientPy, sandboxKernelSocket, sockTimeoutSec},
		bytes.NewReader(payload), 8<<20)
	if err == nil && code == 75 && daemonReady {
		// Daemon exited or socket went stale since our last call: restart once before retrying.
		r.sbxCodeMu.Lock()
		if r.sbxKernelReady[sbxID] == ins.ID {
			delete(r.sbxKernelReady, sbxID)
		}
		r.sbxCodeMu.Unlock()
		if err := r.ensureSandboxKernelDaemon(ctx, sbxID, ins.ID); err != nil {
			return nil, err
		}
		out, code, err = execIO(callCtx, r.cli, ins.ID, SandboxUser,
			[]string{"python3", "-c", sandboxKernelClientPy, sandboxKernelSocket, sockTimeoutSec},
			bytes.NewReader(payload), 8<<20)
	}
	if err != nil {
		return nil, fmt.Errorf("code interpreter call: %w", err)
	}
	if code == 127 {
		return nil, ErrSandboxUtilityMissing
	}
	if code != 0 {
		if code == 75 {
			r.sbxCodeMu.Lock()
			if r.sbxKernelReady[sbxID] == ins.ID {
				delete(r.sbxKernelReady, sbxID)
			}
			r.sbxCodeMu.Unlock()
		}
		return nil, fmt.Errorf("code interpreter client failed (exit %d)", code)
	}

	var parsed kernelDaemonResp
	if err := json.Unmarshal(bytes.TrimSpace(out), &parsed); err != nil {
		return nil, fmt.Errorf("decode code interpreter response: %w", err)
	}
	if parsed.DaemonErr != "" {
		if parsed.DaemonCode == "not_found" {
			return nil, ErrSandboxCodeContextNotFound
		}
		return nil, invalid("%s", red.String(parsed.DaemonErr))
	}

	return redactAndConvertCodeResult(&parsed, red), nil
}

func (r *Runtime) ensureSandboxKernelDaemon(ctx context.Context, sandboxID, containerID string) error {
	unlock := r.locks.lock("sbx-kerneld:" + sandboxID)
	defer unlock()

	// Real socket connect probe catches stale dead sockets and cleans them up (B11).
	_, code, err := execIO(ctx, r.cli, containerID, SandboxUser,
		[]string{"python3", "-c", sandboxKernelProbePy, sandboxKernelSocket}, nil, 1024)
	if err == nil && code == 0 {
		r.sbxCodeMu.Lock()
		if r.sbxKernelReady == nil {
			r.sbxKernelReady = map[string]string{}
		}
		r.sbxKernelReady[sandboxID] = containerID
		r.sbxCodeMu.Unlock()
		return nil
	}
	if code == 127 {
		return fmt.Errorf("%w: python3 is required for code interpreter", ErrSandboxUtilityMissing)
	}

	// If the image didn't pre-install /usr/local/bin/berth_kerneld.py, atomically stage our embedded copy.
	_, hasBuiltIn, _ := execIO(ctx, r.cli, containerID, SandboxUser,
		[]string{"/bin/sh", "-c", `[ -f /usr/local/bin/berth_kerneld.py ]`}, nil, 1024)
	if hasBuiltIn != 0 {
		var tmpRand [8]byte
		_, _ = rand.Read(tmpRand[:])
		tmpScript := "/tmp/.berth-kerneld-" + hex.EncodeToString(tmpRand[:]) + ".py"
		_, wcode, werr := execIO(ctx, r.cli, containerID, SandboxUser,
			[]string{"/bin/sh", "-c", sandboxKernelStageScript, "--", tmpScript},
			bytes.NewReader(embeddedKernelDaemon), 4<<10)
		if werr != nil || wcode != 0 {
			return fmt.Errorf("stage sandbox kernel daemon failed (exit %d)", wcode)
		}
	}
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, lcode, lerr := execIO(lctx, r.cli, containerID, SandboxUser,
		[]string{"/bin/sh", "-c", sandboxKernelStartScript, "--", sandboxKernelSocket}, nil, 4<<10)
	if lerr != nil {
		return fmt.Errorf("start sandbox kernel daemon: %w", lerr)
	}
	if lcode == 127 {
		return fmt.Errorf("%w: python3 is required for code interpreter", ErrSandboxUtilityMissing)
	}
	if lcode != 0 {
		return fmt.Errorf("sandbox kernel daemon did not start (exit %d)", lcode)
	}
	r.sbxCodeMu.Lock()
	if r.sbxKernelReady == nil {
		r.sbxKernelReady = map[string]string{}
	}
	r.sbxKernelReady[sandboxID] = containerID
	r.sbxCodeMu.Unlock()
	return nil
}

// sanitizeCodeImageBase64 verifies raw is a valid base64-encoded PNG or JPEG image within size bounds
// and refuses images whose raw or encoded bytes contain any private sandbox secret (Hard Rule 5, B2).
func sanitizeCodeImageBase64(raw, kind string, red *redact.Redactor) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if red != nil && !red.Empty() && red.String(raw) != raw {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(decoded) == 0 || len(decoded) > sandboxMaxCodeImageBytes {
		return ""
	}
	switch kind {
	case "png":
		if !bytes.HasPrefix(decoded, pngMagic) {
			return ""
		}
	case "jpeg":
		if !bytes.HasPrefix(decoded, jpegMagic) {
			return ""
		}
	default:
		return ""
	}
	if red != nil && !red.Empty() && !bytes.Equal(red.Redact(decoded), decoded) {
		return ""
	}
	return raw
}

func redactAndConvertCodeResult(p *kernelDaemonResp, red *redact.Redactor) *agentpb.SandboxCodeResult {
	res := &agentpb.SandboxCodeResult{
		Stdout:         red.String(p.Stdout),
		Stderr:         red.String(p.Stderr),
		ExecutionCount: p.ExecutionCount,
		DurationMs:     p.DurationMS,
	}
	if p.Context != nil {
		res.Context = &agentpb.SandboxCodeContext{
			Id:          red.String(p.Context.ID),
			Language:    red.String(p.Context.Language),
			Cwd:         red.String(p.Context.Cwd),
			Status:      red.String(p.Context.Status),
			CreatedUnix: p.Context.CreatedUnix,
		}
	}
	for _, c := range p.Contexts {
		res.Contexts = append(res.Contexts, &agentpb.SandboxCodeContext{
			Id:          red.String(c.ID),
			Language:    red.String(c.Language),
			Cwd:         red.String(c.Cwd),
			Status:      red.String(c.Status),
			CreatedUnix: c.CreatedUnix,
		})
	}
	for _, item := range p.Results {
		res.Results = append(res.Results, &agentpb.SandboxCodeOutputItem{
			Text:       red.String(item.Text),
			Html:       red.String(item.HTML),
			Markdown:   red.String(item.Markdown),
			Svg:        red.String(item.SVG),
			PngBase64:  sanitizeCodeImageBase64(item.PNGBase64, "png", red),
			JpegBase64: sanitizeCodeImageBase64(item.JPEGBase64, "jpeg", red),
			Json:       red.String(item.JSON),
		})
	}
	if p.Error != nil {
		res.Error = &agentpb.SandboxCodeError{
			Name:      red.String(p.Error.Name),
			Value:     red.String(p.Error.Value),
			Traceback: red.String(p.Error.Traceback),
		}
	}
	return res
}
