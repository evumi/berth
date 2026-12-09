package machines

import (
	"context"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
)

// BuilderScaler bridges deploy.Orchestrator with Manager.Acquire so missing builders
// and stateless workers automatically provision an elastic cloud berth_node and wait
// until it enrolls and connects.
type BuilderScaler struct {
	mgr       *Manager
	connected func(nodeID string) bool
	pollEvery time.Duration
}

// NewBuilderScaler constructs a BuilderScaler. connected may be nil (treats status==online as ready).
func NewBuilderScaler(mgr *Manager, connected func(nodeID string) bool) *BuilderScaler {
	return &BuilderScaler{
		mgr:       mgr,
		connected: connected,
		pollEvery: 2 * time.Second,
	}
}

// EnsureBuilder acquires an elastic cloud builder (or worker when needWorker is true), waits
// until the node enrolls and connects, and returns a release function to drop the lease.
func (s *BuilderScaler) EnsureBuilder(ctx context.Context, orgID, deploymentID string, needWorker bool, region string) (func(outcome string), error) {
	role := "builder"
	if needWorker {
		role = "worker"
	}
	return s.acquireAndWait(ctx, AcquireRequest{
		Consumer:      "builder",
		ConsumerRef:   deploymentID,
		OrgID:         orgID,
		BootstrapMode: core.BootstrapBerthNode,
		Role:          role,
		Region:        region,
		TTL:           2 * time.Hour,
	})
}

// EnsureWorker acquires an elastic cloud worker berth_node for a stateless service deployment,
// waits until the node enrolls and connects, and returns a release function to drop the startup lease.
// Once containers are running on the node, ReconcileOnce protects the node from idle reclamation
// via AllLiveInstances until all containers leave the node.
func (s *BuilderScaler) EnsureWorker(ctx context.Context, orgID, deploymentID, region, arch string) (func(outcome string), error) {
	return s.acquireAndWait(ctx, AcquireRequest{
		Consumer:      "worker",
		ConsumerRef:   deploymentID,
		OrgID:         orgID,
		BootstrapMode: core.BootstrapBerthNode,
		Role:          "worker",
		Region:        region,
		Arch:          arch,
		TTL:           30 * time.Minute,
	})
}

func (s *BuilderScaler) acquireAndWait(ctx context.Context, req AcquireRequest) (func(outcome string), error) {
	acq, err := s.mgr.Acquire(ctx, req)
	if err != nil {
		return nil, err
	}
	release := func(outcome string) {
		rctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = s.mgr.Release(rctx, acq.Lease.ID, acq.Machine.ID, outcome, outcome == "completed")
	}

	waitTimeout := defaultBootTimeout
	if acq.Pool != nil && acq.Pool.BootTimeoutSeconds > 0 {
		waitTimeout = time.Duration(acq.Pool.BootTimeoutSeconds) * time.Second
	}
	wctx, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()

	ticker := time.NewTicker(s.pollEvery)
	defer ticker.Stop()
	for {
		inst, err := s.mgr.st.System().Machine(wctx, acq.Machine.ID)
		if err != nil {
			release("failed")
			return nil, err
		}
		if inst.State.IsTerminal() {
			release("failed")
			return nil, fmt.Errorf("elastic %s machine %s ended in state %s: %s", req.Consumer, inst.ID, inst.State, inst.LastError)
		}
		if inst.NodeID != "" {
			n, err := s.mgr.st.System().Node(wctx, inst.NodeID)
			if err == nil && n.Status == core.NodeOnline && (s.connected == nil || s.connected(n.ID)) {
				return release, nil
			}
		}
		select {
		case <-wctx.Done():
			release("timeout")
			return nil, fmt.Errorf("timed out waiting for elastic %s %s to connect: %w", req.Consumer, acq.Machine.ID, wctx.Err())
		case <-ticker.C:
		}
	}
}
