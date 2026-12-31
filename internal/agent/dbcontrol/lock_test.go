package dbcontrol

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/client"
)

func TestOpLockWaitsForTheRunningOperation(t *testing.T) {
	var l opLock
	release, err := l.acquire(context.Background(), "c1", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// Another container is its own lock.
	other, err := l.acquire(context.Background(), "c2", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	other()

	got := make(chan error, 1)
	go func() {
		r, err := l.acquire(context.Background(), "c1", 5*time.Second)
		if err == nil {
			r()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("acquired while held: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("the waiting operation was refused after the release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the waiting operation never got the lock")
	}
}

func TestOpLockRefusesAfterTheWait(t *testing.T) {
	var l opLock
	release, err := l.acquire(context.Background(), "c1", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := l.acquire(context.Background(), "c1", 20*time.Millisecond); err == nil || !strings.Contains(err.Error(), "another database operation") {
		t.Fatalf("after the maximum wait: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := l.acquire(ctx, "c1", time.Minute); err == nil {
		t.Fatal("the request's own deadline did not end the wait")
	}
}

func TestReadsDoNotTakeTheOperationLock(t *testing.T) {
	// A Docker daemon that is not there: an operation past the lock fails at the container
	// lookup, one refused by the lock fails with the busy error.
	cli, err := client.New(client.WithHost("tcp://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	r := &Runner{Docker: cli}
	release, err := r.lock.acquire(context.Background(), "c1", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, tc := range []struct {
		op   string
		busy bool
	}{{"status", false}, {"databases", false}, {"proxy_config", false}, {"proxy_activity", false}, {"probe", false}, {"promote", true}, {"fence", true}, {"proxy_pause", true}} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_, err := r.Control(ctx, &agentpb.DatabaseControl{ContainerId: "c1", Kind: "postgres", Op: tc.op})
		cancel()
		if err == nil || strings.Contains(err.Error(), "another database operation") != tc.busy {
			t.Errorf("%s: err = %v, want busy %v", tc.op, err, tc.busy)
		}
	}
}
