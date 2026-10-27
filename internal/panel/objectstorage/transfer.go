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
	release, err := m.transferSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	// Serialize panel writes with bucket changes and the duplicate check. Independent S3 clients
	// still control their own concurrent writes; a preflight check is not a conditional S3 PUT.
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return err
	}
	if err = enabled(d); err != nil {
		return err
	}
	b, err := bucket(d, e.ID, id)
	if err != nil {
		return err
	}
	c, err := m.primary(ctx, os, d)
	if err != nil {
		return err
	}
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
	release, err := m.transferSlot(ctx)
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
