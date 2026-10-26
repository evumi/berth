package capabilities

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues"
)

// Queues and alarms (ARCHITECTURE "Queues and alarms"): what the agents need to serve
// /v1/queues and /v1/alarms and to deliver (EnvQueues, pushed with the environment's config),
// the platform secrets of an environment, and BERTH_SIGNING_SECRET for new containers.

// EnvSigningSecret is the platform variable with the environment's signing secret.
const EnvSigningSecret = "BERTH_SIGNING_SECRET"

// secretPurpose is the SealOrgSecret purpose of an environment platform secret.
func secretPurpose(p string) string { return "env-" + p }

// envSecret returns the environment's secret of purpose, creating it on first use.
func (m *Manager) envSecret(ctx context.Context, os store.OrgStore, envID, purpose string) ([]byte, error) {
	s, err := os.EnvSecret(ctx, envID, purpose)
	if errors.Is(err, core.ErrNotFound) {
		var v []byte
		switch purpose {
		case store.SecretSigning:
			b, gerr := queues.NewKey()
			if gerr != nil {
				return nil, gerr
			}
			v = []byte(hex.EncodeToString(b))
		case store.SecretQueueKey:
			if v, err = queues.NewKey(); err != nil {
				return nil, err
			}
		default:
			return nil, errors.New("capabilities: unknown environment secret " + purpose)
		}
		c, n, serr := m.Box.SealOrgSecret(ctx, os.OrgID(), secretPurpose(purpose), envID, v)
		if serr != nil {
			return nil, serr
		}
		s, err = os.CreateEnvSecret(ctx, &store.EnvSecret{EnvironmentID: envID, Purpose: purpose, Cipher: c, Nonce: n, CreatedAt: m.now()})
	}
	if err != nil {
		return nil, err
	}
	return m.Box.OpenOrgSecret(ctx, os.OrgID(), secretPurpose(purpose), envID, s.Cipher, s.Nonce)
}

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
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	if env.Status == core.EnvDeleted {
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
	key, err := m.envSecret(ctx, os, env.ID, store.SecretQueueKey)
	if err != nil {
		return nil, err
	}
	sig, err := m.envSecret(ctx, os, env.ID, store.SecretSigning)
	if err != nil {
		return nil, err
	}
	eq := &agentpb.EnvQueues{User: user.Username, Password: string(pw), Prefix: Prefix(env.ID), MessageKey: key,
		SigningSecret: string(sig), Alarms: caps[core.CapabilityAlarms], QueuesEnabled: caps[core.CapabilityQueues],
		MessagesPerDay: int64(m.queueMessagesPerDay())}
	if pv.Status == store.ValkeyReady {
		if t, err := m.target(ctx, os, pv); err == nil {
			eq.Backend = t.backend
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
			MaxAttempts: int32(q.MaxAttempts), TimeoutSeconds: int32(q.TimeoutSeconds), RetentionSeconds: int32(q.RetentionSeconds)})
	}
	return eq, nil
}

// signingSecretFor returns the environment's signing secret when queues or alarms is on for
// its project ("" otherwise): new containers get it as BERTH_SIGNING_SECRET.
func (m *Manager) signingSecretFor(ctx context.Context, os store.OrgStore, env *core.Environment) (string, error) {
	if env.Status == core.EnvDeleted {
		return "", nil
	}
	caps, err := capSet(ctx, os, env.ProjectID)
	if err != nil || !caps[core.CapabilityQueues] && !caps[core.CapabilityAlarms] {
		return "", err
	}
	b, err := m.envSecret(ctx, os, env.ID, store.SecretSigning)
	return string(b), err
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

// SnapshotPreview gives a new preview production's queue definitions and alarm target (never
// messages); a preview that has definitions keeps them.
func (m *Manager) SnapshotPreview(ctx context.Context, orgID string, preview *core.Environment) error {
	os := m.Store.Org(orgID)
	prod, err := prodEnv(ctx, os, preview.ProjectID)
	if err != nil {
		return err
	}
	n, err := os.CopyQueues(ctx, prod.ID, preview.ID, m.now())
	if err == nil && n > 0 {
		m.envChanged(orgID, preview.ID)
	}
	return err
}

// Drop deletes a closed preview's queue definitions, secrets, messages and alarms. (The
// Valkey reconcile also removes every key of a closed environment with its user.)
func (m *Manager) Drop(ctx context.Context, orgID, envID string) error {
	os := m.Store.Org(orgID)
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return err
	}
	if pv, err := os.ProjectValkey(ctx, env.ProjectID); err == nil && pv.Status == store.ValkeyReady {
		if t, err := m.target(ctx, os, pv); err == nil {
			if err := queues.DeleteEnvData(ctx, adminExec{m, t}, envID); err != nil {
				m.log().Warn("delete a closed preview's queue data", "environment", envID, "err", err)
			}
		}
	}
	return os.DeleteEnvQueues(ctx, envID)
}

func (m *Manager) envChanged(orgID, envID string) {
	if m.Push != nil {
		m.Push.EnvChanged(orgID, envID)
	}
}

// hasCap reports whether name is in caps (the sorted list the store returns).
func hasCap(caps []string, name string) bool { return slices.Contains(caps, name) }

// isPlatformName reports names the API never shows as queues.
func isPlatformName(name string) bool { return strings.HasPrefix(name, "_") }
