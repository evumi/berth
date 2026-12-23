package objectstorage

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// The archive is the storage a switch retired (migration.go): the old source and its standbys
// after a migration, the cluster after a rollback. It is kept read-only for archiveTTL: its
// binding keys are revoked and nothing is routed to it, so only the panel touches it. Within that
// time the owner can switch back to it (RollbackArchive) or delete it early (DeleteArchive); after
// it, reconcile deletes it.

// Catch-up states: after the switch, the objects the old storage accepted between the final diff
// and the revocation of its keys, or the end of the panel's own uploads, are copied to the new one.
const (
	catchUpPending = "pending"
	catchUpDone    = "done"
)

// revokeRef is one key to revoke on the archived storage, kept until it is revoked: the keys of
// the bindings that were switched, on the source or on a standby.
type revokeRef struct {
	// Via are the services whose administrator login can revoke it (any member of a cluster).
	Via    []string `json:"via"`
	Admin  sealed   `json:"admin"`
	User   string   `json:"user"`
	Policy string   `json:"policy"`
	Key    sealed   `json:"key"`
}

// redeployRef is a bound application that restarts onto its new key.
type redeployRef struct {
	ServiceID     string `json:"service_id"`
	EnvironmentID string `json:"environment_id"`
}

type archiveRecord struct {
	Setup     storageSetup  `json:"setup"`
	Since     time.Time     `json:"since"`
	ExpiresAt time.Time     `json:"expires_at"`
	Revoke    []revokeRef   `json:"revoke,omitempty"`
	Redeploy  []redeployRef `json:"redeploy,omitempty"`
	CatchUp   string        `json:"catch_up"`
	Error     string        `json:"error,omitempty"`
	// Rollback is a switch back to the archive in progress.
	Rollback *transferRecord `json:"rollback,omitempty"`
	By       string          `json:"by,omitempty"`
}

// ArchiveView is View.archive.
type ArchiveView struct {
	// Kind is what the archive holds: single (a source with standbys) or cluster.
	Kind string `json:"kind"`
	// Status: finishing (keys are being revoked, applications restarted, the last objects copied),
	// ready, or rolling_back.
	Status    string        `json:"status"`
	Since     time.Time     `json:"since"`
	ExpiresAt time.Time     `json:"expires_at"`
	Nodes     []string      `json:"nodes"`
	Members   int           `json:"members"`
	Standbys  int           `json:"standbys"`
	Rollback  *TransferView `json:"rollback,omitempty"`
	Error     string        `json:"error,omitempty"`
}

func (m *Manager) archiveView(ctx context.Context, os store.OrgStore, d *document) *ArchiveView {
	a := d.Archive
	v := &ArchiveView{Kind: a.Setup.kind(), Since: a.Since, ExpiresAt: a.ExpiresAt, Standbys: len(a.Setup.Standbys), Nodes: []string{}, Error: a.Error}
	if a.Setup.Cluster != nil {
		v.Members = len(a.Setup.Cluster.Members)
	}
	switch {
	case a.Rollback != nil:
		v.Status = "rolling_back"
		v.Rollback = transferView(d, a.Rollback)
	case a.CatchUp != catchUpDone || len(a.Revoke) > 0 || len(a.Redeploy) > 0:
		v.Status = "finishing"
	default:
		v.Status = "ready"
	}
	names := map[string]string{}
	if nodes, err := m.Store.System().ListNodes(ctx); err == nil {
		for _, n := range nodes {
			names[n.ID] = n.Name
		}
	}
	seen := map[string]bool{}
	for _, id := range a.Setup.services() {
		node, _ := os.VolumeNode(ctx, id, d.SourceEnvironmentID)
		name := names[node]
		if name == "" {
			name = node
		}
		if name != "" && !seen[name] {
			seen[name] = true
			v.Nodes = append(v.Nodes, name)
		}
	}
	sort.Strings(v.Nodes)
	return v
}

func confirmError() error {
	return &Error{http.StatusUnprocessableEntity, "confirm_required", "Type the project name to confirm.", "confirm"}
}

// RollbackArchive switches the storage back to the archive: the objects written to the current
// storage since the switch are copied back (the same diff passes, in reverse), then the document,
// domains and binding keys move back and the current storage becomes the archive. confirm must be
// the project's name. On a rollback that failed it retries.
func (m *Manager) RollbackArchive(ctx context.Context, org, project, confirm, by string) (*View, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, "")
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	a := d.Archive
	if a == nil {
		return nil, core.ErrNotFound
	}
	if confirm != p.Name {
		return nil, confirmError()
	}
	if a.Rollback != nil {
		if !a.Rollback.Failed {
			return nil, conflict("A rollback is already running.")
		}
		a.Rollback.Failed, a.Rollback.Error, a.Rollback.Attempts = false, "", 0
	} else {
		if err = enabled(d); err != nil {
			return nil, err
		}
		if a.CatchUp != catchUpDone || len(a.Revoke) > 0 || len(a.Redeploy) > 0 {
			return nil, &Error{http.StatusConflict, "still_finishing", "The switch is still finishing: keys are being revoked and applications restarted. Try again in a minute.", ""}
		}
		if d.Cluster != nil && d.Cluster.Op != nil {
			return nil, busy()
		}
		if _, err = m.verifiedPrimary(ctx, os, a.Setup.document(d)); err != nil {
			return nil, &Error{http.StatusConflict, "not_ready", "The previous storage does not answer. Wait until it is ready before rolling back.", ""}
		}
		a.Rollback = &transferRecord{ID: ids.Random(12), Step: stepCopying, Pass: 1, By: by, StartedAt: m.now()}
	}
	if err = m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	return m.view(ctx, os, p, e, d)
}

