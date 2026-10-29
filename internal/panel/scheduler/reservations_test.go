package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/scheduler"
)

func reservationScheduler(t *testing.T) (*scheduler.Scheduler, *memstore.Store) {
	t.Helper()
	st := memstore.New()
	if err := st.System().UpsertNode(context.Background(), &core.Node{ID: "worker", Worker: true, Status: core.NodeOnline, CPUMilli: 1000, MemoryMB: 8192}); err != nil {
		t.Fatal(err)
	}
	s := scheduler.New(st.System(), nil)
	s.SetReservationStore(st)
	return s, st
}

func TestReservePlaceCordonedOnlyWhenPinned(t *testing.T) {
	tests := []struct {
		name string
		only []string
		want string
		err  error
	}{
		{"pinned cordoned node takes the reservation", []string{"pinned"}, "pinned", nil},
		{"cordoned node is never a free choice", nil, "", scheduler.ErrNoNode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := memstore.New()
			ctx := context.Background()
			if err := st.System().UpsertNode(ctx, &core.Node{ID: "pinned", Worker: true, Cordoned: true, Status: core.NodeOnline, CPUMilli: 1000, MemoryMB: 8192}); err != nil {
				t.Fatal(err)
			}
			s := scheduler.New(st.System(), nil)
			s.SetReservationStore(st)
			nodes, release, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 1000, CPURequestMilli: 100, MemoryMB: 128}, tt.only, nil, false)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err = %v, want %v", err, tt.err)
			}
			if err == nil {
				if len(nodes) != 1 || nodes[0].ID != tt.want {
					t.Fatalf("placed = %v, want %s", nodes, tt.want)
				}
				release("", nil)
			}
		})
	}
}

func TestConcurrentReservationsCannotOverbook(t *testing.T) {
	s, _ := reservationScheduler(t)
	var wg sync.WaitGroup
	releases := make(chan func(string, func() error) (bool, error), 20)
	for range 20 {
		wg.Go(func() {
			_, release, err := s.ReservePlace(context.Background(), 1, core.Resources{CPUMilli: 1000, CPURequestMilli: 100, MemoryMB: 128}, nil, nil, false)
			if err == nil {
				releases <- release
			} else if !errors.Is(err, scheduler.ErrNoNode) {
				t.Errorf("reserve: %v", err)
			}
		})
	}
	wg.Wait()
	close(releases)
	if len(releases) != 9 {
		t.Fatalf("got %d reservations, want 9 (900m available)", len(releases))
	}
	for release := range releases {
		release("", nil)
		release("", nil)
	}
	_, release, err := s.ReservePlace(context.Background(), 9, core.Resources{CPUMilli: 1000}, nil, nil, false)
	if err != nil {
		t.Fatalf("cancelled reservations leaked: %v", err)
	}
	release("", nil)
}

func TestReservationTransferAndRecreate(t *testing.T) {
	s, st := reservationScheduler(t)
	ctx := context.Background()
	// Two organizations already occupy the host; limits deliberately exceed hardware.
	for n, org := range []string{"one", "two"} {
		r := &core.Resources{CPUMilli: 2000, CPURequestMilli: 400, MemoryMB: 128}
		if err := st.Org(org).CreateInstance(ctx, &core.Instance{ID: fmt.Sprint(n), NodeID: "worker", State: core.InstanceHealthy, Resources: r}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 1000, CPURequestMilli: 200}, nil, nil, false); !errors.Is(err, scheduler.ErrNoNode) {
		t.Fatalf("ignored another org: %v", err)
	}
	_, release, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 1000, CPURequestMilli: 500}, nil, []string{"0"}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release("", nil)
	if _, _, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 1000}, nil, nil, false); !errors.Is(err, scheduler.ErrNoNode) {
		t.Fatalf("replacement overbooked while old instance is alive: %v", err)
	}
	if err := st.Org("one").UpdateInstanceRouting(ctx, "0", core.InstanceHealthy, core.InstanceStopped, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 1000}, nil, nil, false); !errors.Is(err, scheduler.ErrNoNode) {
		t.Fatalf("stopping old instance dropped pending reservation: %v", err)
	}
	r := &core.Resources{CPUMilli: 1000, CPURequestMilli: 500}
	if consumed, err := release("worker", func() error {
		return st.Org("one").CreateInstance(ctx, &core.Instance{ID: "new", NodeID: "worker", State: core.InstanceStarting, Resources: r})
	}); !consumed || err != nil {
		t.Fatalf("no reservation to transfer: %v", err)
	}
	release("", nil)
	if _, _, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 1000}, nil, nil, false); !errors.Is(err, scheduler.ErrNoNode) {
		t.Fatalf("durable starting instance ignored: %v", err)
	}
}

func TestCancelledReservationDoesNotConsumeCapacity(t *testing.T) {
	s, _ := reservationScheduler(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 1000}, nil, nil, false); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	_, release, err := s.ReservePlace(context.Background(), 9, core.Resources{CPUMilli: 1000}, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	release("", nil)
}

