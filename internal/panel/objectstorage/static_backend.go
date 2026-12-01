package objectstorage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// staticClient returns a primary VaultS3 client for the given org/project after checking
// that object storage is enabled and the named bucket exists in that project.
func (m *Manager) staticClient(ctx context.Context, orgID, projectID, bucketName string) (Client, error) {
	os := m.Store.Org(orgID)
	p, err := os.Project(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if p.Deleting {
		return nil, unavailable()
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if err := enabled(d); err != nil {
		return nil, err
	}
	found := false
	for _, b := range d.Buckets {
		if b.Name == bucketName && !b.Retired {
			found = true
			break
		}
	}
	if !found {
		return nil, invalid("bucket", "Bucket not found in the selected object storage project.")
	}
	return m.primary(ctx, os, d)
}

// PrepareStaticBucket prepares a project's VaultS3 capability and bucket for static bundle
// storage, handling all three capability states:
//   - none / disabled: when autoEnable is true, enables managed VaultS3 and creates the bucket if already ready
//   - provisioning: accepts the desired bucket name and reports status "provisioning" (created at deploy time)
//   - ready / degraded: binds an existing bucket or creates a new one when autoEnable is true
func (m *Manager) PrepareStaticBucket(ctx context.Context, orgID, projectID, bucketName string, autoEnable bool, by string) (*core.StaticStoragePrepareResult, error) {
	if !validBucket(bucketName) {
		return nil, invalid("bucket", "Use a valid S3 bucket name: 3–63 lowercase letters, digits, dots or hyphens.")
	}
	v, err := m.Get(ctx, orgID, projectID, "")
	if err != nil {
		return nil, err
	}
	res := &core.StaticStoragePrepareResult{
		Status:  v.Status,
		Enabled: v.Enabled,
		Bucket:  bucketName,
		Error:   v.Error,
	}

	if !v.Enabled || v.Status == "none" || v.Status == "disabled" {
		if !autoEnable {
			return nil, invalid("backend", "Project object storage is not enabled. Enable storage or set auto_enable_storage.")
		}
		// Empty Mode preserves attached mode when re-enabling disabled storage and defaults to managed on first enable.
		v, err = m.Enable(ctx, orgID, projectID, "", EnableInput{}, by)
		if err != nil {
			return nil, err
		}
		res.AutoEnabled = true
		res.Enabled = v.Enabled
		res.Status = v.Status
		res.Error = v.Error
	}

	if v.Status == "failed" || v.Status == "error" {
		msg := "Project object storage failed to provision."
		if strings.TrimSpace(v.Error) != "" {
			msg = fmt.Sprintf("Project object storage failed to provision: %s", v.Error)
		}
		return res, &Error{Status: http.StatusConflict, Code: "storage_error", Message: msg, Field: "bucket"}
	}

	for _, b := range v.Buckets {
		if b.Name == bucketName && !b.Retired {
			res.BucketBound = true
			return res, nil
		}
	}

	// If storage is still provisioning, attempt eager creation only if the primary already answers;
	// otherwise accept the binding now and EnsureStaticBucket will finish creation at deploy time.
	if v.Status == "provisioning" {
		if _, err := m.CreateBucket(ctx, orgID, projectID, "", BucketInput{Name: bucketName}, by); err == nil {
			res.BucketBound = true
			res.BucketCreated = true
			res.Status = "ready"
			return res, nil
		}
		return res, nil
	}

	// Storage is ready (or degraded): create the bucket if allowed.
	if !autoEnable {
		return nil, invalid("bucket", "Bucket does not exist in this project's object storage.")
	}
	if _, err := m.CreateBucket(ctx, orgID, projectID, "", BucketInput{Name: bucketName}, by); err != nil {
		return nil, err
	}
	res.BucketBound = true
	res.BucketCreated = true
	return res, nil
}

// EnsureStaticBucket waits (within ctx) for a project's VaultS3 capability to become ready and
// ensures bucketName exists before writing a static site bundle.
func (m *Manager) EnsureStaticBucket(ctx context.Context, orgID, projectID, bucketName, by string) error {
	if !validBucket(bucketName) {
		return invalid("bucket", "Use a valid S3 bucket name.")
	}
	deadline := time.Now().Add(2 * time.Minute)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	for {
		v, err := m.Get(ctx, orgID, projectID, "")
		if err != nil {
			return err
		}
		if !v.Enabled || v.Status == "none" || v.Status == "disabled" {
			return &Error{Status: http.StatusConflict, Code: "storage_disabled", Message: "Project object storage is not enabled. Enable storage before deploying static sites.", Field: "bucket"}
		}
		if v.Status == "failed" || v.Status == "error" {
			msg := "Project object storage failed to provision."
			if strings.TrimSpace(v.Error) != "" {
				msg = fmt.Sprintf("Project object storage failed to provision: %s", v.Error)
			}
			return &Error{Status: http.StatusConflict, Code: "storage_error", Message: msg, Field: "bucket"}
		}
		exists := false
		for _, b := range v.Buckets {
			if b.Name == bucketName && !b.Retired {
				exists = true
				break
			}
		}
		if exists {
			if _, err := m.staticClient(ctx, orgID, projectID, bucketName); err == nil {
				return nil
			}
		} else {
			if _, err := m.CreateBucket(ctx, orgID, projectID, "", BucketInput{Name: bucketName}, by); err == nil {
				return nil
			} else if v.Status == "ready" {
				// Already marked ready and CreateBucket returned a validation/permanent error.
				var oe *Error
				if errors.As(err, &oe) && oe.Status == http.StatusUnprocessableEntity {
					return err
				}
			}
		}
		if time.Now().After(deadline) {
			return &Error{Status: http.StatusServiceUnavailable, Code: "storage_provisioning", Message: "Project object storage is still provisioning. Retry once VaultS3 is ready.", Field: "bucket"}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
}

// VerifyStaticBucket checks that the VaultS3 project and bucket exist and are reachable.
func (m *Manager) VerifyStaticBucket(ctx context.Context, orgID, projectID, bucketName string) error {
	c, err := m.staticClient(ctx, orgID, projectID, bucketName)
	if err != nil {
		return err
	}
	buckets, err := c.Buckets(ctx)
	if err != nil {
		return upstreamError(err)
	}
	for _, name := range buckets {
		if name == bucketName {
			return nil
		}
	}
	return invalid("bucket", "Bucket does not exist in VaultS3.")
}

// PutStaticObject writes a .site bundle to a managed VaultS3 bucket.
func (m *Manager) PutStaticObject(ctx context.Context, orgID, projectID, bucketName, key string, r io.Reader, size int64) error {
	c, err := m.staticClient(ctx, orgID, projectID, bucketName)
	if err != nil {
		return err
	}
	if err := c.Write(ctx, bucketName, Object{
		Key:         key,
		Size:        size,
		ContentType: "application/vnd.berth.site+zip",
	}, r); err != nil {
		return upstreamError(err)
	}
	return nil
}

// OpenStaticObject streams a stored .site bundle from a managed VaultS3 bucket.
func (m *Manager) OpenStaticObject(ctx context.Context, orgID, projectID, bucketName, key string) (io.ReadCloser, error) {
	c, err := m.staticClient(ctx, orgID, projectID, bucketName)
	if err != nil {
		return nil, err
	}
	rc, err := c.Read(ctx, bucketName, key)
	if err != nil {
		return nil, upstreamError(err)
	}
	return rc, nil
}

// DeleteStaticObject removes a .site bundle from a managed VaultS3 bucket (idempotent if missing).
func (m *Manager) DeleteStaticObject(ctx context.Context, orgID, projectID, bucketName, key string) error {
	c, err := m.staticClient(ctx, orgID, projectID, bucketName)
	if err != nil {
		return err
	}
	if err := c.Delete(ctx, bucketName, key); err != nil {
		if minio.ToErrorResponse(err).Code == "NoSuchKey" {
			return nil
		}
		return upstreamError(err)
	}
	return nil
}

// checkStaticNotBound refuses disabling project VaultS3 while any active static site service,
// org static storage override, platform static storage default, or stored static bundle points
// to this project.
func (m *Manager) checkStaticNotBound(ctx context.Context, os store.OrgStore, orgID, projectID string) error {
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return err
	}
	for _, s := range svcs {
		if s.Kind == core.ServiceKindStatic && s.Static != nil && s.Static.StorageBackend == core.StaticStorageInternalS3 {
			return conflict(fmt.Sprintf("Cannot disable object storage while static site %q is bound to it. Change its static storage backend first.", s.Name))
		}
	}
	if err := m.CheckProjectNotBoundToStaticStorage(ctx, orgID, projectID); err != nil {
		return err
	}
	if bundles, err := os.StaticBundles(ctx, "", ""); err == nil {
		prefix := orgID + "/" + projectID + "/"
		for _, b := range bundles {
			if b.Backend == core.StaticStorageInternalS3 && strings.HasPrefix(b.StorageKey, prefix) {
				return conflict("Cannot disable object storage while static site bundles are still stored in this project.")
			}
		}
	}
	return nil
}

// CheckProjectNotBoundToStaticStorage blocks deleting a project or disabling its VaultS3 when
// org-level or platform-level internal_s3 static storage points to projectID.
func (m *Manager) CheckProjectNotBoundToStaticStorage(ctx context.Context, orgID, projectID string) error {
	os := m.Store.Org(orgID)
	if oc, err := os.OrgStaticStorage(ctx); err == nil && oc.Backend == core.StaticStorageInternalS3 && oc.ProjectID == projectID {
		return conflict("Cannot modify or delete project while this organization's static site storage is bound to it.")
	}
	if raw, err := m.Store.System().SystemSetting(ctx, "static_storage"); err == nil && len(raw) > 0 {
		var pc struct {
			Backend   core.StaticStorageBackend `json:"backend"`
			OrgID     string                    `json:"org_id"`
			ProjectID string                    `json:"project_id"`
		}
		if json.Unmarshal(raw, &pc) == nil && pc.Backend == core.StaticStorageInternalS3 && pc.OrgID == orgID && pc.ProjectID == projectID {
			return conflict("Cannot modify or delete project while platform static site storage is bound to it.")
		}
	}
	return nil
}

// isStaticBoundBucket reports whether bucketName in (orgID, projectID) holds or is targeted by
// static site internal_s3 bundles (so it must not be toggled publicly readable).
func (m *Manager) isStaticBoundBucket(ctx context.Context, os store.OrgStore, orgID, projectID, bucketName string) (bool, error) {
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return false, err
	}
	for _, s := range svcs {
		if s.Kind == core.ServiceKindStatic && s.Static != nil && s.Static.StorageBackend == core.StaticStorageInternalS3 {
			b := strings.TrimSpace(s.Static.StorageBucket)
			if b == "" {
				b = core.DefaultStaticBucket
			}
			if b == bucketName {
				return true, nil
			}
		}
	}
	if oc, err := os.OrgStaticStorage(ctx); err == nil && oc.Backend == core.StaticStorageInternalS3 && oc.ProjectID == projectID && oc.Bucket == bucketName {
		return true, nil
	}
	if raw, err := m.Store.System().SystemSetting(ctx, "static_storage"); err == nil && len(raw) > 0 {
		var pc struct {
			Backend   core.StaticStorageBackend `json:"backend"`
			OrgID     string                    `json:"org_id"`
			ProjectID string                    `json:"project_id"`
			Bucket    string                    `json:"bucket"`
		}
		if json.Unmarshal(raw, &pc) == nil && pc.Backend == core.StaticStorageInternalS3 && pc.OrgID == orgID && pc.ProjectID == projectID && pc.Bucket == bucketName {
			return true, nil
		}
	}
	if bundles, err := os.StaticBundles(ctx, "", ""); err == nil {
		prefix := orgID + "/" + projectID + "/" + bucketName + "/"
		for _, b := range bundles {
			if b.Backend == core.StaticStorageInternalS3 && strings.HasPrefix(b.StorageKey, prefix) {
				return true, nil
			}
		}
	}
	return false, nil
}
