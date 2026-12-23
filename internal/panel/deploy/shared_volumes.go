package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Shared volumes (ARCHITECTURE "Shared volumes"). A follower mounts the engine volume of its
// owner in the deployment's environment (berth-<org>-<owner>-<env>-<name>, the owner's volume
// generation), so a preview pair never touches production's volume, and it runs on the node
// that holds the owner's volumes: there is no other copy of them.

// volumeOwner is the service whose volumes this run's service mounts, resolved by
// waitVolumeOwner.
type volumeOwner struct {
	id, name string
	gen      int // the owner's Blue-Green volume generation in this environment
}

// ownerVolumeNode is the node holding ownerID's volumes in envID: its recorded pin, else (data
// from before pins were recorded) the node of its newest instance that got a container and did
// not fail; "" when it has none there.
func ownerVolumeNode(ctx context.Context, os store.OrgStore, ownerID, envID string) (string, error) {
	pin, err := os.VolumeNode(ctx, ownerID, envID)
	if err != nil || pin != "" {
		return pin, err
	}
	insts, err := os.ServiceInstances(ctx, ownerID, envID)
	if err != nil {
		return "", err
	}
	var newest time.Time
	for _, i := range insts {
		if i.ContainerID != "" && i.NodeID != "" && i.State != core.InstanceFailed && (pin == "" || i.CreatedAt.After(newest)) {
			pin, newest = i.NodeID, i.CreatedAt
		}
	}
	return pin, nil
}

// firstShared is the first volume svc mounts from another service (for messages).
func firstShared(svc *core.Service) string {
	for _, v := range svc.Volumes {
		if v.FromService != "" {
			return v.Name
		}
	}
	return ""
}

// noteVolumeLocks warns, once per deployment, that the volumes this service shares carry no
// file locks between the services mounting them on a gVisor node (core.SharedVolumeLocks). Both
// sides are told, the owner because the data at risk is its own, and only of services that have
// a container in this environment: the volume of a preview is not shared with production's
// follower. It only informs, so a failed lookup is logged and the deployment goes on.
func (r *run) noteVolumeLocks(ctx context.Context, node core.Node) {
	if !node.Runsc || len(r.svc.Volumes) == 0 {
		return
	}
	r.mu.Lock()
	owner, done := r.owner, r.lockNoted
	r.lockNoted = true
	r.mu.Unlock()
	if done {
		return
	}
	ownerID := r.svc.ID
	if owner != nil {
		ownerID = owner.id
	}
	all, err := r.os.Services(ctx, r.svc.ProjectID)
	if err != nil {
		r.o.log.Warn("load the services sharing a volume", "service", r.svc.ID, "err", err)
		return
	}
	var vols, with []string
	shared := func(s *core.Service) {
		for _, v := range s.Volumes {
			if v.FromService == ownerID && !slices.Contains(vols, v.Name) {
				vols = append(vols, v.Name)
			}
		}
	}
	if owner != nil {
		with = append(with, owner.name) // waitVolumeOwner found its volumes here
		shared(r.svc)
	}
	for _, f := range core.VolumeFollowers(ownerID, all) {
		if f.ID == r.svc.ID {
			continue
		}
		insts, err := r.os.ServiceInstances(ctx, f.ID, r.env.ID)
		if err != nil {
			r.o.log.Warn("load the instances of a service sharing a volume", "service", f.ID, "err", err)
			continue
		}
		if !slices.ContainsFunc(insts, func(i core.Instance) bool {
			return i.ContainerID != "" && i.State != core.InstanceStopped && i.State != core.InstanceFailed
		}) {
			continue
		}
		with = append(with, f.Name)
		if owner == nil {
			shared(&f)
		}
	}
	if len(vols) == 0 || len(with) == 0 {
		return
	}
	slices.Sort(vols)
	if owner != nil {
		slices.Sort(with[1:])
	} else {
		slices.Sort(with)
	}
	what := "volume " + vols[0] + " is"
	if len(vols) > 1 {
		what = "volumes " + strings.Join(vols, ", ") + " are"
	}
	msg := fmt.Sprintf("Warning: %s shared with %s; %s.", what, strings.Join(with, ", "), core.SharedVolumeLocks)
	r.event(ctx, "", msg)
	r.logf(ctx, "%s", msg)
}