// DeleteArchive deletes the archive's services and volumes before its time is up. confirm must be
// the project's name. A rollback in progress is stopped.
func (m *Manager) DeleteArchive(ctx context.Context, org, project, confirm, by string) (*View, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, "")
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if d.Archive == nil {
		return nil, core.ErrNotFound
	}
	if confirm != p.Name {
		return nil, confirmError()
	}
	m.stopTransfer(org, project)
	if err = m.dropArchive(ctx, org, d); err != nil {
		return nil, err
	}
	if err = m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	_ = audit.Record(ctx, os, by, "storage.archive.deleted", audit.Target("project", project), nil)
	return m.view(ctx, os, p, e, d)
}

// dropArchive deletes every service of the archive and forgets it. A service that is already gone
// is not an error; any other failure keeps the archive for another try.
func (m *Manager) dropArchive(ctx context.Context, org string, d *document) error {
	if m.Teardown == nil {
		return unavailable()
	}
	for _, id := range d.Archive.Setup.services() {
		if _, err := m.Teardown.DeleteService(ctx, org, id); err != nil && !errors.Is(err, core.ErrNotFound) {
			return &Error{http.StatusBadGateway, "teardown", "A service of the previous storage could not be deleted yet. Try again.", ""}
		}
	}
	d.Archive = nil
	return nil
}

// expireArchive deletes an archive whose time is up. A rollback in progress holds it until it
// has ended, so the copy never loses its target. It reports whether the document changed.
func (m *Manager) expireArchive(ctx context.Context, org, project string, os store.OrgStore, d *document) bool {
	a := d.Archive
	if a == nil || !m.now().After(a.ExpiresAt) || a.Rollback != nil && !a.Rollback.Failed || m.uploading(org, project, a) {
		return false
	}
	m.stopTransfer(org, project)
	if m.dropArchive(ctx, org, d) != nil {
		return false
	}
	_ = audit.Record(ctx, os, "", "storage.archive.expired", audit.Target("project", project), nil)
	return true
}

// reconcileArchive finishes a switch (revokes the old keys, restarts the bound applications,
// copies the last objects) and advances a rollback. It returns the transfer job to run after the
// lock is released. Called with the project lock held.
func (m *Manager) reconcileArchive(ctx context.Context, org, project string, os store.OrgStore, d *document) []func() {
	a := d.Archive
	if a == nil {
		return nil
	}
	m.drainArchive(ctx, org, os, d)
	var job func()
	switch {
	case a.Rollback != nil:
		if rb := a.Rollback; !rb.Failed {
			job = m.transferJob(ctx, org, project, kindRollback, rb.ID, rb.Pass, rb.Step)
		}
	case a.CatchUp == catchUpPending && len(a.Revoke) == 0 && !m.uploading(org, project, a):
		job = m.transferJob(ctx, org, project, kindCatchUp, catchUpID(a), 1, "catchup")
	}
	if job == nil {
		return nil
	}
	return []func(){job}
}

func catchUpID(a *archiveRecord) string { return strconv.FormatInt(a.Since.UnixNano(), 10) }

// finishCatchUp records the catch-up copy.
func (m *Manager) finishCatchUp(ctx context.Context, os store.OrgStore, project string, d *document, id string, err error) {
	a := d.Archive
	if a == nil || a.CatchUp != catchUpPending || catchUpID(a) != id {
		return
	}
	if err != nil {
		a.Error = "Objects written during the switch could not be copied yet. It is tried again."
	} else {
		a.CatchUp, a.Error = catchUpDone, ""
	}
	_ = m.save(ctx, os, project, d)
}

// drainArchive does what a switch leaves to do on the archive: restart the bound applications
// onto their new keys and revoke the old ones. A step that cannot be done now stays listed for
// the next pass. It reports whether the document changed.
func (m *Manager) drainArchive(ctx context.Context, org string, os store.OrgStore, d *document) (changed bool) {
	a := d.Archive
	if a == nil {
		return false
	}
	var apps []redeployRef
	for _, x := range a.Redeploy {
		if err := m.queueRestart(ctx, os, x.ServiceID, x.EnvironmentID); err != nil {
			apps = append(apps, x)
			continue
		}
		changed = true
	}
	a.Redeploy = apps
	var refs []revokeRef
	for _, ref := range a.Revoke {
		if m.runRevoke(ctx, org, os, d, ref) {
			changed = true
			continue
		}
		refs = append(refs, ref)
	}
	a.Revoke = refs
	return changed
}

// runRevoke revokes one key on the first service that can, and reports whether it is done: also
// when every service is gone, which takes the key with it.
func (m *Manager) runRevoke(ctx context.Context, org string, os store.OrgStore, d *document, ref revokeRef) bool {
	cred, err := m.open(ctx, org, ref.Key)
	if err != nil {
		return false
	}
	gone := 0
	for _, via := range ref.Via {
		c, err := m.localClient(ctx, os, via, d.SourceEnvironmentID, ref.Admin)
		if errors.Is(err, core.ErrNotFound) {
			gone++
			continue
		}
		if err != nil {
			continue
		}
		if c.Revoke(ctx, ref.User, ref.Policy, cred.AccessKey) == nil {
			return true
		}
	}
	return gone == len(ref.Via)
}
