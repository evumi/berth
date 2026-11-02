package memstore

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

func (o *orgStore) CreateScriptWebhook(ctx context.Context, v *core.ScriptWebhook) error {
	s, err := o.Service(ctx, v.ServiceID)
	if err != nil {
		return err
	}
	e, err := o.Environment(ctx, v.EnvironmentID)
	if err != nil {
		return err
	}
	if s.ProjectID != v.ProjectID || e.ProjectID != v.ProjectID {
		return core.ErrNotFound
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if o.s.scriptWebhooks == nil {
		o.s.scriptWebhooks = map[string]core.ScriptWebhook{}
	}
	if _, ok := o.s.scriptWebhooks[v.ID]; ok {
		return core.ErrConflict
	}
	c := *v
	c.SecretCipher = append([]byte(nil), v.SecretCipher...)
	c.SecretNonce = append([]byte(nil), v.SecretNonce...)
	o.s.scriptWebhooks[v.ID] = c
	return nil
}
func (o *orgStore) ScriptWebhook(ctx context.Context, id string) (*core.ScriptWebhook, error) {
	o.s.mu.Lock()
	v, ok := o.s.scriptWebhooks[id]
	o.s.mu.Unlock()
	if !ok {
		return nil, core.ErrNotFound
	}
	if _, err := o.Project(ctx, v.ProjectID); err != nil {
		return nil, err
	}
	v.SecretCipher = append([]byte(nil), v.SecretCipher...)
	v.SecretNonce = append([]byte(nil), v.SecretNonce...)
	return &v, nil
}
func (o *orgStore) ScriptWebhooks(ctx context.Context, project string) ([]core.ScriptWebhook, error) {
	if err := o.scriptScope(ctx, project); err != nil {
		return nil, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	out := []core.ScriptWebhook{}
	for _, v := range o.s.scriptWebhooks {
		if v.ProjectID == project {
			v.SecretCipher, v.SecretNonce = nil, nil
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}
func (o *orgStore) DeleteScriptWebhook(ctx context.Context, id string) error {
	if _, err := o.ScriptWebhook(ctx, id); err != nil {
		return err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	delete(o.s.scriptWebhooks, id)
	prefix := o.org + ":" + id + ":"
	for key := range o.s.scriptDeliveries {
		if strings.HasPrefix(key, prefix) {
			delete(o.s.scriptDeliveries, key)
		}
	}
	return nil
}

type scriptDelivery struct {
	Done bool
	At   time.Time
}

func (o *orgStore) ClaimScriptDelivery(ctx context.Context, id, digest string, now time.Time) (bool, error) {
	if _, err := o.ScriptWebhook(ctx, id); err != nil {
		return false, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if o.s.scriptDeliveries == nil {
		o.s.scriptDeliveries = map[string]scriptDelivery{}
	}
	key := o.org + ":" + id + ":" + digest
	if done, ok := o.s.scriptDeliveries[key]; ok {
		if !done.Done {
			if now.Sub(done.At) <= 2*time.Minute {
				return false, core.ErrConflict
			}
			o.s.scriptDeliveries[key] = scriptDelivery{At: now}
			return true, nil
		}
		return false, nil
	}
	o.s.scriptDeliveries[key] = scriptDelivery{At: now}
	return true, nil
}
func (o *orgStore) FinishScriptDelivery(ctx context.Context, id, digest string, claimedAt time.Time, ok bool) error {
	if _, err := o.ScriptWebhook(ctx, id); err != nil {
		return err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	key := o.org + ":" + id + ":" + digest
	v, exists := o.s.scriptDeliveries[key]
	if !exists || !v.At.Equal(claimedAt) {
		return nil
	}
	if ok {
		v.Done = true
		o.s.scriptDeliveries[key] = v
	} else if !v.Done {
		delete(o.s.scriptDeliveries, key)
	}
	return nil
}
