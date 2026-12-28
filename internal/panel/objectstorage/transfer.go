package objectstorage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/evumi/berth/internal/core"
	"github.com/minio/minio-go/v7"
)

type activeUpload struct {
	org       string
	project   string
	envID     string
	bucket    string
	key       string
	serviceID string
	gen       uint64
}

// Browser transfers share the replica transfer budget and use bounded SDK buffers.
const MaxUploadSize int64 = 256 << 20

func missingObject(err error) bool {
	code := minio.ToErrorResponse(err).Code
	return errors.Is(err, core.ErrNotFound) || code == "NoSuchKey" || code == "NoSuchObject"
}

func (m *Manager) Upload(ctx context.Context, org, project, env, id string, object Object, body io.Reader, overwrite bool) error {
	if !validKey(object.Key) || strings.ContainsAny(object.ContentType, "\r\n") || len(object.ContentType) > 256 {
		return invalid("key", "Invalid object key or content type.")
	}
	if object.Size < 0 || object.Size > MaxUploadSize {
		return &Error{http.StatusRequestEntityTooLarge, "too_large", "Files must be at most 256 MiB.", ""}
	}
	release, err := m.clientSlot(ctx, org)
	if err != nil {
		return err
	}
	defer release()
	c, b, done, err := m.uploadTarget(ctx, org, project, env, id, object.Key, overwrite)
	if err != nil {
		return err
	}
	defer done()
	// Independent S3 clients still control their own concurrent writes; a preflight check is not a
	// conditional S3 PUT.
	if !overwrite {
		_, err = c.Stat(ctx, b.Name, object.Key)
		if err == nil {
			return &Error{http.StatusConflict, "conflict", "An object with this name already exists.", "key"}
		}
		if !missingObject(err) {
			return upstreamError(err)
		}
	}
	return upstreamError(c.Write(ctx, b.Name, object, body))
}

// uploadTarget resolves the bucket and its storage under the project lock and claims the object's
// name until done is called. The lock is not kept for the body: container starts, failover and
// every storage page of the project wait for it. If the storage is switched meanwhile, the copy of
// what the old one accepted last waits for the upload (uploading).
func (m *Manager) uploadTarget(ctx context.Context, org, project, env, id, key string, overwrite bool) (c Client, b *Bucket, done func(), err error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, nil, nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	if err = enabled(d); err != nil {
		return nil, nil, nil, err
	}
	if b, err = bucket(d, e.ID, id); err != nil {
		return nil, nil, nil, err
	}
	if c, err = m.primary(ctx, os, d); err != nil {
		return nil, nil, nil, err
	}
	done, ok := m.startUpload(org, project, e.ID, b.Name, key, d.ServiceID, overwrite)
	if !ok {
		return nil, nil, nil, &Error{http.StatusConflict, "conflict", "An object with this name is being uploaded.", "key"}
	}
	return c, b, done, nil
}

// startUpload records an in-flight panel upload until done is called. When overwrite is false, a
// second upload of the same object name is rejected while the first is still being sent; when
// overwrite is true, concurrent uploads are allowed and tracked independently by unique ID so
// completing one never drops another's tracking entry.
func (m *Manager) startUpload(org, project, envID, bucketName, key, serviceID string, overwrite bool) (done func(), ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !overwrite {
		for _, u := range m.uploads {
			if u.org == org && u.project == project && u.bucket == bucketName && u.key == key {
				return nil, false
			}
		}
	}
	if m.uploads == nil {
		m.uploads = map[uint64]activeUpload{}
	}
	m.uploadSeq++
	id := m.uploadSeq
	gen := m.switchGen[org+"/"+project]
	m.uploads[id] = activeUpload{
		org:       org,
		project:   project,
		envID:     envID,
		bucket:    bucketName,
		key:       key,
		serviceID: serviceID,
		gen:       gen,
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.uploads, id)
			m.mu.Unlock()
		})
	}, true
}

// uploading reports whether an upload targeting the archived storage (or started before the latest
// switch) is still in flight. Matching by target service ID and monotonic switch generation makes
// archive catch-up and expiry immune to NTP clock steps.
func (m *Manager) uploading(org, project string, a *archiveRecord) bool {
	if a == nil {
		return false
	}
	svcs := a.Setup.services()
	m.mu.Lock()
	defer m.mu.Unlock()
	curGen := m.switchGen[org+"/"+project]
	for _, u := range m.uploads {
		if u.org != org || u.project != project {
			continue
		}
		if (u.serviceID != "" && slices.Contains(svcs, u.serviceID)) || u.gen < curGen {
			return true
		}
	}
	return false
}

func (m *Manager) hasProjectUpload(org, project string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.uploads {
		if u.org == org && u.project == project {
			return true
		}
	}
	return false
}

// clientSlot is transferSlot for a body that moves at a browser's pace: one organization's slow
// clients never hold every slot.
func (m *Manager) clientSlot(ctx context.Context, org string) (func(), error) {
	m.mu.Lock()
	own := m.orgTransfers[org]
	if own == nil {
		if m.orgTransfers == nil {
			m.orgTransfers = map[string]chan struct{}{}
		}
		own = make(chan struct{}, maxTransfers-1)
		m.orgTransfers[org] = own
	}
	m.mu.Unlock()
	select {
	case own <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release, err := m.transferSlot(ctx)
	if err != nil {
		<-own
		return nil, err
	}
	return func() { release(); <-own }, nil
}

type transferBody struct {
	io.ReadCloser
	release func()
	once    sync.Once
	err     error
}

func (b *transferBody) Close() error {
	b.once.Do(func() { defer b.release(); b.err = b.ReadCloser.Close() })
	return b.err
}

func (m *Manager) OpenObject(ctx context.Context, org, project, env, id, key string) (Object, io.ReadCloser, error) {
	if !validKey(key) {
		return Object{}, nil, invalid("key", "Invalid object key.")
	}
	release, err := m.clientSlot(ctx, org)
	if err != nil {
		return Object{}, nil, err
	}
	keep := false
	defer func() {
		if !keep {
			release()
		}
	}()
	unlock := m.rlock(org, project)
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		unlock()
		return Object{}, nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		unlock()
		return Object{}, nil, err
	}
	if err = enabled(d); err != nil {
		unlock()
		return Object{}, nil, err
	}
	b, err := bucket(d, e.ID, id)
	if err != nil {
		unlock()
		return Object{}, nil, err
	}
	bucketName := b.Name
	c, err := m.primary(ctx, os, d)
	unlock()
	if err != nil {
		return Object{}, nil, err
	}
	object, err := c.Stat(ctx, bucketName, key)
	if missingObject(err) {
		return Object{}, nil, core.ErrNotFound
	}
	if err != nil {
		return Object{}, nil, upstreamError(err)
	}
	body, err := c.Read(ctx, bucketName, key)
	if err != nil {
		return Object{}, nil, upstreamError(err)
	}
	keep = true
	return object, &transferBody{ReadCloser: body, release: release}, nil
}
