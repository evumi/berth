package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/presence"
	"github.com/evumi/berth/internal/panel/scheduler"
)

// joinGrace is how long a node that just connected may stay unschedulable before that counts: the
// scheduler leaves it out until it has joined the mesh again.
const joinGrace = 30 * time.Second

// awaitNodes waits for the nodes this run is bound to (its data, its port or its image is there)
// while they are on their way back. After a restart of the panel the agents reconnect one by one
// and the first of them starts the queue. A run that does not wait for the others fails, and for
// a service whose old copy the interrupted deployment had stopped nothing starts it again.
func (r *run) awaitNodes(ctx context.Context) error {
	bound, err := r.boundNodes(ctx)
	if err != nil {
		return err
	}
	return r.awaitNodeList(ctx, bound)
}

func (r *run) awaitNodeList(ctx context.Context, bound [][]string) error {
	var unpark func(context.Context) error
	for _, nodes := range bound {
		for {
			missing, err := r.o.comingBack(ctx, nodes)
			if err != nil {
				return fmt.Errorf("load the service's node: %w", err)
			}
			if missing == "" {
				break
			}
			if unpark == nil {
				r.event(ctx, "", fmt.Sprintf("Waiting for node %s to reconnect: this service can only run there.", missing))
				var release func()
				unpark, release = r.o.parkSlot() // waiting must not hold a worker slot
				defer release()
			}
			r.o.resumeLeftBehind(ctx, r)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(r.o.cfg.CancelPoll):
			}
		}
	}
	if unpark != nil {
		return unpark(ctx)
	}
	return nil
}

// boundNodes are the places this run needs, each a list of nodes of which one is enough.
func (r *run) boundNodes(ctx context.Context) ([][]string, error) {
	var out [][]string
	if pin := r.pinnedNode(); pin != "" {
		out = append(out, []string{pin})
	}
	if databases.Replicated(r.svc) {
		members, err := r.os.DBMembers(ctx, r.svc.ID, r.env.ID)
		if err != nil {
			return nil, fmt.Errorf("load the database's members: %w", err)
		}
		// With more members a deployment goes on without one that is away: that is how a failover
		// restores the database. Only the retry of an interrupted deployment needs them all, and
		// the proxies too: a switchover that was cut short left them holding queries.
		retry := r.dep.Trigger == core.TriggerRestartRetry
		if len(members) == 1 || retry {
			for _, m := range members {
				if m.NodeID != "" {
					out = append(out, []string{m.NodeID})
				}
			}
		}
		if retry {
			insts, err := r.os.ServiceInstances(ctx, r.svc.ID, r.env.ID)
			if err != nil {
				return nil, fmt.Errorf("load the database's proxies: %w", err)
			}
			for _, i := range insts {
				if i.Member == databases.ProxyMember && i.State == core.InstanceHealthy {
					out = append(out, []string{i.NodeID})
				}
			}
		}
	} else if pin, err := r.volumeNode(ctx); err != nil {
		return nil, err
	} else if pin != "" {
		out = append(out, []string{pin})
	}
	if len(r.only) > 0 {
		out = append(out, r.only)
	}
	return out, nil
}

// resumeLeftBehind looks for proxies of the run's database that an interrupted deployment left
// paused, on the nodes that are connected already: this run holds the service's slot, so the
// passes that would find them do not get in, and their clients would wait as long as the run. A
// proxy that is known to run is left alone.
func (o *Orchestrator) resumeLeftBehind(ctx context.Context, r *run) {
	if r.svc == nil || r.env == nil || !databases.Replicated(r.svc) || o.cfg.ReadRouteInterval < 0 {
		return
	}
	k := redisTarget{os: r.os, svc: r.svc, env: r.env.ID}
	var err error
	switch r.svc.Source.DatabaseKind {
	case "postgres":
		err = o.settleWriteRoute(ctx, k)
	case "mysql":
		err = o.settleMembers(ctx, k)
	}
	if err != nil && ctx.Err() == nil {
		o.log.Warn("resume database proxies left paused", "service", r.svc.ID, "err", err)
	}
}

// comingBack names a node to wait for when none of nodes takes work now. "": one does, or none is
// expected back and placement says why.
func (o *Orchestrator) comingBack(ctx context.Context, nodes []string) (string, error) {
	clock := presence.Clock{Now: o.cfg.Now, Grace: o.cfg.OfflineGrace}
	anywhere := scheduler.WithRegions(ctx, nil)
	name := ""
	for _, id := range nodes {
		if _, err := o.placer.Place(anywhere, 1, 0, []string{id}); err == nil {
			return "", nil
		}
		n, err := o.store.System().Node(ctx, id)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		o.mu.Lock()
		joining := n.Status == core.NodeOnline && o.cfg.Now().Sub(o.helloAt[id]) < joinGrace
		o.mu.Unlock()
		if n.OfflineState == core.NodeInService && (joining || clock.Reconnecting(*n)) {
			name = nodeName(*n)
		}
	}
	return name, nil
}
