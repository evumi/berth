//go:build docker

package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestBenchSmoke runs the whole benchmark once with tiny counts (no dead-peer window), so the
// tool keeps working; the numbers in results.md come from `go run ./tools/fwdbench run`.
// It needs the forwarder binary: the test binary re-executes itself as "forward".
func TestBenchSmoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	rep, err := Run(ctx, options{
		Runs: 1, N: 20000, Clients: 50, Connects: 100, Pings: 500, FailoverRuns: 1,
		ChurnWindow: 2 * time.Second, IdleConns: 100, Logf: t.Logf,
	})
	if err != nil && strings.HasPrefix(err.Error(), "docker:") {
		t.Skip(err)
	}
	if err != nil {
		t.Fatalf("%v\n%s", err, rep)
	}
	for _, want := range []string{"## Latency and throughput", "## FAILOVER TO", "## Resources", "AFTER agent forwarder"} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	t.Log(rep)
}

// TestTLSBenchSmoke runs the external TLS comparison once with tiny counts.
func TestTLSBenchSmoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	rep, err := RunTLS(ctx, tlsOptions{Runs: 1, N: 20000, Clients: 50, Connects: 50, Pings: 500, Logf: t.Logf})
	if err != nil && strings.HasPrefix(err.Error(), "docker:") {
		t.Skip(err)
	}
	if err != nil {
		t.Fatalf("%v\n%s", err, rep)
	}
	for _, want := range []string{"## External TLS", "AFTER dataplane TLS route", "BEFORE HAProxy proxy TLS frontend", "TLS 1.3"} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	t.Log(rep)
}

// The test binary doubles as the forwarder child process (startForwarder runs os.Executable())
// and, when it is static, as the client containers' latency tool.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		cmd := map[string]func([]string) error{"forward": forwardCmd, "latency": latencyCmd, "tlslatency": tlsLatencyCmd}[os.Args[1]]
		if cmd != nil {
			if err := cmd(os.Args[2:]); err != nil {
				os.Stderr.WriteString(err.Error() + "\n")
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}
