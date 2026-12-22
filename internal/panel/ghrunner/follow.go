// GitHub does not tie a job to the runner made for it: it gives a queued job to any online
// runner of the repository with matching labels. A runner is therefore its lease (it is named
// after it), and a job's placement follows the runner GitHub reports for it.
package ghrunner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

const runnerNamePrefix = "berth-"

func runnerName(leaseID string) string { return runnerNamePrefix + leaseID }

func runnerLease(name string) (string, bool) {
	id, ok := strings.CutPrefix(name, runnerNamePrefix)
	return id, ok && strings.HasPrefix(id, ids.MachineLease+"_")
}

// trustedJob reports whether job may get a writable cache and share a warm VM.
func trustedJob(job *core.RunnerJob) bool {
	return job.IsPrivate && !job.IsForkPR && !job.IsPR && job.Error != originUnverified
}

// runnerCleanup is what following a runner leaves to do outside schedMu.
type runnerCleanup struct {
	demote   string             // lease of a runner whose cache token may no longer write
	stop     *core.MachineLease // runner to stop: a job that may not run took it
	release  string             // lease of a spent runner that no job holds
	requeued bool
}

// followLocked makes the placements agree with the runner an in_progress or completed
// event names. unrecorded says whether a job without a record may run (verifyBeforeFollow).
// The caller holds schedMu.
func (m *Manager) followLocked(ctx context.Context, orgID string, ev github.WorkflowJobEvent, unrecorded bool) (runnerCleanup, error) {
	var after runnerCleanup
	leaseID, ours := runnerLease(ev.RunnerName)
	if !ours {
		return after, nil
	}
	done := ev.Action == "completed"
	err := m.st.Tx(ctx, func(tx store.Store) error {
		after = runnerCleanup{}
		lease, err := tx.System().MachineLease(ctx, leaseID)
		if errors.Is(err, core.ErrNotFound) || (err == nil && (lease.OrgID != orgID || lease.Consumer != "github_runner")) {
			return nil
		}
		if err != nil {
			return err
		}
		held := lease.ReleasedAt.IsZero()
		os := tx.Org(orgID)
		holder, err := os.RunnerJobByLease(ctx, leaseID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		job, err := os.RunnerJobByGitHubID(ctx, ev.JobID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		if job == nil || !trustedJob(job) {
			// Even after the lease is gone: a warm VM that ran it must not serve again.
			if err := singleUse(ctx, tx, lease.MachineID); err != nil {
				return err
			}
		}
		allowed := unrecorded
		if job != nil {
			if allowed, err = mayRun(ctx, os, job); err != nil {
				return err
			}
		}
		if !allowed || job == nil || !trustedJob(job) {
			// The cache token stays with the runner. It may have been made for a job that writes.
			after.demote = leaseID
		}
		switch {
		case !allowed:
			if held {
				after.stop = lease
			}
			if holder != nil {
				after.requeued = true
				return requeue(ctx, os, holder)
			}
		case job == nil:
			// Only its own webhook was missed. The job the runner was made for needs another.
			if holder != nil {
				after.requeued = true
				if err := requeue(ctx, os, holder); err != nil {
					return err
				}
			}
			if done && held {
				after.release = leaseID
			}
		case holder != nil && holder.ID == job.ID:
		case job.Status.IsTerminal():
			// Its runner is spent once it completed. Before that, only a cancelled job is
			// known not to have run elsewhere already, so the holder has lost this runner.
			if holder != nil && (done || job.Status == core.RunnerJobCancelled) {
				after.requeued = true
				if err := requeue(ctx, os, holder); err != nil {
					return err
				}
			}
			if done && held {
				after.release = leaseID
			}
		case holder != nil:
			return exchange(ctx, os, job, holder)
		default:
			// The runner has no job on record. The job ran on it, so the placement the job
			// had is someone else's runner now and must not be released with it.
			if job.LeaseID != "" {
				if err := move(ctx, os, job, job.Status, &core.RunnerJob{
					ExecutionMode: job.ExecutionMode, StartedAt: job.StartedAt,
				}); err != nil {
					return err
				}
			}
			if done && held {
				after.release = leaseID
			}
		}
		return nil
	})
	return after, err
}

// maxNotRun is how many runners may end without running the job they were made for. Every one
// costs a container or a VM, and with a runner image that exits at once it would never stop.
const maxNotRun = 3

// giveBack handles a runner that ended well while GitHub still has the job it was made for
// waiting. Usually another job had it, and that job's webhook is yet to come: the job is queued
// again, and a VM is not used again after a job nobody knows. It returns false in any other case.
func (m *Manager) giveBack(ctx context.Context, orgID, leaseID string) bool {
	job, err := m.st.Org(orgID).RunnerJobByLease(ctx, leaseID)
	if err != nil || m.gh == nil {
		return false
	}
	det, err := m.gh.GetWorkflowJob(ctx, job.GitHubInstallationID, job.GitHubRepoID, job.GitHubJobID)
	if err != nil || !strings.EqualFold(det.Status, "queued") {
		return false
	}
	m.schedMu.Lock()
	cur, err := m.st.Org(orgID).RunnerJobByLease(ctx, leaseID)
	moved := err != nil || cur.ID != job.ID
	times := m.notRun[job.ID] + 1
	if !moved && times < maxNotRun {
		if err = requeue(ctx, m.st.Org(orgID), cur); err == nil {
			m.notRun[job.ID] = times
		}
	}
	m.schedMu.Unlock()
	if moved || err != nil {
		return false
	}
	if times >= maxNotRun {
		msg := fmt.Sprintf("%d runners ended without running this job, which GitHub still has queued", times)
		cur, err := m.finish(ctx, orgID, store.RunnerJobUpdate{Status: core.RunnerJobFailed, Error: &msg}, func() (*core.RunnerJob, error) {
			cur, err := m.st.Org(orgID).RunnerJobByLease(ctx, leaseID)
			if err == nil && cur.ID != job.ID {
				return nil, nil
			}
			return cur, err
		})
		if err != nil || cur == nil {
			return false
		}
	}
	m.release(ctx, leaseID, job.MachineID, "not_run", false)
	if job.NodeID == "" && job.MachineID != "" && m.machines != nil {
		_ = m.machines.DeleteMachine(ctx, job.MachineID)
	}
	// A second runner that did not run it either is no coincidence: the next one is left to the
	// reconciler.
	if times != 2 {
		m.dispatchQueuedJobs(ctx)
	}
	return true
}

// cleanUp stops and releases what followLocked set aside, and reports whether jobs may
// be waiting for it.
func (m *Manager) cleanUp(ctx context.Context, orgID string, after runnerCleanup) bool {
	if after.demote != "" && m.cache != nil {
		m.cache.Demote(after.demote)
	}
	if lease := after.stop; lease != nil {
		m.log.Warn("stopping runner taken by a job that may not use it", "org", orgID, "lease", lease.ID)
		m.stopContainer(ctx, orgID, lease.NodeID, lease.ID)
		m.release(ctx, lease.ID, lease.MachineID, "untrusted_job", false)
		if lease.NodeID == "" && lease.MachineID != "" && m.machines != nil {
			if err := m.machines.DeleteMachine(ctx, lease.MachineID); err != nil {
				m.log.Warn("delete runner machine failed", "machine", lease.MachineID, "err", err)
			}
		}
	}
	if after.release != "" {
		m.releaseIfHeld(ctx, after.release, "completed", true)
	}
	return after.stop != nil || after.release != "" || after.requeued
}

// singleUse makes a standalone runner VM destroy itself after its current runner.
func singleUse(ctx context.Context, tx store.Store, machineID string) error {
	if machineID == "" {
		return nil
	}
	inst, err := tx.System().Machine(ctx, machineID)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if inst.BootstrapMode != core.BootstrapStandaloneRunner || inst.State.IsTerminal() {
		return nil
	}
	policy, unbound := core.ReuseEphemeralVM, ""
	return tx.System().TransitionMachineState(ctx, inst.ID, inst.State, inst.State, store.MachineUpdate{ReusePolicy: &policy, BoundOrgID: &unbound})
}

// move gives job the status, placement and start of the run that from has.
func move(ctx context.Context, os store.OrgStore, job *core.RunnerJob, status core.RunnerJobStatus, from *core.RunnerJob) error {
	mode, tier, node, machine, lease, container, started := from.ExecutionMode, from.TierUsed, from.NodeID, from.MachineID, from.LeaseID, from.ContainerID, from.StartedAt
	upd := store.RunnerJobUpdate{
		Status: status, ExecutionMode: &mode, TierUsed: &tier, NodeID: &node, MachineID: &machine,
		LeaseID: &lease, ContainerID: &container, StartedAt: &started,
	}
	if job.Error != originUnverified {
		upd.Error = new(string)
	}
	return os.UpdateRunnerJobState(ctx, job.ID, upd)
}

// exchange gives job the placement of holder, whose runner it is on, and holder what job had.
func exchange(ctx context.Context, os store.OrgStore, job, holder *core.RunnerJob) error {
	if job.LeaseID == "" {
		if err := requeue(ctx, os, holder); err != nil {
			return err
		}
	} else if err := move(ctx, os, holder, job.Status, job); err != nil {
		return err
	}
	return move(ctx, os, job, holder.Status, holder)
}

// requeue puts a job whose runner was taken back in the queue.
func requeue(ctx context.Context, os store.OrgStore, job *core.RunnerJob) error {
	return move(ctx, os, job, core.RunnerJobQueued, &core.RunnerJob{ExecutionMode: job.ExecutionMode})
}

// keyLock is a mutex per key that forgets keys nobody holds.
type keyLock struct {
	mu   sync.Mutex
	held map[string]chan struct{}
}

// lock returns the unlock for key; calling it again does nothing.
func (k *keyLock) lock(key string) func() {
	for {
		k.mu.Lock()
		busy, ok := k.held[key]
		if !ok {
			break
		}
		k.mu.Unlock()
		<-busy
	}
	if k.held == nil {
		k.held = map[string]chan struct{}{}
	}
	free := make(chan struct{})
	k.held[key] = free
	k.mu.Unlock()
	return sync.OnceFunc(func() {
		k.mu.Lock()
		delete(k.held, key)
		k.mu.Unlock()
		close(free)
	})
}
