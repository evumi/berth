package objectstorage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/evumi/berth/internal/core"
	"github.com/minio/minio-go/v7"
)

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
	c, b, err := m.uploadTarget(ctx, org, project, env, id)
	if err != nil {
		return err
	}
	done, ok := m.startUpload(org, project, b.Name, object.Key)
	if !ok {
		return &Error{http.StatusConflict, "conflict", "An object with this name is being uploaded.", "key"}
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

// uploadTarget resolves the bucket and its storage under the project lock. The lock is not kept
// for the body: container starts, failover and every storage page of the project wait for it. A
// switch of the storage during an upload is handled like one during an application's own write.
func (m *Manager) uploadTarget(ctx context.Context, org, project, env, id string) (Client, *Bucket, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, nil, err
	}
	if err = enabled(d); err != nil {
		return nil, nil, err
	}
	b, err := bucket(d, e.ID, id)
	if err != nil {
		return nil, nil, err
	}
	c, err := m.primary(ctx, os, d)
	return c, b, err
}

// startUpload claims an object name until done is called: of two panel uploads of one name, the
// second must not find it free while the first is still being sent.
func (m *Manager) startUpload(org, project, bucketName, key string) (done func(), ok bool) {
	name := strings.Join([]string{org, project, bucketName, key}, "\x00")
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uploads[name] {
		return nil, false
	}
	if m.uploads == nil {
		m.uploads = map[string]bool{}
	}
	m.uploads[name] = true
	return func() {
		m.mu.Lock()
		delete(m.uploads, name)
		m.mu.Unlock()
	}, true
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
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return Object{}, nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return Object{}, nil, err
	}
	if err = enabled(d); err != nil {
		return Object{}, nil, err
	}
	b, err := bucket(d, e.ID, id)
	if err != nil {
		return Object{}, nil, err
	}
	c, err := m.primary(ctx, os, d)
	if err != nil {
		return Object{}, nil, err
	}
	object, err := c.Stat(ctx, b.Name, key)
	if missingObject(err) {
		return Object{}, nil, core.ErrNotFound
	}
	if err != nil {
		return Object{}, nil, upstreamError(err)
	}
	body, err := c.Read(ctx, b.Name, key)
	if err != nil {
		return Object{}, nil, upstreamError(err)
	}
	keep = true
	return object, &transferBody{ReadCloser: body, release: release}, nil
}
