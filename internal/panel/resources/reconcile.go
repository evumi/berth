// Package resources applies repository resource declarations before a new build starts.
// It deliberately never deletes resources or edits existing definitions.
package resources

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/objectstorage"
	"github.com/evumi/berth/internal/panel/store"
)

type Capabilities interface {
	Set(context.Context, string, string, string, bool, string, string) (*capabilities.View, *capabilities.Change, error)
	CreateQueue(context.Context, string, string, string, capabilities.QueueInput, string) (*capabilities.QueueView, error)
	EnvKV(context.Context, string, string, string) (*agentpb.EnvKV, error)
	EnvQueues(context.Context, string, string, string) (*agentpb.EnvQueues, error)
}
type Storage interface {
	Get(context.Context, string, string, string) (*objectstorage.View, error)
	Enable(context.Context, string, string, string, objectstorage.EnableInput, string) (*objectstorage.View, error)
	CreateBucket(context.Context, string, string, string, objectstorage.BucketInput, string) (*objectstorage.Bucket, error)
	Bind(context.Context, string, string, string, objectstorage.BindingInput, string) (*objectstorage.Binding, error)
}
type Manager struct {
	Store        store.Store
	Capabilities Capabilities
	Storage      Storage
	// Timeout bounds provisioning and all readiness waits together. Default: five minutes.
	Timeout      time.Duration
	PollInterval time.Duration
}

// BucketName avoids collisions across production and every preview, including manual previews.
// Keep a stable 64-bit environment suffix and remain inside S3's 63-byte limit.
func BucketName(name, env string) string {
	hash := sha256.Sum256([]byte(env + "\x00" + name))
	if len(name) > 46 {
		name = name[:46]
	}
	return strings.TrimRight(name, ".-") + fmt.Sprintf("-%x", hash[:8])
}

