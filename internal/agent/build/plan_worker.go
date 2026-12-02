package build

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/railwayapp/railpack/core"
	"github.com/railwayapp/railpack/core/app"
	"github.com/railwayapp/railpack/core/mise"

	"github.com/evumi/berth/internal/buildwire"
)

const PlanWorkerCommand = buildwire.PlanWorkerCommand
const maxPlanWorkerInput = 8 << 20
const maxPlanWorkerOutput = 16 << 20
const planTimeout = 5 * time.Minute

type planWorkerInput struct {
	AppDir string            `json:"app_dir"`
	Env    map[string]string `json:"env"`
}

type planWorkerResult struct {
	Result *core.BuildResult `json:"result"`
	Error  string            `json:"error,omitempty"`
}

// RunPlanWorker is an internal same-binary entrypoint. Secrets arrive over bounded stdin,
// never argv or a shell. The parent redacts the structured result before displaying it.
func RunPlanWorker(in io.Reader, out io.Writer) error {
	b, err := io.ReadAll(io.LimitReader(in, maxPlanWorkerInput+1))
	if err != nil || len(b) > maxPlanWorkerInput {
		return errors.New("invalid build plan worker input")
	}
	var input planWorkerInput
	if err := json.Unmarshal(b, &input); err != nil || !filepath.IsAbs(input.AppDir) {
		return errors.New("invalid build plan worker input")
	}
	r := planWorkerResult{}
	if err := checkRailpackEnv(input.AppDir, input.Env); err != nil {
		r.Error = err.Error()
	} else if err := checkRailpackSource(input.AppDir); err != nil {
		r.Error = err.Error()
	} else if err := checkRailpackPlanningSafety(input.AppDir, input.Env); err != nil {
		r.Error = err.Error()
	} else if err := checkPlannerMiseCache(mise.InstallDir); err != nil {
		r.Error = err.Error()
	} else if a, err := app.NewApp(input.AppDir); err != nil {
		r.Error = err.Error()
	} else {
		r.Result, err = core.GenerateBuildPlan(a, app.NewEnvironment(&input.Env), &core.GenerateBuildPlanOptions{
			RailpackVersion: RailpackVersion, ErrorMissingStartCommand: true,
		})
		if err != nil {
			r.Error = err.Error()
		}
	}
	encoded, err := json.Marshal(r)
	if err != nil || len(encoded) > maxPlanWorkerOutput {
		return errors.New("build plan worker result exceeds size limit")
	}
	_, err = out.Write(encoded)
	return err
}

func generatePlan(ctx context.Context, appDir string, env map[string]string) (*core.BuildResult, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, errors.New("locate build plan worker executable")
	}
	return generatePlanCommand(ctx, appDir, env, executable, []string{PlanWorkerCommand})
}

// A separate process is needed for cancellation: upstream GenerateBuildPlan and mise
// have no context-aware API. This is not an OS sandbox. Cancel kills the entire worker
// group, and Run always waits; input validation restricts host tool execution.
func generatePlanCommand(ctx context.Context, appDir string, env map[string]string, executable string, args []string) (*core.BuildResult, error) {
	input, err := json.Marshal(planWorkerInput{AppDir: appDir, Env: env})
	if err != nil || len(input) > maxPlanWorkerInput {
		return nil, errors.New("build plan input exceeds size limit")
	}
	ctx, cancel := context.WithTimeout(ctx, planTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	// The planner only needs system tools. Do not inherit host credentials, loader hooks,
	// or operator config variables into a process that parses tenant-controlled source.
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8"}
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stderr = io.Discard // raw worker diagnostics may contain input values
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 3 * time.Second
	output := boundedPlanOutput{onLimit: cancel}
	cmd.Stdout = &output
	if err := cmd.Start(); err != nil {
		return nil, errors.New("start build plan worker failed")
	}
	defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	err = cmd.Wait()
	if output.exceeded {
		return nil, errors.New("build plan worker output exceeds size limit")
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, fmt.Errorf("generating build plan canceled or timed out (limit %s): %w", planTimeout, cause)
	}
	if err != nil {
		return nil, errors.New("build plan worker failed or exceeded its output limit")
	}
	var result planWorkerResult
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		return nil, errors.New("invalid build plan worker response")
	}
	if result.Error != "" {
		return result.Result, errors.New(result.Error)
	}
	return result.Result, nil
}

type boundedPlanOutput struct {
	bytes.Buffer
	onLimit  func()
	exceeded bool
}

func (b *boundedPlanOutput) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxPlanWorkerOutput {
		b.exceeded = true
		if b.onLimit != nil {
			b.onLimit()
		}
		return 0, errors.New("build plan worker output too large")
	}
	return b.Buffer.Write(p)
}
