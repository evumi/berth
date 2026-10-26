//go:build docker

package dockerconf

import (
	"context"
	"testing"
)

// TestCheckRuntimeAgainstRealDocker needs a real Docker daemon (make test-docker); it never
// writes to daemon.json, only reads docker info.
func TestCheckRuntimeAgainstRealDocker(t *testing.T) {
	have, err := CheckRuntime(context.Background(), "this-runtime-name-should-not-exist-berth-test")
	if err != nil {
		t.Fatalf("CheckRuntime: %v", err)
	}
	if have {
		t.Fatal("a made-up runtime name should not be reported as present")
	}
}
