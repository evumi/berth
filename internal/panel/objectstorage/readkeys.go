package objectstorage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"

	"github.com/minio/minio-go/v7"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Read standbys (docs/proposals/regional-platform-services.md WP4b). A standby the owner marks
// "read" serves GET and HEAD for the applications near it. Every binding holds a separate
// read-only key on it (and one on the primary, which the application's BERTH_S3_READ_* names),
// issued and revoked with the binding, and a standby serves only after the panel used the key it
// holds: a read must succeed and a write must be refused.

const readSuffix = "-ro"

func readUser(r *bindingRecord) string   { return r.User + readSuffix }
func readPolicy(r *bindingRecord) string { return r.Policy + readSuffix }

func (r *bindingRecord) readVerified(service string) bool { return slices.Contains(r.ReadOK, service) }

func (r *bindingRecord) setReadVerified(service string, ok bool) {
	has := r.readVerified(service)
	switch {
	case ok && !has:
		r.ReadOK = append(r.ReadOK, service)
	case !ok && has:
		r.ReadOK = slices.DeleteFunc(r.ReadOK, func(s string) bool { return s == service })
	}
}

// forget drops everything the binding holds for a standby that is gone.
func (r *bindingRecord) forget(service string) {
	delete(r.Members, service)
	delete(r.ReadMembers, service)
	r.setReadVerified(service, false)
	r.Former = slices.DeleteFunc(r.Former, func(s string) bool { return s == service })
}

// hasReadStandby reports whether a standby that the primary pushes to serves reads.
func hasReadStandby(d *document) bool {
	return slices.ContainsFunc(d.Standbys, func(s standbyRecord) bool { return s.Read && liveStandby(s) })
}

// readStatus is where a read standby stands: ready when it is ready and every active binding's
// read key on it was verified.
func readStatus(d *document, s standbyRecord) string {
	if !s.Read {
		return ""
	}
	if s.ReadError != "" {
		return "failed"
	}
	if s.Status != "ready" {
		return "pending"
	}
	for _, r := range d.Bindings {
		if r.Status == "active" && !r.readVerified(s.ServiceID) {
			return "pending"
		}
	}
	return "ready"
}

// revokeBinding takes a binding's keys off the primary: the application key and, when one was
// issued, the read-only key.
func (m *Manager) revokeBinding(ctx context.Context, org string, c Client, r *bindingRecord) error {
	cred, err := m.open(ctx, org, r.Secret)
	if err != nil {
		return err
	}
	if err = c.Revoke(ctx, r.User, r.Policy, cred.AccessKey); err != nil {
		return upstreamError(err)
	}
	if r.ReadKey != nil {
		rc, err := m.open(ctx, org, *r.ReadKey)
		if err != nil {
			return err
		}
		if err = c.Revoke(ctx, readUser(r), readPolicy(r), rc.AccessKey); err != nil {
			return upstreamError(err)
		}
	}
	return nil
}

// grantRead issues r's read-only key on the member c talks to (service).
func (m *Manager) grantRead(ctx context.Context, org string, d *document, r *bindingRecord, c Client, service string) (sealed, error) {
	b, err := bucket(d, r.EnvironmentID, r.Bucket)
	if err != nil {
		return sealed{}, err
	}
	cred, err := c.Grant(ctx, readUser(r), readPolicy(r), b.Name, "read")
	if err != nil {
		return sealed{}, upstreamError(err)
	}
	key, err := m.seal(ctx, org, d.SourceEnvironmentID+"/binding/"+r.ID+"/read/"+service, cred)
	if err != nil {
		_ = c.Revoke(context.WithoutCancel(ctx), readUser(r), readPolicy(r), cred.AccessKey)
		return sealed{}, err
	}
	return key, nil
}

// ensurePrimaryReadKeys gives every active binding its read-only key on the primary once a
// standby serves reads. A key stays until the binding goes: applications deployed with it keep
// working even if the owner later turns every read role off (the primary then serves the reads).
func (m *Manager) ensurePrimaryReadKeys(ctx context.Context, org string, d *document, primary Client) bool {
	if !hasReadStandby(d) {
		return false
	}
	changed := false
	for i := range d.Bindings {
		r := &d.Bindings[i]
		if r.Status != "active" || r.ReadKey != nil {
			continue
		}
		key, err := m.grantRead(ctx, org, d, r, primary, d.ServiceID)
		if err != nil {
			continue // retried by the next pass
		}
		r.ReadKey, changed = &key, true
	}
	return changed
}

