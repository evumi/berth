package memstore

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func copyObjectStorage(v *store.ProjectObjectStorage) *store.ProjectObjectStorage {
	n := *v
	n.Data = append([]byte(nil), v.Data...)
	return &n
}

func (o *orgStore) ObjectStorage(_ context.Context, project string) (*store.ProjectObjectStorage, error) {
	defer o.lock()()
	v := o.s.objectStorage[project]
	if v == nil || v.OrgID != o.org {
		return nil, core.ErrNotFound
	}
	return copyObjectStorage(v), nil
}

func (o *orgStore) PutObjectStorage(_ context.Context, v *store.ProjectObjectStorage) error {
	defer o.lock()()
	p := o.s.projects[v.ProjectID]
	if p == nil || p.OrgID != o.org || p.Deleting {
		return core.ErrNotFound
	}
	if !json.Valid(v.Data) || len(v.Data) > 4<<20 {
		return core.ErrInvalid
	}
	if o.s.objectStorage == nil {
		o.s.objectStorage = map[string]*store.ProjectObjectStorage{}
	}
	v.OrgID = o.org
	if v.UpdatedAt.IsZero() {
		v.UpdatedAt = time.Now().UTC()
	}
	o.s.objectStorage[v.ProjectID] = copyObjectStorage(v)
	return nil
}

func (o *orgStore) DeleteObjectStorage(_ context.Context, project string) error {
	defer o.lock()()
	v := o.s.objectStorage[project]
	if v == nil || v.OrgID != o.org {
		return core.ErrNotFound
	}
	delete(o.s.objectStorage, project)
	return nil
}

func (y *system) ObjectStorages(_ context.Context) ([]store.ProjectObjectStorage, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []store.ProjectObjectStorage{}
	for _, v := range s.objectStorage {
		out = append(out, *copyObjectStorage(v))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OrgID+out[i].ProjectID < out[j].OrgID+out[j].ProjectID })
	return out, nil
}
