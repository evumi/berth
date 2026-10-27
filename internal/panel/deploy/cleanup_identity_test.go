package deploy

import (
	"context"
	"github.com/evumi/berth/internal/core"
	"testing"
	"time"
)

func TestDataRemovalRequestIdentity(t *testing.T) {
	e := newTestEnv(t, 1)
	c := cleanupItem{kind: core.RemoveNetworkKind, org: e.org, env: e.env, at: time.Now(), attempts: 2}
	if err := e.o.queueCleanup("node1", c); err != nil {
		t.Fatal(err)
	}
	// A new teardown invocation may requeue the target while the old RPC is still running.
	if err := e.o.queueCleanup("node1", cleanupItem{kind: c.kind, org: c.org, env: c.env}); err != nil {
		t.Fatal(err)
	}
	rows, err := e.st.System().Removals(context.Background(), "node1")
	if err != nil || len(rows) != 1 {
		t.Fatalf("%v %v", rows, err)
	}
	restored := itemOf(rows[0])
	if restored.dataRequestID("node1") != c.dataRequestID("node1") {
		t.Fatal("requeue/reset changed unknown attempt id")
	}
	// SQLite restores milliseconds; the request key must survive that precision change.
	restored.at = time.UnixMilli(restored.at.UnixMilli())
	if restored.dataRequestID("node1") != c.dataRequestID("node1") {
		t.Fatal("restart changed request identity")
	}
	restored.attempts++
	if restored.dataRequestID("node1") == c.dataRequestID("node1") {
		t.Fatal("completed failure reused cached result")
	}
	restored = c
	restored.at = restored.at.Add(time.Second)
	if restored.dataRequestID("node1") == c.dataRequestID("node1") {
		t.Fatal("new archive cycle reused old removal")
	}
}
