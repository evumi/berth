package capabilities

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/envsecrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues"
)

// Queues and alarms (ARCHITECTURE "Queues and alarms"): what the agents need to serve
// /v1/queues and /v1/alarms and to deliver (EnvQueues, pushed with the environment's config).
// The signing secret and the queue key are the environment's platform secrets (envsecrets),
// shared with Cron; envsecrets.Inject (in cron.AgentsWrapper) gives new containers
// BERTH_SIGNING_SECRET when queues or alarms is on.

// capSet is the project's enabled capabilities.
func capSet(ctx context.Context, os store.OrgStore, projectID string) (map[string]bool, error) {
	caps, err := os.ProjectCapabilities(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, c := range caps {
		out[c] = true
	}
	return out, nil
}

// QueueMessagesPerDay is the per-environment daily limit the agents enforce.
func (m *Manager) queueMessagesPerDay() int {
	if m.MessagesPerDay != 0 {
		return max(m.MessagesPerDay, 0)
	}
	return queues.DefaultMessagesPerDay
}

// EnvQueues is the queues entry of an environment's agent cache (config.Syncer): the
// environment's Valkey user, its message key and signing secret, and its queue definitions.
// nil when neither queues nor alarms is on for the project.
func (m *Manager) EnvQueues(ctx context.Context, orgID, projectID, envID string) (*agentpb.EnvQueues, error) {
	os := m.Store.Org(orgID)
	env, err := capabilityscope.Resolve(ctx, os, projectID, envID)
	if err != nil {
		return nil, err
	}
	if env.ProjectID != projectID {
		return nil, core.ErrNotFound
	}
	if env.Status.RemovesData() {
		return nil, nil
	}
	caps, err := capSet(ctx, os, env.ProjectID)
	if err != nil || !caps[core.CapabilityQueues] && !caps[core.CapabilityAlarms] {
		return nil, err
	}
	pv, err := os.ProjectValkey(ctx, env.ProjectID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil || pv.Status == store.ValkeyDeleting {
		return nil, err
	}
	user, pw, err := m.ensureUser(ctx, os, env, pv)
	if err != nil {
		return nil, err
	}
	key, err := envsecrets.Key(ctx, m.Box, os, env.ID, store.SecretQueueKey)
	if err != nil {
		return nil, err
	}
	sig, err := envsecrets.Get(ctx, m.Box, os, env.ID, store.SecretSigning)
	if err != nil {
		return nil, err
	}
	eq := &agentpb.EnvQueues{ResourceEnvironmentId: env.ID, User: user.Username, Password: string(pw), Prefix: UserPrefix(user), MessageKey: key,
		SigningSecret: string(sig), Alarms: caps[core.CapabilityAlarms], QueuesEnabled: caps[core.CapabilityQueues],
		MessagesPerDay: int64(m.queueMessagesPerDay())}
	if pv.Status == store.ValkeyReady {
		if t, err := m.target(ctx, os, pv); err == nil {
			eq.Backend = t.backend
			// A message is on a majority of the members, so it survives the primary's node.
			eq.ReplicaAcks = int32(t.acks)
			eq.Members, eq.Probe = m.forwarderProbe(ctx, os, pv, t)
		}
	}
	defs, err := os.Queues(ctx, env.ID)
	if err != nil {
		return nil, err
	}
	for _, q := range defs {
		alarms := q.Name == queues.AlarmQueue
		if alarms && !caps[core.CapabilityAlarms] || !alarms && !caps[core.CapabilityQueues] {
			continue
		}
		eq.Queues = append(eq.Queues, &agentpb.QueueDef{Name: q.Name, Mode: q.Mode, ConsumerServiceId: q.ConsumerServiceID, Path: q.Path,
			MaxBatchSize: int32(q.MaxBatchSize), MaxBatchTimeoutSeconds: int32(q.MaxBatchTimeout), Concurrency: int32(q.Concurrency),
			MaxAttempts: int32(q.MaxAttempts), TimeoutSeconds: int32(q.TimeoutSeconds), RetentionSeconds: int32(q.RetentionSeconds), RouteToConsumers: q.RouteToConsumers && !alarms})
	}
	return eq, nil
}

// def is the engine's view of a stored queue.
func def(q *store.Queue) queues.Def {
	if q.Name == queues.AlarmQueue {
		return queues.AlarmDef(q.EnvironmentID, time.Duration(q.TimeoutSeconds)*time.Second)
	}
	return queues.Def{Env: q.EnvironmentID, Name: q.Name, Mode: q.Mode, BatchSize: q.MaxBatchSize,
		BatchWait: time.Duration(q.MaxBatchTimeout) * time.Second, Concurrency: q.Concurrency, MaxAttempts: q.MaxAttempts,
		Timeout: time.Duration(q.TimeoutSeconds) * time.Second, Retention: time.Duration(q.RetentionSeconds) * time.Second}
}

// adminExec runs engine commands as the Valkey's admin user through its agent.
type adminExec struct {
	m *Manager
	t *target
}

func (a adminExec) Exec(ctx context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
	req := &agentpb.ValkeyExec{ContainerId: a.t.containerID}
	for _, c := range cmds {
		req.Commands = append(req.Commands, &agentpb.ValkeyCommand{Args: c})
	}
	return a.m.execRaw(ctx, a.t, req)
}

// ReplicaAcks makes the panel's own sends (and redrives) as durable as an agent's.
func (a adminExec) ReplicaAcks() int {
	if a.t == nil {
		return 0
	}
	return a.t.acks
}

// Preview creation and closure do not create, copy, or remove capability data.
func (m *Manager) SnapshotPreview(ctx context.Context, orgID string, preview *core.Environment) error {
	return nil
}
func (m *Manager) Drop(ctx context.Context, orgID, envID string) error { return nil }

func (m *Manager) envChanged(orgID, envID string) {
	if m.Push != nil {
		m.Push.EnvChanged(orgID, envID)
		os := m.Store.Org(orgID)
		if e, err := os.Environment(context.Background(), envID); err == nil && e.CapabilityScope {
			if es, err := os.Environments(context.Background(), e.ProjectID); err == nil {
				for _, other := range es {
					if other.Kind == core.EnvPreview && !other.Status.RemovesData() {
						m.Push.EnvChanged(orgID, other.ID)
					}
				}
			}
		}
	}
}

// hasCap reports whether name is in caps (the sorted list the store returns).
func hasCap(caps []string, name string) bool { return slices.Contains(caps, name) }

// isPlatformName reports names the API never shows as queues.
func isPlatformName(name string) bool { return strings.HasPrefix(name, "_") }

func (sc *scope) def(q *store.Queue) queues.Def { d := def(q); d.Namespace = sc.namespace; return d }