// prepareReadKeys runs for a standby that is ready for keys: it issues the read-only keys of a
// read standby, takes them off a standby that no longer reads, and verifies the ones in place.
func (m *Manager) prepareReadKeys(ctx context.Context, os store.OrgStore, d *document, s *standbyRecord, c Client) {
	org := os.OrgID()
	failed := ""
	for i := range d.Bindings {
		r := &d.Bindings[i]
		if r.Status != "active" {
			continue
		}
		key, held := r.ReadMembers[s.ServiceID]
		switch {
		case !s.Read && held && !slices.Contains(r.Former, s.ServiceID):
			// A former primary keeps its keys while applications hold them (the gateway maps them).
			cred, err := m.open(ctx, org, key)
			if err == nil && c.Revoke(ctx, readUser(r), readPolicy(r), cred.AccessKey) == nil {
				delete(r.ReadMembers, s.ServiceID)
				r.setReadVerified(s.ServiceID, false)
			}
		case s.Read && !held:
			k, err := m.grantRead(ctx, org, d, r, c, s.ServiceID)
			if err != nil {
				failed = "A read key could not be issued on the standby."
				continue
			}
			if r.ReadMembers == nil {
				r.ReadMembers = map[string]sealed{}
			}
			r.ReadMembers[s.ServiceID] = k
			r.setReadVerified(s.ServiceID, false)
			held, key = true, k
			fallthrough
		case s.Read && held && !r.readVerified(s.ServiceID):
			if err := m.verifyReadKey(ctx, os, d, r, s.ServiceID, key); err != nil {
				failed = "A read key on the standby did not verify: it must read and must not write."
				continue
			}
			r.setReadVerified(s.ServiceID, true)
		}
	}
	if !s.Read {
		s.ReadError = ""
		return
	}
	s.ReadError = failed
}

// verifyPrimaryReadKeys checks the read-only keys on the primary the same way.
func (m *Manager) verifyPrimaryReadKeys(ctx context.Context, os store.OrgStore, d *document) {
	for i := range d.Bindings {
		r := &d.Bindings[i]
		if r.Status != "active" || r.ReadKey == nil || r.readVerified(d.ServiceID) {
			continue
		}
		if m.verifyReadKey(ctx, os, d, r, d.ServiceID, *r.ReadKey) == nil {
			r.setReadVerified(d.ServiceID, true)
		}
	}
}

// verifyReadKey uses the key on the member by reading back: listing the bucket must work, and a
// delete of a key that does not exist must be refused (it changes nothing if it is not).
func (m *Manager) verifyReadKey(ctx context.Context, os store.OrgStore, d *document, r *bindingRecord, service string, key sealed) error {
	cred, err := m.open(ctx, os.OrgID(), key)
	if err != nil {
		return err
	}
	b, err := bucket(d, r.EnvironmentID, r.Bucket)
	if err != nil {
		return err
	}
	c, err := m.localClientAs(ctx, os, service, d.SourceEnvironmentID, cred)
	if err != nil {
		return err
	}
	if _, err = c.List(ctx, b.Name, "", "", 1, false); err != nil {
		return err
	}
	if err = c.Delete(ctx, b.Name, ".berth-read-check-"+ids.Random(12)); err == nil || !denied(err) {
		return errors.New("the read key was not refused a write")
	}
	return nil
}

// denied reports whether the member refused the credential's rights (not a transport error).
func denied(err error) bool {
	if errors.Is(err, errDenied) {
		return true
	}
	r := minio.ToErrorResponse(err)
	return r.Code == "AccessDenied" || r.StatusCode == 403
}

var errDenied = errors.New("access denied")

