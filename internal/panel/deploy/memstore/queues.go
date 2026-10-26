package memstore

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Queue definitions and environment platform secrets (store.QueueStore), created on first use.

type queueTables struct {
	queues  map[string]*store.Queue     // env|name
	secrets map[string]*store.EnvSecret // env|purpose
}

func (o *orgStore) qt() *queueTables {
	if o.s.qs == nil {
		o.s.qs = &queueTables{queues: map[string]*store.Queue{}, secrets: map[string]*store.EnvSecret{}}
	}
	return o.s.qs
}

func (o *orgStore) qEnv(id string) (*core.Environment, error) {
	if e, ok := o.s.envs[id]; ok && e.OrgID == o.org {
		return e, nil
	}
	return nil, notFound("environment", id)
}

func (o *orgStore) list(match func(*store.Queue) bool) []store.Queue {
	out := []store.Queue{}
	for _, q := range o.qt().queues {
		if q.OrgID == o.org && match(q) {
			out = append(out, *q)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].EnvironmentID != out[b].EnvironmentID {
			return out[a].EnvironmentID < out[b].EnvironmentID
		}
		return out[a].Name < out[b].Name
	})
	return out
}

func (o *orgStore) Queues(ctx context.Context, envID string) ([]store.Queue, error) {
	defer o.lock()()
	if _, err := o.qEnv(envID); err != nil {
		return nil, err
	}
	return o.list(func(q *store.Queue) bool { return q.EnvironmentID == envID }), nil
}

func (o *orgStore) ProjectQueues(ctx context.Context, projectID string) ([]store.Queue, error) {
	defer o.lock()()
	if _, err := o.capProject(projectID); err != nil {
		return nil, err
	}
	return o.list(func(q *store.Queue) bool { return q.ProjectID == projectID }), nil
}

func (o *orgStore) Queue(ctx context.Context, envID, name string) (*store.Queue, error) {
	defer o.lock()()
	if q, ok := o.qt().queues[envID+"|"+name]; ok && q.OrgID == o.org {
		c := *q
		return &c, nil
	}
	return nil, notFound("queue", name)
}

func (o *orgStore) consumerOK(projectID, id string) error {
	if id == "" {
		return nil
	}
	if sv, ok := o.s.services[id]; ok && sv.OrgID == o.org && sv.ProjectID == projectID && sv.Platform == "" {
		return nil
	}
	return notFound("service", id)
}

func (o *orgStore) CreateQueue(ctx context.Context, q *store.Queue, max int) error {
	defer o.lock()()
	env, err := o.qEnv(q.EnvironmentID)
	if err != nil {
		return err
	}
	if err := o.consumerOK(env.ProjectID, q.ConsumerServiceID); err != nil {
		return err
	}
	k := env.ID + "|" + q.Name
	if _, ok := o.qt().queues[k]; ok {
		return fmt.Errorf("queue %s: %w", q.Name, core.ErrConflict)
	}
	n := 0
	for _, x := range o.qt().queues {
		if x.EnvironmentID == env.ID && x.Name[0] != '_' {
			n++
		}
	}
	if max > 0 && n >= max && q.Name[0] != '_' {
		return fmt.Errorf("queues: %w", core.ErrQuotaExceeded)
	}
	if q.CreatedAt.IsZero() {
		q.CreatedAt = time.Now().UTC()
	}
	q.OrgID, q.ProjectID, q.UpdatedAt = o.org, env.ProjectID, q.CreatedAt
	c := *q
	o.qt().queues[k] = &c
	return nil
}

func (o *orgStore) UpdateQueue(ctx context.Context, q *store.Queue) error {
	defer o.lock()()
	cur, ok := o.qt().queues[q.EnvironmentID+"|"+q.Name]
	if !ok || cur.OrgID != o.org {
		return notFound("queue", q.Name)
	}
	if err := o.consumerOK(cur.ProjectID, q.ConsumerServiceID); err != nil {
		return err
	}
	c := *q
	c.OrgID, c.ProjectID, c.CreatedAt, c.CreatedBy, c.UpdatedAt = o.org, cur.ProjectID, cur.CreatedAt, cur.CreatedBy, time.Now().UTC()
	o.qt().queues[q.EnvironmentID+"|"+q.Name] = &c
	*q = c
	return nil
}

func (o *orgStore) DeleteQueue(ctx context.Context, envID, name string) error {
	defer o.lock()()
	k := envID + "|" + name
	if q, ok := o.qt().queues[k]; !ok || q.OrgID != o.org {
		return notFound("queue", name)
	}
	delete(o.qt().queues, k)
	return nil
}

func (o *orgStore) CopyQueues(ctx context.Context, from, to string, at time.Time) (int, error) {
	defer o.lock()()
	f, err := o.qEnv(from)
	if err != nil {
		return 0, err
	}
	t, err := o.qEnv(to)
	if err != nil {
		return 0, err
	}
	if f.ProjectID != t.ProjectID {
		return 0, fmt.Errorf("copy queues: %w", core.ErrInvalid)
	}
	for _, q := range o.qt().queues {
		if q.EnvironmentID == to {
			return 0, nil
		}
	}
	n := 0
	for _, q := range o.list(func(q *store.Queue) bool { return q.EnvironmentID == from }) {
		q.EnvironmentID, q.CreatedAt, q.UpdatedAt = to, at, at
		c := q
		o.qt().queues[to+"|"+q.Name] = &c
		n++
	}
	return n, nil
}

func (o *orgStore) DeleteEnvQueues(ctx context.Context, envID string) error {
	defer o.lock()()
	if _, err := o.qEnv(envID); err != nil {
		return err
	}
	for k, q := range o.qt().queues {
		if q.EnvironmentID == envID {
			delete(o.qt().queues, k)
		}
	}
	for k, s := range o.qt().secrets {
		if s.EnvironmentID == envID {
			delete(o.qt().secrets, k)
		}
	}
	return nil
}

func (o *orgStore) EnvSecret(ctx context.Context, envID, purpose string) (*store.EnvSecret, error) {
	defer o.lock()()
	if s, ok := o.qt().secrets[envID+"|"+purpose]; ok && s.OrgID == o.org {
		c := *s
		return &c, nil
	}
	return nil, notFound("environment secret", purpose)
}

func (o *orgStore) CreateEnvSecret(ctx context.Context, s *store.EnvSecret) (*store.EnvSecret, error) {
	defer o.lock()()
	env, err := o.qEnv(s.EnvironmentID)
	if err != nil {
		return nil, err
	}
	k := env.ID + "|" + s.Purpose
	if cur, ok := o.qt().secrets[k]; ok {
		c := *cur
		return &c, nil
	}
	c := *s
	c.OrgID, c.ProjectID = o.org, env.ProjectID
	o.qt().secrets[k] = &c
	out := c
	return &out, nil
}