func TestSequentialMemberReplacementReleasesConsumedCredits(t *testing.T) {
	s, st := reservationScheduler(t)
	ctx := context.Background()
	resources := core.Resources{CPURequestMilli: 400, MemoryMB: 128}
	for _, id := range []string{"old-1", "old-2"} {
		if err := st.Org("one").CreateInstance(ctx, &core.Instance{ID: id, NodeID: "worker", State: core.InstanceHealthy, Resources: &resources}); err != nil {
			t.Fatal(err)
		}
	}
	var stopped []string
	for n, id := range []string{"old-1", "old-2"} {
		if err := st.Org("one").UpdateInstanceRouting(ctx, id, core.InstanceHealthy, core.InstanceStopped, 0); err != nil {
			t.Fatal(err)
		}
		stopped = append(stopped, id)
		_, transfer, err := s.ReservePlace(ctx, 1, resources, []string{"worker"}, stopped, false)
		if err != nil {
			t.Fatalf("member %d: %v", n, err)
		}
		defer transfer("", nil)
		if consumed, err := transfer("worker", func() error {
			return st.Org("one").CreateInstance(ctx, &core.Instance{ID: fmt.Sprintf("new-%d", n), NodeID: "worker", State: core.InstanceStarting, Resources: &resources})
		}); !consumed || err != nil {
			t.Fatalf("persist member %d: %v", n, err)
		}
	}
	if _, _, err := s.ReservePlace(ctx, 1, core.Resources{CPURequestMilli: 200}, nil, nil, false); !errors.Is(err, scheduler.ErrNoNode) {
		t.Fatalf("new members must still count toward CPU capacity: %v", err)
	}
}

func TestTogetherReservationsRequireRoomForTheWholeGroup(t *testing.T) {
	for _, splitOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("split-only=%t", splitOnly), func(t *testing.T) {
			s, st := reservationScheduler(t)
			ctx := context.Background()
			if err := st.System().UpsertNode(ctx, &core.Node{ID: "second", Worker: true, Status: core.NodeOnline, CPUMilli: 1000, MemoryMB: 4096}); err != nil {
				t.Fatal(err)
			}
			busy := []string{"worker"}
			if splitOnly {
				busy = append(busy, "second")
			}
			for _, node := range busy {
				if err := st.Org("other").CreateInstance(ctx, &core.Instance{ID: "old-" + node, NodeID: node, State: core.InstanceHealthy, Resources: &core.Resources{CPURequestMilli: 400}}); err != nil {
					t.Fatal(err)
				}
			}
			nodes, release, err := s.ReservePlace(ctx, 2, core.Resources{CPURequestMilli: 400}, nil, nil, true)
			if splitOnly {
				if !errors.Is(err, scheduler.ErrNoNode) {
					t.Fatalf("copies sharing a volume cannot split across nodes: %v", err)
				}
				// A rejected group must not leave a partial reservation behind.
				nodes, release, err = s.ReservePlace(ctx, 2, core.Resources{CPURequestMilli: 400}, nil, nil, false)
				if err != nil || len(nodes) != 2 || nodes[0].ID == nodes[1].ID {
					t.Fatalf("split placement should still fit: nodes=%v err=%v", nodes, err)
				}
			} else if err != nil || len(nodes) != 2 || nodes[0].ID != "second" || nodes[1].ID != "second" {
				t.Fatalf("must choose the node that fits all replicas despite less memory: nodes=%v err=%v", nodes, err)
			}
			release("", nil)
		})
	}
}

func TestReservationTransferIsAtomicWithConcurrentPlacement(t *testing.T) {
	s, st := reservationScheduler(t)
	ctx := context.Background()
	_, transfer, err := s.ReservePlace(ctx, 1, core.Resources{CPURequestMilli: 100}, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer transfer("", nil)
	persisted := make(chan struct{})
	finishPersistence := make(chan struct{})
	var finishOnce sync.Once
	finish := func() { finishOnce.Do(func() { close(finishPersistence) }) }
	defer finish()
	transferred := make(chan error, 1)
	go func() {
		consumed, err := transfer("worker", func() error {
			if err := st.Org("one").CreateInstance(ctx, &core.Instance{ID: "new", NodeID: "worker", State: core.InstanceStarting, Resources: &core.Resources{CPURequestMilli: 100}}); err != nil {
				return err
			}
			close(persisted)
			<-finishPersistence
			return nil
		})
		if err == nil && !consumed {
			err = errors.New("reservation was not transferred")
		}
		transferred <- err
	}()
	select {
	case <-persisted:
	case err := <-transferred:
		t.Fatalf("persistence failed: %v", err)
	case <-time.After(time.Second):
		t.Fatal("persistence did not begin")
	}
	placementStarted := make(chan struct{})
	placed := make(chan error, 1)
	go func() {
		close(placementStarted)
		_, release, err := s.ReservePlace(ctx, 1, core.Resources{CPURequestMilli: 800}, nil, nil, false)
		if err == nil {
			release("", nil)
		}
		placed <- err
	}()
	<-placementStarted
	select {
	case err := <-placed:
		t.Fatalf("placement observed an incomplete reservation transfer: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	finish()
	if err := <-transferred; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-placed:
		if err != nil {
			t.Fatalf("100m durable plus 800m pending fits the 900m budget: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("placement blocked after the transfer completed")
	}
}

func TestFailedPersistenceKeepsReservationUntilReleased(t *testing.T) {
	s, _ := reservationScheduler(t)
	ctx := context.Background()
	_, transfer, err := s.ReservePlace(ctx, 1, core.Resources{CPURequestMilli: 800}, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer transfer("", nil)
	writeErr := errors.New("store unavailable")
	if consumed, err := transfer("worker", func() error { return writeErr }); !consumed || !errors.Is(err, writeErr) {
		t.Fatalf("persistence failure lost: consumed=%t err=%v", consumed, err)
	}
	if _, _, err := s.ReservePlace(ctx, 1, core.Resources{CPURequestMilli: 200}, nil, nil, false); !errors.Is(err, scheduler.ErrNoNode) {
		t.Fatalf("failed persistence silently released the hold: %v", err)
	}
	transfer("", nil)
	_, release, err := s.ReservePlace(ctx, 1, core.Resources{CPURequestMilli: 900}, nil, nil, false)
	if err != nil {
		t.Fatalf("failed run leaked its hold: %v", err)
	}
	release("", nil)
}