// waitVolumeOwner waits, like a linked database, until the owner of the volume this service
// mounts has created it in this environment (it has a volume node): a queued or running owner
// deployment is waited for with the worker slot parked; a failed one, or none at all after a
// short grace (services deployed together queue a moment apart), fails this deployment with
// what to do. The share is checked again against the project as it is now, since the owner may
// have changed since the follower was saved.
func (r *run) waitVolumeOwner(ctx context.Context) error {
	ownerID := r.svc.VolumeOwner()
	if ownerID == "" {
		return nil
	}
	all, err := r.os.Services(ctx, r.svc.ProjectID)
	if err != nil {
		return fmt.Errorf("could not load the project's services: %w", err)
	}
	if err := core.CheckVolumeShares(r.svc, all); err != nil {
		return fmt.Errorf("the shared volume cannot be mounted: %w", err)
	}
	i := slices.IndexFunc(all, func(s core.Service) bool { return s.ID == ownerID })
	owner, vol := all[i].Name, firstShared(r.svc) // CheckVolumeShares found it
	active, maxWait, poll := r.o.cfg.PullTimeout+r.o.cfg.RunTimeout, r.o.cfg.BuildTimeout, r.o.cfg.CancelPoll
	if active <= 0 {
		active = 20 * time.Minute
	}
	if maxWait <= 0 {
		maxWait = time.Hour
	}
	maxWait = max(maxWait, active)
	if poll <= 0 {
		poll = time.Second
	}
	grace := min(30*time.Second, 30*poll)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	started := r.o.cfg.Now()
	last := started
	var running time.Duration
	announced := false
	var unpark func(context.Context) error
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	for {
		node, err := ownerVolumeNode(ctx, r.os, ownerID, r.env.ID)
		if err != nil {
			return fmt.Errorf("could not load the node of the shared volume: %w", err)
		}
		removedPin := ""
		if node != "" {
			n, nerr := r.o.store.System().Node(ctx, node)
			switch {
			case errors.Is(nerr, core.ErrNotFound) || nerr == nil && !n.Worker && n.CertSerial == "":
				// The owner's volume pin points at a removed node. Wait if the owner is deploying
				// (about to re-pin on a live node), or fail clearly once grace expires.
				removedPin = node
				node = ""
			case nerr != nil:
				return fmt.Errorf("could not load node %s: %w", node, nerr)
			}
		}
		if node != "" {
			if unpark != nil {
				if err := unpark(ctx); err != nil {
					return fmt.Errorf("waiting for %s: %w", owner, err)
				}
			}
			gen, err := r.os.VolumeGeneration(ctx, ownerID, r.env.ID)
			if err != nil {
				return fmt.Errorf("could not load the shared volume's generation: %w", err)
			}
			if announced {
				r.event(ctx, "", "Done waiting for "+owner)
			}
			r.mu.Lock()
			r.owner = &volumeOwner{id: ownerID, name: owner, gen: gen}
			r.mu.Unlock()
			return nil
		}
		newest, err := r.os.Deployments(ctx, ownerID, r.env.ID, 1)
		if err != nil {
			return fmt.Errorf("could not load the deployments of %s: %w", owner, err)
		}
		now := r.o.cfg.Now()
		waited := now.Sub(started)
		switch {
		case len(newest) > 0 && newest[0].Status == core.DeployFailed:
			msg := fmt.Sprintf("volume %s is shared from %s, whose newest deployment in this environment (%s) failed before it created the volume; fix %s and deploy it, then deploy this service", vol, owner, newest[0].ID, owner)
			r.event(ctx, "", "Not starting: "+msg)
			return errors.New(msg)
		case len(newest) > 0 && newest[0].InProgress():
			if !announced {
				announced = true
				r.event(ctx, "", fmt.Sprintf("Waiting for %s to create volume %s, which this service mounts, in this environment", owner, vol))
			}
			if newest[0].Status != core.DeployQueued {
				running += now.Sub(last)
			}
		case waited >= grace:
			if removedPin != "" {
				msg := fmt.Sprintf("volume %s is shared from %s, whose volumes were on node %s, which has been removed; deploy %s first (it starts on a new, empty volume), then this service", vol, owner, removedPin, owner)
				r.event(ctx, "", "Not starting: "+msg)
				return errors.New(msg)
			}
			msg := fmt.Sprintf("volume %s is shared from %s, which has not run in this environment, so the volume does not exist here yet: deploy %s first, then this service", vol, owner, owner)
			r.event(ctx, "", "Not starting: "+msg)
			return errors.New(msg)
		}
		last = now
		if running >= active || waited >= maxWait {
			msg := fmt.Sprintf("gave up waiting for %s to create volume %s after %s (%s of it deploying)", owner, vol, waited.Round(time.Second), running.Round(time.Second))
			r.event(ctx, "", "Not starting: "+msg)
			return errors.New(msg)
		}
		if unpark == nil {
			unpark, release = r.o.parkSlot() // park during both grace and active owner waits so the owner can take a slot
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s: %w", owner, ctx.Err())
		case <-ticker.C:
		}
	}
}

