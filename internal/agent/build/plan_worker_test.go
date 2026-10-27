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
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == PlanWorkerCommand {
		if RunPlanWorker(os.Stdin, os.Stdout) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestPlanWorkerHelper(t *testing.T) {
	mode := os.Args[len(os.Args)-1]
	if mode != "worker-block" && mode != "worker-child" && mode != "worker-echo" {
		return
	}
	if mode == "worker-child" {
		for {
			time.Sleep(time.Hour)
		}
	}
	var input planWorkerInput
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		os.Exit(2)
	}
	if mode == "worker-echo" {
		for _, arg := range os.Args {
			if strings.Contains(arg, input.Env["SECRET"]) {
				os.Exit(3)
			}
		}
		fmt.Fprint(os.Stdout, `{"result":{"success":true},"error":""}`)
		os.Exit(0)
	}
	executable, _ := os.Executable()
	child := exec.Command(executable, "-test.run=TestPlanWorkerHelper", "--", "worker-child")
	if child.Start() != nil {
		os.Exit(4)
	}
	if os.WriteFile(input.Env["PID_FILE"], []byte(fmt.Sprintf("%d %d", os.Getpid(), child.Process.Pid)), 0600) != nil {
		os.Exit(5)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func TestPlanWorkerUsesStdinAndWaitsForExit(t *testing.T) {
	executable, _ := os.Executable()
	result, err := generatePlanCommand(context.Background(), t.TempDir(), map[string]string{"SECRET": "private-plan-value"}, executable, []string{"-test.run=TestPlanWorkerHelper", "--", "worker-echo"})
	if err != nil || result == nil || !result.Success {
		t.Fatalf("worker did not return structured result: %v", err)
	}
}

func TestPlanWorkerCancellationKillsWorkerAndChildren(t *testing.T) {
	executable, _ := os.Executable()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pids")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := generatePlanCommand(ctx, dir, map[string]string{"PID_FILE": pidFile}, executable, []string{"-test.run=TestPlanWorkerHelper", "--", "worker-block"})
		done <- err
	}()
	var worker, child int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, _ := os.ReadFile(pidFile)
		if _, err := fmt.Sscanf(string(b), "%d %d", &worker, &child); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if worker == 0 || child == 0 {
		t.Fatal("worker never started child")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not exit after cancel")
	}
	if err := syscall.Kill(worker, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("worker was not waited: %v", err)
	}
	// Orphaned descendants can briefly be zombies awaiting init; they must not be running.
	status, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(child)).Output()
	if err == nil && !strings.Contains(string(status), "Z") {
		t.Fatalf("worker child survived cancellation: %s", status)
	}
}

func TestPlanWorkerRejectsUnsafeConfigBeforePlanning(t *testing.T) {
	dir := t.TempDir()
	input, _ := json.Marshal(planWorkerInput{AppDir: dir, Env: map[string]string{"RAILPACK_CONFIG_FILE": "/etc/passwd"}})
	var out bytes.Buffer
	if err := RunPlanWorker(bytes.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	var result planWorkerResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Error == "" || result.Result != nil {
		t.Fatalf("unsafe config planned: %s", out.Bytes())
	}
	if err := RunPlanWorker(io.LimitReader(strings.NewReader(strings.Repeat("x", maxPlanWorkerInput+1)), maxPlanWorkerInput+1), io.Discard); err == nil {
		t.Fatal("oversize input accepted")
	}
}
