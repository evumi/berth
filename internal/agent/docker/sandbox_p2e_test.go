package docker

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/redact"
)

func TestProcRingBufferAndRedaction(t *testing.T) {
	ring := newProcRingBuffer(16)
	ring.Append([]byte("0123456789"))
	ring.Append([]byte("abcdefghij"))
	if got := string(ring.Tail(16)); got != "456789abcdefghij" {
		t.Fatalf("Tail(16) = %q, want 456789abcdefghij", got)
	}
	if got := string(ring.Tail(4)); got != "ghij" {
		t.Fatalf("Tail(4) = %q, want ghij", got)
	}

	ring2 := newProcRingBuffer(128)
	w := &procRedactedWriter{
		rs:   redact.NewStream(redact.New([]string{"super-secret-value"})),
		ring: ring2,
	}
	_, _ = w.Write([]byte("token=super-sec"))
	_, _ = w.Write([]byte("ret-value!\n"))
	w.Flush()
	got := string(ring2.Tail(128))
	if strings.Contains(got, "super-secret-value") || !strings.Contains(got, "***") {
		t.Fatalf("expected secret redacted across chunks, got %q", got)
	}
}

func TestParseWatchLine(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ev, ok := parseWatchLine("CREATE,ISDIR\t/home/user/sub", now)
	if !ok || ev.Type != "create" || !ev.IsDir || ev.Path != "/home/user/sub" {
		t.Fatalf("unexpected create dir event: ok=%v ev=%+v", ok, ev)
	}
	ev, ok = parseWatchLine("MODIFY\t/tmp/out.log", now)
	if !ok || ev.Type != "modify" || ev.IsDir || ev.Path != "/tmp/out.log" {
		t.Fatalf("unexpected modify event: ok=%v ev=%+v", ok, ev)
	}
	ev, ok = parseWatchLine("MOVED_TO\t/home/user/renamed.py", now)
	if !ok || ev.Type != "rename" || ev.Path != "/home/user/renamed.py" {
		t.Fatalf("unexpected rename event: ok=%v ev=%+v", ok, ev)
	}
	if _, ok := parseWatchLine("MODIFY\t/etc/passwd", now); ok {
		t.Fatal("path outside /home/user and /tmp must be ignored")
	}
}

func TestRedactAndConvertCodeResult(t *testing.T) {
	red := redact.New([]string{"sk-secret-999"})
	out := redactAndConvertCodeResult(&kernelDaemonResp{
		Stdout: "key=sk-secret-999",
		Stderr: "warn sk-secret-999",
		Results: []kernelOutputJSON{{
			Text: "'sk-secret-999'",
			HTML: "<b>sk-secret-999</b>",
			JSON: `{"k":"sk-secret-999"}`,
		}},
		Error: &kernelErrorJSON{
			Name:      "ValueError",
			Value:     "bad sk-secret-999",
			Traceback: "line 1: sk-secret-999",
		},
	}, red)
	for _, s := range []string{
		out.GetStdout(), out.GetStderr(),
		out.GetResults()[0].GetText(), out.GetResults()[0].GetHtml(), out.GetResults()[0].GetJson(),
		out.GetError().GetValue(), out.GetError().GetTraceback(),
	} {
		if strings.Contains(s, "sk-secret-999") {
			t.Fatalf("secret leaked in code result field: %q", s)
		}
	}
}

func TestKernelDaemonStatefulExecution(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available in test environment")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "berth_kerneld.py")
	if err := os.WriteFile(script, embeddedKernelDaemon, 0o700); err != nil {
		t.Fatal(err)
	}
	driver := `
import importlib.util, json, sys
spec = importlib.util.spec_from_file_location("berth_kerneld", sys.argv[1])
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
d = mod.KernelDaemon()
cwd = sys.argv[2]
c = d.handle({"op": "create_context", "language": "python", "cwd": cwd})
cid = c["context"]["id"]
r1 = d.handle({"op": "run_code", "context_id": cid, "code": "x = 21\nprint('hi')"})
r2 = d.handle({"op": "run_code", "context_id": cid, "code": "{'answer': x * 2}"})
d.handle({"op": "restart_context", "context_id": cid})
r3 = d.handle({"op": "run_code", "context_id": cid, "code": "x"})
print(json.dumps({"c": c, "r1": r1, "r2": r2, "r3": r3}))
`
	out, err := exec.Command(py, "-c", driver, script, dir).CombinedOutput()
	if err != nil {
		t.Fatalf("python kernel driver failed: %v\n%s", err, string(out))
	}
	var got struct {
		C  kernelDaemonResp `json:"c"`
		R1 kernelDaemonResp `json:"r1"`
		R2 kernelDaemonResp `json:"r2"`
		R3 kernelDaemonResp `json:"r3"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal driver output %q: %v", string(out), err)
	}
	if got.C.Context == nil || got.C.Context.ID == "" {
		t.Fatalf("create_context failed: %+v", got.C)
	}
	if got.R1.Error != nil || strings.TrimSpace(got.R1.Stdout) != "hi" || got.R1.ExecutionCount != 1 {
		t.Fatalf("run 1 unexpected: %+v", got.R1)
	}
	if got.R2.Error != nil || len(got.R2.Results) != 1 || !strings.Contains(got.R2.Results[0].JSON, `"answer": 42`) {
		t.Fatalf("run 2 state/rich JSON unexpected: %+v", got.R2)
	}
	if got.R3.Error == nil || got.R3.Error.Name != "NameError" {
		t.Fatalf("expected NameError after restart, got %+v", got.R3)
	}
}
