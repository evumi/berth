package kerneld

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The agent embeds the same daemon for sandboxes whose image lacks it.
func TestKernelDaemonMatchesAgentCopy(t *testing.T) {
	image, err := os.ReadFile("berth_kerneld.py")
	if err != nil {
		t.Fatal(err)
	}
	agent, err := os.ReadFile("../../internal/agent/docker/berth_kerneld.py")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(image, agent) {
		t.Fatal("berth_kerneld.py differs from internal/agent/docker/berth_kerneld.py")
	}
}

type result struct {
	Stdout  string
	Context struct{ ID string }
	Error   *struct{ Name, Value string }
	Err     string `json:"_error"`
}

func startKernel(t *testing.T) func(req map[string]any) result {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	// Not t.TempDir: a Unix socket path must stay short.
	dir, err := os.MkdirTemp("", "krn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	cmd := exec.Command(py, "berth_kerneld.py", sock)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	dial := func() net.Conn {
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			c, err := net.Dial("unix", sock)
			if err == nil {
				return c
			}
			if time.Now().After(deadline) {
				t.Errorf("kernel daemon did not start: %v", err)
				return nil
			}
		}
	}
	return func(req map[string]any) (res result) {
		c := dial()
		if c == nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		if err := json.NewEncoder(c).Encode(req); err != nil {
			t.Error(err)
		}
		if err := json.NewDecoder(c).Decode(&res); err != nil {
			t.Errorf("no answer to %v: %v", req, err)
		}
		return
	}
}

func TestKernelTimeoutInterruptsBlockingCall(t *testing.T) {
	call := startKernel(t)
	call(map[string]any{"op": "list_contexts"})
	start := time.Now()
	res := call(map[string]any{"op": "run_code", "code": "import time; time.sleep(15)", "timeout_ms": 300})
	if res.Error == nil || res.Error.Name != "TimeoutError" || time.Since(start) > 10*time.Second {
		t.Fatalf("after %s: %+v", time.Since(start), res)
	}
}

func TestKernelContextsKeepTheirCwdAndEnv(t *testing.T) {
	call := startKernel(t)
	const code = "import os, time\na = (os.getcwd(), os.environ['WHO'])\ntime.sleep(0.5)\nprint(a == (os.getcwd(), os.environ['WHO']), os.environ['WHO'])"
	ids := map[string]string{}
	for who, dir := range map[string]string{"one": "/usr", "two": "/"} {
		ids[who] = call(map[string]any{"op": "create_context", "cwd": dir, "env": map[string]string{"WHO": who}}).Context.ID
	}
	type answer struct {
		who string
		res result
	}
	answers := make(chan answer, 2)
	for who, id := range ids {
		go func() { answers <- answer{who, call(map[string]any{"op": "run_code", "context_id": id, "code": code})} }()
		time.Sleep(200 * time.Millisecond) // overlap the runs
	}
	for range ids {
		if a := <-answers; strings.TrimSpace(a.res.Stdout) != "True "+a.who {
			t.Errorf("context %s: %+v", a.who, a.res)
		}
	}
	after := call(map[string]any{"op": "run_code", "code": "import os; print(os.environ.get('WHO'))"})
	if strings.TrimSpace(after.Stdout) != "None" {
		t.Errorf("environment leaked into another context: %+v", after)
	}
}

func TestKernelRunsCodeLikeAMainThread(t *testing.T) {
	call := startKernel(t)
	for name, tc := range map[string]struct{ code, want string }{
		"thread output":  {"import threading\nt = threading.Thread(target=lambda: print('from thread'))\nt.start()\nt.join()", "from thread"},
		"signal handler": {"import signal\nsignal.signal(signal.SIGUSR1, lambda *a: None)\nprint('ok')", "ok"},
	} {
		if res := call(map[string]any{"op": "run_code", "code": tc.code}); strings.TrimSpace(res.Stdout) != tc.want {
			t.Errorf("%s: %+v", name, res)
		}
	}
}
