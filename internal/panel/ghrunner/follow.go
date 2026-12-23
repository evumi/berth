// GitHub does not tie a job to the runner made for it: it gives a queued job to any online
// runner of the repository with matching labels. A runner is therefore its lease (it is named
// after it), and a job's placement follows the runner GitHub reports for it.
package ghrunner

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	promote        string             // lease positively verified to run a trusted job
	demote         []string           // leases of runners whose cache tokens may no longer write
	stop           *core.MachineLease // runner to stop: a job that may not run took it
	release        string             // lease of a spent runner that no job holds
	destroyMachine string             // standalone VM to destroy if already unheld after untrusted job
	requeued       bool
}

func (c *runnerCleanup) addDemote(leaseID string) {
	if leaseID == "" || slices.Contains(c.demote, leaseID) {
		return
	}
	c.demote = append(c.demote, leaseID)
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
	var verifyLease string
	var verifyTrusted bool
	var poisonLeases []string
	var clearLeases []string

	err := m.st.Tx(ctx, func(tx store.Store) error {
		after = runnerCleanup{}
		verifyLease, verifyTrusted = "", false
		poisonLeases, clearLeases = nil, nil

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
		cancelled := (done && strings.EqualFold(ev.Conclusion, "cancelled")) || (job != nil && job.Status == core.RunnerJobCancelled)
		untrusted := job == nil || !trustedJob(job)
		if untrusted || cancelled {
			// Even after the lease is gone: a warm VM that ran an untrusted, unrecorded,
			// or cancelled job must not serve again.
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
		if !allowed || untrusted || cancelled {
			// The cache token stays with the runner. Ensure it cannot write.
			after.addDemote(leaseID)
			verifyLease, verifyTrusted = leaseID, false
			if !held && lease.NodeID == "" && lease.MachineID != "" {
				after.destroyMachine = lease.MachineID
			}
		} else {
			// Positively verified via GitHub RunnerName that a trusted, allowed job ran on leaseID.
			verifyLease, verifyTrusted = leaseID, true
			if !done && held && !job.Status.IsTerminal() {
				after.promote = leaseID
			}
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
			// Path A: holder is about to be moved onto job's old VM/lease. If holder is not
			// trusted, force job's VM single-use and demote its cache token immediately.
			if job.LeaseID != "" || job.MachineID != "" {
				if !trustedJob(holder) {
					if err := singleUse(ctx, tx, job.MachineID); err != nil {
						return err
					}
					after.addDemote(job.LeaseID)
					if job.LeaseID != "" {
						poisonLeases = append(poisonLeases, job.LeaseID)
					}
				} else if job.LeaseID != "" {
					// job did not run on job.LeaseID, and holder is not yet confirmed on it.
					clearLeases = append(clearLeases, job.LeaseID)
				}
			}
			return exchange(ctx, os, job, holder)
		default:
			// The runner has no non-terminal job on record, while job is still active.
			if job.LeaseID != "" && job.LeaseID != leaseID {
				clearLeases = append(clearLeases, job.LeaseID)
			}
			if held {
				// Attach active job to the live runner lease so CancelJob, VM callbacks,
				// container exit handlers, and the reconciler keep tracking it.
				mode := job.ExecutionMode
				tier := job.TierUsed
				if lease.NodeID == "" && lease.MachineID != "" {
					mode = core.RunnerModeVM
					if tier == "" {
						tier = "elastic_vm"
					}
				}
				return move(ctx, os, job, job.Status, &core.RunnerJob{
					ExecutionMode: mode,
					TierUsed:      tier,
					NodeID:        lease.NodeID,
					MachineID:     lease.MachineID,
					LeaseID:       lease.ID,
					StartedAt:     job.StartedAt,
				})
			}
			// The lease is already released; detach job from any other runner it never used.
			if job.LeaseID != "" {
				if err := move(ctx, os, job, job.Status, &core.RunnerJob{
					ExecutionMode: job.ExecutionMode, StartedAt: job.StartedAt,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err == nil {
		if verifyLease != "" {
			m.markLeaseVerified(verifyLease, verifyTrusted)
		}
		for _, id := range poisonLeases {
			m.markLeaseVerified(id, false)
		}
		for _, id := range clearLeases {
			m.clearLeaseVerified(id)
		}
	}
	return after, err
}

// maxNotRun is how many runners may end without running the job they were made for. Every one
// costs a container or a VM, and with a runner image that exits at once it would never stop.
const maxNotRun = 3

// giveBack verifies with GitHub whether the job holding leaseID actually ran on runnerName(leaseID).
//   - If GitHub still has the job queued (and completedOK), requeues it (up to maxNotRun),
//     destroys any standalone VM, and returns true.
//   - Path B: if GitHub reports the job on a different runner (det.RunnerName != runnerName(leaseID)),
//     detaches the job without corrupting its status, destroys any standalone VM (since an unknown
//     or untrusted job ran on leaseID), replays GitHub's state for the job, and returns true.
//   - If GitHub positively confirms det.RunnerName == runnerName(leaseID), records lease verification
//     for fail-closed VM reuse and returns false so the caller finishes the job normally.
func (m *Manager) giveBack(ctx context.Context, orgID, leaseID string, completedOK bool) bool {
	job, err := m.st.Org(orgID).RunnerJobByLease(ctx, leaseID)
	if err != nil || m.gh == nil {
		return false
	}
	det, err := m.gh.GetWorkflowJob(ctx, job.GitHubInstallationID, job.GitHubRepoID, job.GitHubJobID)
	if err != nil {
		return false
	}
	wantRunner := runnerName(leaseID)
	if strings.EqualFold(det.Status, "queued") {
		if !completedOK {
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
		m.markLeaseVerified(leaseID, false)
		if m.cache != nil {
			m.cache.Demote(leaseID)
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
		if job.NodeID == "" && job.MachineID != "" {
			_ = m.st.Tx(ctx, func(tx store.Store) error { return singleUse(ctx, tx, job.MachineID) })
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

	// Path B: job ran (or is running) on a DIFFERENT runner than leaseID!
	// Never finish job from this runner's report, and never keep this VM warm for reuse.
	if det.RunnerName != "" && det.RunnerName != wantRunner {
		m.schedMu.Lock()
		cur, err := m.st.Org(orgID).RunnerJobByLease(ctx, leaseID)
		moved := err != nil || cur.ID != job.ID
		if !moved {
			err = move(ctx, m.st.Org(orgID), cur, cur.Status, &core.RunnerJob{
				ExecutionMode: cur.ExecutionMode,
				StartedAt:     cur.StartedAt,
			})
		}
		m.schedMu.Unlock()
		if moved || err != nil {
			return false
		}
		m.markLeaseVerified(leaseID, false)
		if m.cache != nil {
			m.cache.Demote(leaseID)
		}
		if job.NodeID == "" && job.MachineID != "" {
			_ = m.st.Tx(ctx, func(tx store.Store) error { return singleUse(ctx, tx, job.MachineID) })
		}
		m.release(ctx, leaseID, job.MachineID, "not_run", false)
		if job.NodeID == "" && job.MachineID != "" && m.machines != nil {
			_ = m.machines.DeleteMachine(ctx, job.MachineID)
		}
		ev := github.WorkflowJobEvent{
			InstallationID: job.GitHubInstallationID,
			RepoID:         job.GitHubRepoID,
			RepoFullName:   job.GitHubRepoFullName,
			IsPrivate:      job.IsPrivate,
			RunID:          job.GitHubRunID,
			JobID:          job.GitHubJobID,
			HeadSHA:        job.HeadSHA,
			Labels:         job.Labels,
			Conclusion:     det.Conclusion,
			RunnerName:     det.RunnerName,
		}
		switch {
		case strings.EqualFold(det.Status, "completed"):
			ev.Action = "completed"
			_ = m.onJobCompleted(ctx, orgID, ev)
		case strings.EqualFold(det.Status, "in_progress"):
			ev.Action = "in_progress"
			_ = m.onJobInProgress(ctx, orgID, ev)
		}
		m.dispatchQueuedJobs(ctx)
		return true
	}

	// Positive confirmation: GitHub says this exact job ran on this exact runner lease.
	if det.RunnerName == wantRunner {
		allowed, merr := mayRun(ctx, m.st.Org(orgID), job)
		m.markLeaseVerified(leaseID, merr == nil && allowed && trustedJob(job))
	}
	return false
}

// cleanUp stops and releases what followLocked set aside, and reports whether jobs may
// be waiting for it.
func (m *Manager) cleanUp(ctx context.Context, orgID string, after runnerCleanup) bool {
	if m.cache != nil {
		for _, leaseID := range after.demote {
			m.cache.Demote(leaseID)
		}
		if after.promote != "" && !slices.Contains(after.demote, after.promote) {
			m.cache.Promote(after.promote)
		}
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
	if after.destroyMachine != "" && m.machines != nil {
		if leases, err := m.st.System().ActiveLeasesByMachine(ctx, after.destroyMachine, m.now()); err == nil && len(leases) == 0 {
			if inst, err := m.st.System().Machine(ctx, after.destroyMachine); err == nil && inst.BootstrapMode == core.BootstrapStandaloneRunner && !inst.State.IsTerminal() {
				if err := m.machines.DeleteMachine(ctx, after.destroyMachine); err != nil {
					m.log.Warn("delete unheld untrusted runner machine failed", "machine", after.destroyMachine, "err", err)
				}
			}
		}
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