// Reconcile takes only the deployment's org, service and environment. No production fallback
// is used for definitions or bindings (the managers own shared project infrastructure).
func (m *Manager) Reconcile(ctx context.Context, dep *core.Deployment, svc *core.Service, env *core.Environment, cfg *berthjson.Config, warn func(string)) error {
	if !cfg.HasResources() {
		return nil
	}
	if dep == nil || dep.ServiceID != svc.ID || dep.EnvironmentID != env.ID {
		return problem("reconcile resources: deployment scope does not match")
	}
	org, by := dep.OrgID, dep.CreatedBy
	timeout := m.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	os := m.Store.Org(org)
	actualEnv, err := os.Environment(ctx, env.ID)
	if err != nil || actualEnv.ProjectID != svc.ProjectID || actualEnv.Status.RemovesData() {
		return fmt.Errorf("resource declarations: deployment environment is unavailable")
	}
	actualSvc, err := os.Service(ctx, svc.ID)
	if err != nil || actualSvc.ProjectID != svc.ProjectID || actualSvc.Platform != "" {
		return fmt.Errorf("resource declarations: deployment service is unavailable")
	}
	resourceEnv, err := capabilityscope.Resolve(ctx, os, svc.ProjectID, env.ID)
	if err != nil {
		return err
	}
	env = resourceEnv
	record := func(kind, id string) error {
		if err := audit.Record(ctx, os, by, "resource.ensure", audit.Target(kind, id), map[string]any{"source": "berth.json", "deployment_id": dep.ID, "service_id": svc.ID, "environment_id": env.ID, "project_id": svc.ProjectID}); err != nil {
			return problem("record resource audit entry")
		}
		return nil
	}
	wanted := slices.Clone(cfg.Capabilities)
	if len(cfg.Queues) > 0 && !slices.Contains(wanted, "queues") {
		wanted = append(wanted, "queues")
	}
	if len(cfg.Buckets) > 0 && !slices.Contains(wanted, "storage") {
		wanted = append(wanted, "storage")
	}
	enabled, err := os.ProjectCapabilities(ctx, svc.ProjectID)
	if err != nil {
		return problem("read project capabilities")
	}
	for _, name := range wanted {
		if name == "storage" {
			continue
		}
		if m.Capabilities == nil {
			return problem("enable capabilities: capability manager is unavailable")
		}
		retry := false
		if core.ValkeyBacked(name) {
			pv, err := os.ProjectValkey(ctx, svc.ProjectID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return problem("read Valkey state")
			}
			retry = errors.Is(err, core.ErrNotFound) || pv.Status == store.ValkeyFailed
		}
		if !slices.Contains(enabled, name) || retry {
			if err := record("capability", name); err != nil {
				return err
			}
			if _, _, err := m.Capabilities.Set(ctx, org, svc.ProjectID, name, true, "", by); err != nil {
				return problem("enable " + name + "; check the project's capability settings and platform deployment")
			}
		}
	}
	// Ensure credentials and a usable backend, rather than treating a recorded capability
	// switch or a queue definition as readiness. Errors from backends can contain secrets.
	if slices.Contains(wanted, "kv") || slices.Contains(wanted, "queues") || slices.Contains(wanted, "alarms") {
		err = m.wait(ctx, func() (bool, error) {
			pv, e := os.ProjectValkey(ctx, svc.ProjectID)
			if e != nil {
				return false, nil
			}
			if pv.Status == store.ValkeyFailed || pv.Status == store.ValkeyDeleting {
				return false, problem("Valkey is failed or deleting; repair the project's Valkey deployment and retry")
			}
			if pv.Status != store.ValkeyReady {
				return false, nil
			}
			if slices.Contains(wanted, "kv") {
				kv, e := m.Capabilities.EnvKV(ctx, org, svc.ProjectID, env.ID)
				if e != nil || kv == nil || kv.Backend == "" || kv.User == "" || kv.Password == "" {
					return false, nil
				}
			}
			if slices.Contains(wanted, "queues") || slices.Contains(wanted, "alarms") {
				eq, e := m.Capabilities.EnvQueues(ctx, org, svc.ProjectID, env.ID)
				if e != nil || eq == nil || eq.Backend == "" || eq.User == "" || eq.Password == "" || len(eq.MessageKey) == 0 || eq.SigningSecret == "" {
					return false, nil
				}
			}
			return true, nil
		})
		if err != nil {
			return waitProblem(ctx, err, "Valkey and environment credentials")
		}
	}
	for _, q := range cfg.Queues {
		if q.ConsumerServiceID == "self" {
			q.ConsumerServiceID = svc.ID
		}
		existing, e := os.Queue(ctx, env.ID, q.Name)
		if e == nil {
			if err := m.bindQueue(ctx, org, env.ID, q.Name, svc.ID); err != nil {
				return err
			}
			if !queueMatches(existing, q) && warn != nil {
				warn(fmt.Sprintf("Queue %s already exists with different settings; keeping the existing definition.", q.Name))
			}
			continue
		}
		if !errors.Is(e, core.ErrNotFound) {
			return problem("read queue " + q.Name)
		}
		bindings := []string{svc.ID}
		in := capabilities.QueueInput{BindingServiceIDs: &bindings, Name: q.Name, Mode: &q.Mode, ConsumerServiceID: &q.ConsumerServiceID, Path: &q.Path, MaxBatchSize: &q.MaxBatchSize, MaxBatchTimeout: &q.MaxBatchTimeout, Concurrency: &q.Concurrency, MaxAttempts: &q.MaxAttempts, TimeoutSeconds: &q.TimeoutSeconds, RetentionSeconds: &q.RetentionSeconds}
		if err := record("queue", q.Name); err != nil {
			return err
		}
		if _, e = m.Capabilities.CreateQueue(ctx, org, svc.ProjectID, env.ID, in, by); e != nil {
			// Another service deployment may have created the same declaration concurrently.
			existing, e = os.Queue(ctx, env.ID, q.Name)
			if e != nil {
				return problem("create queue " + q.Name + "; check queue limits and the consumer service")
			}
			if err := m.bindQueue(ctx, org, env.ID, q.Name, svc.ID); err != nil {
				return err
			}
			if !queueMatches(existing, q) && warn != nil {
				warn(fmt.Sprintf("Queue %s was created concurrently with different settings; keeping it.", q.Name))
			}
		}
	}
	if slices.Contains(wanted, "storage") {
		if m.Storage == nil {
			return problem("enable storage: storage manager is unavailable")
		}
		v, e := m.Storage.Get(ctx, org, svc.ProjectID, env.ID)
		if e != nil {
			return problem("read storage; check the project's storage settings")
		}
		if !v.Enabled || v.Status == "failed" {
			mode := "managed"
			if v.Mode != "" {
				mode = v.Mode
			}
			if err := record("capability", "storage"); err != nil {
				return err
			}
			v, e = m.Storage.Enable(ctx, org, svc.ProjectID, env.ID, objectstorage.EnableInput{Mode: mode, OwnerServiceID: svc.ID}, by)
			if e != nil {
				return problem("enable storage; check the project's storage settings and platform deployment")
			}
		}
		err = m.wait(ctx, func() (bool, error) {
			var e error
			v, e = m.Storage.Get(ctx, org, svc.ProjectID, env.ID)
			if e != nil {
				return false, nil
			}
			if v.Status == "failed" {
				return false, problem("storage failed; repair the project's storage deployment and retry")
			}
			return v.Enabled && v.Status == "ready", nil
		})
		if err != nil {
			return waitProblem(ctx, err, "object storage")
		}
		for _, b := range cfg.Buckets {
			name := BucketName(b.Name, env.ID)
			var bucket *objectstorage.Bucket
			for i := range v.Buckets {
				if v.Buckets[i].Name == name && v.Buckets[i].EnvironmentID == env.ID && !v.Buckets[i].Retired {
					bucket = &v.Buckets[i]
					break
				}
			}
			if bucket == nil {
				if err := record("bucket", name); err != nil {
					return err
				}
				bucket, e = m.Storage.CreateBucket(ctx, org, svc.ProjectID, env.ID, objectstorage.BucketInput{Name: name, OwnerServiceID: svc.ID}, by)
				if e != nil || bucket == nil {
					bucket = nil
					latest, readErr := m.Storage.Get(ctx, org, svc.ProjectID, env.ID)
					if readErr == nil && latest != nil {
						v = latest
						for i := range v.Buckets {
							candidate := &v.Buckets[i]
							if candidate.Name == name && candidate.EnvironmentID == env.ID && !candidate.Retired {
								bucket = candidate
								break
							}
						}
					}
					if bucket == nil {
						return problem("create bucket " + b.Name + "; check storage readiness and bucket limits")
					}
				}
			}
			if bucket.ID == "" || bucket.Name != name || bucket.EnvironmentID != env.ID || bucket.Retired {
				return problem("verify created bucket; check storage settings")
			}
			bound := false
			for _, binding := range v.Bindings {
				if binding.ServiceID != svc.ID {
					continue
				}
				if binding.Bucket != bucket.ID || binding.EnvironmentID != env.ID || binding.Permission != b.Permission || binding.Status != "active" {
					if warn != nil {
						warn("Existing storage binding differs; keeping the existing binding.")
					}
					return problem("required bucket binding differs from the existing binding; review the service's storage binding and retry")
				}
				bound = true
			}
			if !bound {
				if err := record("storage_binding", svc.ID); err != nil {
					return err
				}
				binding, e := m.Storage.Bind(ctx, org, svc.ProjectID, env.ID, objectstorage.BindingInput{ServiceID: svc.ID, Bucket: bucket.ID, Permission: b.Permission}, by)
				if e != nil || binding == nil {
					binding = nil
					latest, readErr := m.Storage.Get(ctx, org, svc.ProjectID, env.ID)
					if readErr == nil && latest != nil {
						for i := range latest.Bindings {
							candidate := &latest.Bindings[i]
							if candidate.ServiceID == svc.ID && candidate.EnvironmentID == env.ID && candidate.Bucket == bucket.ID && candidate.Permission == b.Permission && candidate.Status == "active" {
								binding = candidate
								break
							}
						}
					}
				}
				if binding == nil || binding.Status != "active" || binding.Bucket != bucket.ID || binding.ServiceID != svc.ID || binding.EnvironmentID != env.ID || binding.Permission != b.Permission {
					return problem("bind bucket " + b.Name + "; check the service's storage binding and retry")
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return waitProblem(ctx, err, "required resources")
	}
	return nil
}

func problem(action string) error { return fmt.Errorf("resource declarations: could not %s", action) }
func waitProblem(ctx context.Context, err error, what string) error {
	if ctx.Err() != nil {
		return fmt.Errorf("resource declarations: waiting for %s: %w; check the platform deployment and retry", what, ctx.Err())
	}
	return err
}
func (m *Manager) wait(ctx context.Context, check func() (bool, error)) error {
	interval := m.PollInterval
	if interval <= 0 {
		interval = time.Second
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready, err := check()
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
func queueMatches(q *store.Queue, w berthjson.Queue) bool {
	got := berthjson.Queue{Name: q.Name, Mode: q.Mode, ConsumerServiceID: q.ConsumerServiceID, Path: q.Path, MaxBatchSize: q.MaxBatchSize, MaxBatchTimeout: q.MaxBatchTimeout, Concurrency: q.Concurrency, MaxAttempts: q.MaxAttempts, TimeoutSeconds: q.TimeoutSeconds, RetentionSeconds: q.RetentionSeconds}
	return got == w
}

func (m *Manager) bindQueue(ctx context.Context, org, env, name, service string) error {
	changed := false
	err := m.Store.Tx(ctx, func(tx store.Store) error {
		os := tx.Org(org)
		q, err := os.Queue(ctx, env, name)
		if err != nil {
			return err
		}
		if slices.Contains(q.BindingServiceIDs, service) {
			return nil
		}
		q.BindingServiceIDs = append(q.BindingServiceIDs, service)
		changed = true
		return os.UpdateQueue(ctx, q)
	})
	if err == nil && changed {
		if notifier, ok := m.Capabilities.(interface{ ResourceBindingsChanged(string, string) }); ok {
			notifier.ResourceBindingsChanged(org, env)
		}
	}
	return err
}