// EnvStorageKeys is what the agent's gateway needs to sign for the member it forwards to
// (config.StorageKeySource): for every active binding of the environment the keys a member
// accepts now and the ones an application may still hold, and the read port when an application
// has read variables. A binding with a single key is left out: there is nothing to translate.
func (m *Manager) EnvStorageKeys(ctx context.Context, orgID, projectID, envID string) (bindings []*agentpb.EnvStorageBinding, readPort int32, err error) {
	os := m.Store.Org(orgID)
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, 0, err
	}
	if env.ProjectID != projectID {
		return nil, 0, core.ErrNotFound
	}
	d, err := load(ctx, os, projectID)
	if err != nil {
		return nil, 0, err
	}
	if !d.Enabled {
		return nil, 0, nil
	}
	for _, r := range d.Bindings {
		if r.EnvironmentID != envID || r.Status != "active" {
			continue
		}
		b, err := m.bindingKeys(ctx, orgID, d, &r)
		if err != nil {
			return nil, 0, err
		}
		if r.ReadKey != nil {
			readPort = core.S3ReadGatewayPort
		}
		access := map[string]bool{}
		for _, k := range b.Keys {
			access[k.AccessKey] = true
		}
		if len(access) > 1 {
			bindings = append(bindings, b)
		}
	}
	return bindings, readPort, nil
}

// bindingKeys lists the keys of one binding, application keys first. A cluster's key is valid
// on every member (service_id empty); a single source's is its primary's.
func (m *Manager) bindingKeys(ctx context.Context, org string, d *document, r *bindingRecord) (*agentpb.EnvStorageBinding, error) {
	out := &agentpb.EnvStorageBinding{Id: r.ID}
	add := func(s sealed, service string, readOnly bool) error {
		c, err := m.open(ctx, org, s)
		if err != nil {
			return err
		}
		out.Keys = append(out.Keys, &agentpb.EnvStorageKey{AccessKey: c.AccessKey, SecretKey: c.SecretKey, ServiceId: service, ReadOnly: readOnly})
		return nil
	}
	primary := d.ServiceID
	if d.Cluster != nil {
		primary = ""
	}
	if err := add(r.Secret, primary, false); err != nil {
		return nil, err
	}
	for _, svc := range r.Former {
		if k, ok := r.Members[svc]; ok {
			if err := add(k, svc, false); err != nil {
				return nil, err
			}
		}
	}
	if r.ReadKey != nil && r.readVerified(d.ServiceID) {
		if err := add(*r.ReadKey, primary, true); err != nil {
			return nil, err
		}
	}
	for _, svc := range sortedKeys(r.ReadMembers) {
		// A standby serves with a verified key; a former primary's key is only recognized.
		if !r.readVerified(svc) && !slices.Contains(r.Former, svc) {
			continue
		}
		if err := add(r.ReadMembers[svc], svc, true); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// readMemberIDs are the read standbys the gateways may send reads of the environment to: ready
// ones whose read keys for every active binding of the environment were verified.
func (d *document) readMemberIDs(envID string) []string {
	var out []string
	for _, s := range d.Standbys {
		if !s.Read || s.Status != "ready" || s.ReadError != "" {
			continue
		}
		ok := true
		for _, r := range d.Bindings {
			if r.EnvironmentID == envID && r.Status == "active" && !r.readVerified(s.ServiceID) {
				ok = false
			}
		}
		if ok {
			out = append(out, s.ServiceID)
		}
	}
	return out
}

// gatewayFingerprint changes whenever what the agents' gateways are told changes: which standbys
// serve reads, and the keys of the active bindings. Reconcile pushes the environments when it
// does. Ciphertext stands for the secrets; none of it leaves the panel.
func (d *document) gatewayFingerprint() string {
	h := sha256.New()
	w := func(parts ...string) {
		for _, p := range parts {
			h.Write([]byte(p))
			h.Write([]byte{0})
		}
	}
	for _, s := range d.Standbys {
		w("s", s.ServiceID, s.Status, s.ReadError)
		if s.Read {
			w("read")
		}
	}
	for _, r := range d.Bindings {
		if r.Status != "active" {
			continue
		}
		w("b", r.ID, string(r.Secret.Cipher))
		if r.ReadKey != nil {
			w("rk", string(r.ReadKey.Cipher))
		}
		w(append([]string{"ok"}, r.ReadOK...)...)
		w(append([]string{"former"}, r.Former...)...)
		for _, k := range sortedKeys(r.Members) {
			w("m", k, string(r.Members[k].Cipher))
		}
		for _, k := range sortedKeys(r.ReadMembers) {
			w("rm", k, string(r.ReadMembers[k].Cipher))
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}