// sharedVolumeNode is the node of the volumes this service mounts from ownerID in this
// environment, where it must run. Before waitVolumeOwner resolved the owner (a build without a
// registry) an unknown node is "", afterwards it is an error.
func (r *run) sharedVolumeNode(ctx context.Context, ownerID string) (string, error) {
	r.mu.Lock()
	owner := r.owner
	r.mu.Unlock()
	name := ownerID
	if owner != nil {
		name = owner.name
	}
	node, err := ownerVolumeNode(ctx, r.os, ownerID, r.env.ID)
	if err != nil {
		return "", fmt.Errorf("could not load the node of the shared volume: %w", err)
	}
	if node == "" {
		if owner == nil {
			return "", nil
		}
		return "", fmt.Errorf("volume %s is shared from %s, which has no volumes in this environment; deploy %s first", firstShared(r.svc), name, name)
	}
	n, err := r.o.store.System().Node(ctx, node)
	switch {
	case errors.Is(err, core.ErrNotFound) || err == nil && !n.Worker && n.CertSerial == "":
		return "", fmt.Errorf("volume %s is shared from %s, whose volumes were on node %s, which has been removed; deploy %s first (it starts on a new, empty volume), then this service", firstShared(r.svc), name, node, name)
	case err != nil:
		return "", fmt.Errorf("could not load node %s: %w", node, err)
	}
	return node, nil
}

// shareBlocker is why svc cannot be moved to another node on its own ("" when it shares no
// volume): an owner and its followers must stay on one node, and a move copies one service's
// volumes and stops only its writers. Node moves (taking a node offline, a service migration)
// refuse such services until the share is removed.
func (o *Orchestrator) shareBlocker(ctx context.Context, orgID string, svc *core.Service) (string, error) {
	os := o.store.Org(orgID)
	if ownerID := svc.VolumeOwner(); ownerID != "" {
		name := ownerID
		if owner, err := os.Service(ctx, ownerID); err == nil {
			name = owner.Name
		}
		return fmt.Sprintf("it mounts volume %s of %s; services that share a volume stay on one node and are not moved yet: remove the shared volume from it (or delete it), move %s, then share again", firstShared(svc), name, name), nil
	}
	all, err := os.Services(ctx, svc.ProjectID)
	if err != nil {
		return "", err
	}
	followers := core.VolumeFollowers(svc.ID, all)
	if len(followers) == 0 {
		return "", nil
	}
	names := make([]string, len(followers))
	for i, f := range followers {
		names[i] = f.Name
	}
	return fmt.Sprintf("its volumes are shared with %s; services that share a volume stay on one node and are not moved yet: remove the shared volume from them (or delete them) first", strings.Join(names, ", ")), nil
}

// volumeFollowersOf are the services of svc's project that mount one of its volumes.
func volumeFollowersOf(ctx context.Context, os store.OrgStore, svc *core.Service) ([]core.Service, error) {
	all, err := os.Services(ctx, svc.ProjectID)
	if err != nil {
		return nil, err
	}
	return core.VolumeFollowers(svc.ID, all), nil
}

// holdFollowers stops the services that mount svc's volumes in envID and holds their
// deployments, for a quiesced backup or a restore of svc's volumes: a follower writes to the
// owner's volume like the owner does, and after a restore it must mount the new generation.
// resume releases the holds and restarts the followers that were running (on the owner's
// current generation and node). It is idempotent. allowDeadNodes is stopServiceInstances'.
func (o *Orchestrator) holdFollowers(ctx context.Context, os store.OrgStore, svc *core.Service, envID, reason string, allowDeadNodes bool) (resume func(context.Context), err error) {
	followers, err := volumeFollowersOf(ctx, os, svc)
	if err != nil {
		return nil, err
	}
	type held struct {
		svc     core.Service
		release func()
		live    bool
	}
	var hs []held
	var once sync.Once
	resume = func(rctx context.Context) {
		once.Do(func() {
			for _, h := range hs {
				h.release()
				if !h.live {
					continue
				}
				cctx, cancel := context.WithTimeout(context.WithoutCancel(rctx), o.cfg.RouteTimeout)
				fresh, ferr := os.Service(cctx, h.svc.ID)
				env, eerr := os.Environment(cctx, envID)
				if ferr == nil && eerr == nil && !fresh.Deleting && !fresh.Paused && env.Status == core.EnvActive {
					if _, qerr := o.queueOffline(cctx, &offlineJob{org: os.OrgID(), env: envID, svc: fresh}, "to restart the service after the owner of its shared volume ("+svc.Name+") was stopped for its volumes"); qerr != nil {
						o.log.Warn("restart a shared volume's follower", "service", fresh.ID, "err", qerr)
					}
				}
				cancel()
			}
		})
	}
	for i := range followers {
		f := &followers[i]
		release := o.stopRuns(ctx, f.ID+"|"+envID, errors.New(reason))
		o.cancelQueuedFor(ctx, os, f.ID, envID)
		live, stopped, err := o.stopServiceInstances(ctx, os, f, envID, allowDeadNodes)
		hs = append(hs, held{svc: *f, release: release, live: live || stopped})
		if err != nil {
			resume(ctx)
			return nil, fmt.Errorf("stop %s, which mounts a volume of %s: %w", f.Name, svc.Name, err)
		}
	}
	return resume, nil
}
