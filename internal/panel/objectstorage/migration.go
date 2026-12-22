package objectstorage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Migrating a project's single-node storage into a cluster without losing data
// (docs/proposals/multi-node-object-storage.md §2.7, path 1). The old source keeps serving while
// the panel builds the cluster beside it, copies buckets, their settings and objects into it, and
// repeats diff passes until one finds little left. The cutover is one transaction: the storage
// document, the domain rows and the binding keys move to the cluster, and the old storage becomes
// an archive (archive.go). Nothing before the cutover changes what the old storage serves.
//
// The same switch runs backwards for a rollback (archive.go): the archive is a storageSetup, the
// serving storage is another, and a switch swaps the two.

const (
	opMigrate = "migrate"

	// Steps of a migration or a rollback. A migration starts in forming; a rollback in copying.
	stepForming = "forming" // the new members start and join
	stepCopying = "copying" // pass 1: everything
	stepDiffing = "diffing" // passes 2..n: what changed since the last pass
	stepFinal   = "final"   // the diff right before the switch

	// kindMigrate, kindRollback and kindCatchUp name the three copies a transfer job runs.
	kindMigrate  = "migrate"
	kindRollback = "rollback"
	kindCatchUp  = "catchup"

	// A pass that copied at most this much left little behind: the next one is the final pass.
	convergedObjects = 25
	convergedBytes   = 64 << 20
	// maxPasses: writes that keep outrunning the copy stop the migration instead of looping.
	maxPasses = 30
	// maxPassAttempts: failed passes in a row before the migration waits for the owner.
	maxPassAttempts = 3
	transferTimeout = 12 * time.Hour
	// archiveTTL is how long the storage a switch retired is kept for a rollback.
	archiveTTL = 7 * 24 * time.Hour
)

// progressEvery is how often a running pass writes its counters to the document.
var progressEvery = 3 * time.Second

// storageSetup is what serves a project's objects: one source with standbys, or a cluster. A switch
// swaps the document's serving setup with another one.
type storageSetup struct {
	ServiceID string          `json:"service_id"`
	Admin     sealed          `json:"admin"`
	Standbys  []standbyRecord `json:"standbys,omitempty"`
	Cluster   *clusterRecord  `json:"cluster,omitempty"`
}

func (d *document) setup() storageSetup {
	return storageSetup{ServiceID: d.ServiceID, Admin: d.Admin, Standbys: d.Standbys, Cluster: d.Cluster}
}

// document is a view of the setup as a storage document of its own, so the code that talks to a
// source or a cluster works on it unchanged. The buckets and the environment are the project's.
// Its Cluster is the setup's pointer: what observe records there is kept.
func (s storageSetup) document(d *document) *document {
	return &document{Version: 3, Enabled: true, Mode: "managed", Status: "ready", ServiceID: s.ServiceID, Admin: s.Admin, Standbys: s.Standbys, Cluster: s.Cluster,
		SourceEnvironmentID: d.SourceEnvironmentID, Buckets: d.Buckets}
}

func (s storageSetup) kind() string {
	if s.Cluster != nil {
		return "cluster"
	}
	return "single"
}

// services lists every service of the setup.
func (s storageSetup) services() []string {
	var out []string
	if s.Cluster != nil {
		for _, m := range s.Cluster.Members {
			out = append(out, m.ServiceID)
		}
	} else if s.ServiceID != "" {
		out = append(out, s.ServiceID)
	}
	for _, sb := range s.Standbys {
		out = append(out, sb.ServiceID)
	}
	return out
}

// accessServices are the services that accept the binding keys of the setup, to revoke them on.
func (s storageSetup) accessServices() []string {
	if s.Cluster == nil {
		return []string{s.ServiceID}
	}
	out := []string{s.ServiceID}
	for _, m := range s.Cluster.Members {
		if m.ServiceID != s.ServiceID {
			out = append(out, m.ServiceID)
		}
	}
	return out
}

// sideDocs are the setups that exist beside the serving one: the cluster a migration builds and the
// archive. They run containers whose environment PrepareRun builds from their own keys.
func (d *document) sideDocs() []*document {
	var out []*document
	if d.Migration != nil {
		out = append(out, d.Migration.Target.document(d))
	}
	if d.Archive != nil {
		out = append(out, d.Archive.Setup.document(d))
	}
	return out
}

// ownsService reports whether the document's setup runs the service.
func ownsService(d *document, id string) bool {
	if id == "" {
		return false
	}
	if id == d.ServiceID || standbyIndex(d, id) >= 0 {
		return true
	}
	return d.Cluster != nil && d.Cluster.member(id) != nil
}

// transferRecord is a copy in progress between two setups: a migration into a cluster, or a
// rollback to the archive.
type transferRecord struct {
	ID   string `json:"id"`
	Step string `json:"step"`
	Pass int    `json:"pass"`
	// Objects and Bytes count what every finished pass copied; Pass* what the running one has so
	// far, Scanned* what it listed, Last* what the previous pass copied.
	Objects      int64 `json:"objects"`
	Bytes        int64 `json:"bytes"`
	PassObjects  int64 `json:"pass_objects"`
	PassBytes    int64 `json:"pass_bytes"`
	Scanned      int64 `json:"scanned"`
	ScannedBytes int64 `json:"scanned_bytes"`
	LastObjects  int64 `json:"last_objects"`
	LastBytes    int64 `json:"last_bytes"`
	// Keys are the binding keys issued on the target ahead of the switch, by binding ID.
	Keys     map[string]sealed `json:"keys,omitempty"`
	Attempts int               `json:"attempts,omitempty"`
	// Failed: the transfer waits for the owner to retry or cancel it; the serving storage was not touched.
	Failed    bool      `json:"failed,omitempty"`
	Error     string    `json:"error,omitempty"`
	By        string    `json:"by,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// migrationRecord is the migration part of the storage document: the cluster built beside the
// serving single-node storage (Target.Cluster, its members, admin key and head).
type migrationRecord struct {
	transferRecord
	Target storageSetup `json:"target"`
}

// transferOf returns the transfer of a kind, nil when there is none.
func (d *document) transferOf(kind string) *transferRecord {
	switch kind {
	case kindMigrate:
		if d.Migration != nil {
			return &d.Migration.transferRecord
		}
	case kindRollback:
		if d.Archive != nil {
			return d.Archive.Rollback
		}
	}
	return nil
}

// TransferView is the progress of a migration or a rollback.
type TransferView struct {
	Step string `json:"step"` // forming | copying | diffing | final
	// Pass is the current pass over the objects; pass 1 copies everything.
	Pass int `json:"pass"`
	// ObjectsCopied and BytesCopied total every pass; the Pass* and Scanned fields describe the
	// running one, Last* the one before it.
	ObjectsCopied     int64     `json:"objects_copied"`
	BytesCopied       int64     `json:"bytes_copied"`
	PassObjectsCopied int64     `json:"pass_objects_copied"`
	PassBytesCopied   int64     `json:"pass_bytes_copied"`
	ObjectsScanned    int64     `json:"objects_scanned"`
	BytesScanned      int64     `json:"bytes_scanned"`
	LastPassObjects   int64     `json:"last_pass_objects"`
	LastPassBytes     int64     `json:"last_pass_bytes"`
	Apps              int       `json:"apps"` // bound applications that restart at the switch
	Failed            bool      `json:"failed"`
	Error             string    `json:"error,omitempty"`
	StartedAt         time.Time `json:"started_at"`
}

func transferView(d *document, tr *transferRecord) *TransferView {
	apps := 0
	seen := map[[2]string]bool{}
	for _, b := range d.Bindings {
		if b.Status == "active" && !seen[[2]string{b.ServiceID, b.EnvironmentID}] {
			seen[[2]string{b.ServiceID, b.EnvironmentID}] = true
			apps++
		}
	}
	return &TransferView{Step: tr.Step, Pass: tr.Pass, ObjectsCopied: tr.Objects, BytesCopied: tr.Bytes, PassObjectsCopied: tr.PassObjects, PassBytesCopied: tr.PassBytes,
		ObjectsScanned: tr.Scanned, BytesScanned: tr.ScannedBytes, LastPassObjects: tr.LastObjects, LastPassBytes: tr.LastBytes, Apps: apps, Failed: tr.Failed, Error: tr.Error, StartedAt: tr.StartedAt}
}

// migrationView is View.cluster while a migration builds the cluster: its members, state and the
// progress of the copy.
func (m *Manager) migrationView(ctx context.Context, os store.OrgStore, project string, d *document) *ClusterView {
	mig := d.Migration
	v := m.clusterView(ctx, os, project, mig.Target.document(d))
	v.Operation = &ClusterOperation{Kind: opMigrate, Step: mig.Step, StartedAt: mig.StartedAt, Error: mig.Error}
	if mig.Error == "" && mig.Target.Cluster.Op != nil {
		v.Operation.Error = mig.Target.Cluster.Op.Error
	}
	v.Migration = transferView(d, &mig.transferRecord)
	for i := range v.Members {
		v.Members[i].Head = false // the domains stay on the old source until the switch
	}
	return v
}

func conflict(msg string) error { return &Error{http.StatusConflict, "conflict", msg, ""} }

// Migrate is POST .../storage/cluster/migrate: it builds a cluster of in.Nodes (3 or 5) beside the
// project's single-node storage, which keeps serving, and copies everything into it; reconcile
// advances the steps and switches over when a diff pass finds little left. On a migration that
// failed it retries instead (the input is then ignored).
func (m *Manager) Migrate(ctx context.Context, org, project string, in ClusterInput, by string) (*View, error) {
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
	if d.Migration != nil {
		return m.retryMigration(ctx, os, p, e, d)
	}
	if d.ServiceID == "" {
		return nil, conflict("This project has no storage to migrate. Create a cluster instead.")
	}
	if err = enabled(d); err != nil {
		return nil, err
	}
	switch {
	case d.Cluster != nil:
		return nil, conflict("This storage is already a cluster.")
	case d.Mode != "managed":
		return nil, conflict("Only storage that Berth manages can be migrated into a cluster.")
	case d.OwnerServiceID != "":
		return nil, conflict("This storage belongs to a service, so it cannot be migrated on its own.")
	case d.Archive != nil:
		return nil, conflict("The previous storage is still kept. Delete it, or roll back to it, before another migration.")
	}
	if m.Teardown == nil || m.Image == "" {
		return nil, unavailable()
	}
	seen := map[string]bool{}
	for _, n := range in.Nodes {
		if n == "" || seen[n] {
			return nil, invalid("nodes", "Choose distinct nodes.")
		}
		seen[n] = true
	}
	if !validClusterSize(len(in.Nodes)) {
		return nil, invalid("nodes", "A storage cluster has 3 or 5 members. For two nodes use a standby.")
	}
	replicas := in.Replicas
	if replicas == 0 {
		replicas = defaultReplicas(len(in.Nodes))
	}
	if err = validReplicas(replicas, len(in.Nodes)); err != nil {
		return nil, err
	}
	nodes, err := m.clusterNodes(ctx, in.Nodes, nil, in.AllowStretch)
	if err != nil {
		return nil, err
	}
	// The old storage must answer: a migration copies from it.
	if _, err = m.verifiedPrimary(ctx, os, d); err != nil {
		return nil, &Error{http.StatusConflict, "not_ready", "The current storage does not answer. Wait until it is ready before migrating.", ""}
	}
	organization, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	admin, err := m.seal(ctx, org, p.ID+"/migrate/admin", credential{"berth-" + ids.Random(20), ids.Random(48)})
	if err != nil {
		return nil, err
	}
	secret, err := m.seal(ctx, org, p.ID+"/migrate/cluster", credential{"cluster", ids.Random(48)})
	if err != nil {
		return nil, err
	}
	c := &clusterRecord{Replicas: replicas, Applied: replicas, Stretch: in.AllowStretch, Secret: secret}
	d.Migration = &migrationRecord{transferRecord: transferRecord{ID: ids.Random(12), Step: stepForming, Pass: 1, By: by, StartedAt: m.now()}, Target: storageSetup{Admin: admin, Cluster: c}}
	var created []string
	for i, n := range nodes {
		id, err := m.addMigrationMember(ctx, org, p.ID, d, organization.Slug, n, by, i == 0)
		if err != nil {
			m.discard(ctx, org, created)
			d.Migration = nil
			_ = m.save(ctx, os, p.ID, d)
			return nil, err
		}
		created = append(created, id)
	}
	c.Op = &clusterOp{Kind: opForm, Step: "starting", StartedAt: m.now()}
	// Every member of the new cluster starts with the whole peer list (clusterEnv).
	if c.AppliedPeers, err = m.peerAPIs(ctx, os, c); err != nil {
		m.discard(ctx, org, created)
		d.Migration = nil
		_ = m.save(ctx, os, p.ID, d)
		return nil, err
	}
	c.AppliedScript = scriptVersion
	if err = m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	return m.view(ctx, os, p, e, d)
}

// addMigrationMember is addMember for the cluster of a migration: the member is recorded in the
// migration, the document that is saved with the service is the project's.
func (m *Manager) addMigrationMember(ctx context.Context, org, project string, d *document, orgSlug string, node core.Node, by string, head bool) (string, error) {
	t := &d.Migration.Target
	c := t.Cluster
	s := m.serviceSpec(project, "S3 storage member", orgSlug)
	s.Public = head
	s.Command = ClusterMemberCommand()
	c.Members = append(c.Members, memberRecord{ServiceID: s.ID, NodeID: node.ID, Region: node.Region, RaftID: c.newRaftID(), Status: memberProvisioning})
	if head {
		t.ServiceID = s.ID
	}
	if err := m.createManaged(ctx, org, project, d.SourceEnvironmentID, node.ID, by, s, d); err != nil {
		c.Members = c.Members[:len(c.Members)-1]
		c.NextID--
		if head {
			t.ServiceID = ""
		}
		return "", err
	}
	return s.ID, nil
}

// retryMigration resumes a migration that stopped on a failure: members that did not start are
// deployed again, a copy that kept failing is tried again.
func (m *Manager) retryMigration(ctx context.Context, os store.OrgStore, p *core.Project, e *core.Environment, d *document) (*View, error) {
	mig := d.Migration
	if !mig.Failed {
		return nil, conflict("A migration of this storage is already running.")
	}
	mig.Failed, mig.Error, mig.Attempts = false, "", 0
	if c := mig.Target.Cluster; mig.Step == stepForming && c.Op != nil {
		c.Op.StartedAt = m.now()
		for i := range c.Members {
			mem := &c.Members[i]
			if mem.Status == memberFailed {
				mem.Status, mem.Error = memberProvisioning, ""
				_ = m.queueDeploy(ctx, os, mem.ServiceID, d.SourceEnvironmentID, "")
			}
		}
	}
	if err := m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	return m.view(ctx, os, p, e, d)
}

// CancelMigration stops a migration that has not switched over yet and deletes the members it
// created. The old storage was never touched.
func (m *Manager) CancelMigration(ctx context.Context, org, project, by string) (*View, error) {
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
	if d.Migration == nil {
		return nil, conflict("No migration of this storage is running.")
	}
	if m.Teardown == nil {
		return nil, unavailable()
	}
	m.stopTransfer(org, project)
	for _, id := range d.Migration.Target.services() {
		if _, err := m.Teardown.DeleteService(ctx, org, id); err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, &Error{http.StatusBadGateway, "teardown", "A new storage member could not be deleted yet. Try cancelling again.", ""}
		}
	}
	d.Migration = nil
	if err = m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	_ = audit.Record(ctx, os, by, "storage.migrate.cancelled", audit.Target("project", project), nil)
	return m.view(ctx, os, p, e, d)
}

// transferKey is the busy mark and cancel handle of the project's running transfer job. One runs
// at a time: a migration, a rollback and the catch-up after a switch exclude each other.
func transferKey(org, project string) string { return org + "/" + project + "/transfer" }

// stopTransfer cancels the project's running transfer job; its result is dropped.
func (m *Manager) stopTransfer(org, project string) {
	m.mu.Lock()
	cancel := m.cancels[transferKey(org, project)]
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Manager) transferBusy(org, project string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.syncing[transferKey(org, project)]
}

// reconcileMigration advances a migration by one step and returns the transfer job to run after
// the project lock is released. Called with the lock held and the old source answering.
func (m *Manager) reconcileMigration(ctx context.Context, org, project string, os store.OrgStore, d *document) []func() {
	mig := d.Migration
	if mig == nil || mig.Failed {
		return nil
	}
	sd := mig.Target.document(d)
	c := mig.Target.Cluster
	ctx, cancel := context.WithTimeout(ctx, clusterTick)
	defer cancel()
	p := m.probeCluster(ctx, os, sd)
	m.observe(ctx, sd, p)
	if mig.Step == stepForming {
		m.migrationForm(ctx, os, d, sd, p)
		return nil
	}
	// The new cluster must be healthy to copy into; a pass already running finishes either way.
	if c.Observed.State != ClusterReady || p.leader == "" {
		c.LastError = "Waiting for the new cluster to be healthy."
		return nil
	}
	c.LastError = ""
	if job := m.transferJob(ctx, org, project, kindMigrate, mig.ID, mig.Pass, mig.Step); job != nil {
		return []func(){job}
	}
	return nil
}

// migrationForm starts the new members and joins them, like creating a cluster, except that a
// failure keeps the members for a retry (cancel deletes them) and the old storage keeps serving.
func (m *Manager) migrationForm(ctx context.Context, os store.OrgStore, d, sd *document, p *clusterProbe) {
	mig := d.Migration
	c := sd.Cluster
	if c.Op == nil {
		c.Op = &clusterOp{Kind: opForm, Step: "starting", StartedAt: m.now()}
	}
	all := make([]string, 0, len(c.Members))
	for _, mem := range c.Members {
		all = append(all, mem.ServiceID)
	}
	up, failed := m.startMembers(ctx, os, sd, p, all)
	if failed {
		mig.Failed, mig.Error = true, "A new storage member did not start. Check its deployment logs, then retry or cancel the migration."
		return
	}
	if !up {
		c.Op.Step, c.Op.Error = "starting", ""
		return
	}
	c.Op.Step = "joining"
	ok, wait := m.joinMembers(ctx, os, sd, p, all, false)
	c.Op.Error = wait
	if !ok {
		return
	}
	c.Op = nil
	m.observe(ctx, sd, p)
	mig.Step, mig.Pass = stepCopying, 1
}

// converged: a pass that copied this little left little behind.
func converged(objects, bytes int64) bool {
	return objects <= convergedObjects && bytes <= convergedBytes
}

// transferJob marks the project's transfer busy and returns the copy to run after the lock is
// released, nil when one already runs. The outcome is applied only if the transfer is still the
// one (and in the step) the copy started from.
func (m *Manager) transferJob(ctx context.Context, org, project, kind, id string, pass int, step string) func() {
	key := transferKey(org, project)
	m.mu.Lock()
	if m.syncing == nil {
		m.syncing = map[string]bool{}
	}
	if m.syncing[key] {
		m.mu.Unlock()
		return nil
	}
	m.syncing[key] = true
	m.mu.Unlock()
	return func() {
		jctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), transferTimeout)
		m.mu.Lock()
		if m.cancels == nil {
			m.cancels = map[string]context.CancelFunc{}
		}
		m.cancels[key] = cancel
		m.mu.Unlock()
		defer func() {
			cancel()
			m.mu.Lock()
			delete(m.syncing, key)
			delete(m.cancels, key)
			m.mu.Unlock()
		}()
		var st passStats
		stop := m.trackProgress(org, project, kind, id, pass, step, &st)
		err := m.runPass(jctx, org, project, kind, &st)
		stop()
		if jctx.Err() != nil && err == nil {
			err = jctx.Err()
		}
		m.finishPass(context.WithoutCancel(ctx), org, project, kind, id, pass, step, &st, err)
	}
}

// trackProgress writes the pass's counters to the document while it runs, so the console shows a
// copy that takes hours. The returned function stops it and waits.
func (m *Manager) trackProgress(org, project, kind, id string, pass int, step string, st *passStats) func() {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(progressEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				m.storeProgress(org, project, kind, id, pass, step, st)
			}
		}
	})
	return func() { close(done); wg.Wait() }
}

func (m *Manager) storeProgress(org, project, kind, id string, pass int, step string, st *passStats) {
	unlock := m.lock(org, project)
	defer unlock()
	ctx := context.Background()
	os := m.Store.Org(org)
	d, err := load(ctx, os, project)
	if err != nil {
		return
	}
	tr := d.transferOf(kind)
	if tr == nil || tr.ID != id || tr.Pass != pass || tr.Step != step {
		return
	}
	tr.PassObjects, tr.PassBytes, tr.Scanned, tr.ScannedBytes = st.copied.Load(), st.copiedBytes.Load(), st.scanned.Load(), st.scannedBytes.Load()
	_ = m.save(ctx, os, project, d)
}

// runPass copies one pass between the two setups of a transfer: every bucket (with its settings),
// every object the target needs. Run without the project lock.
func (m *Manager) runPass(ctx context.Context, org, project, kind string, st *passStats) error {
	unlock := m.lock(org, project)
	os := m.Store.Org(org)
	d, err := load(ctx, os, project)
	if err != nil {
		unlock()
		return err
	}
	var src, dst *document
	mode := mirrorDiffer
	switch {
	case kind == kindMigrate && d.Migration != nil:
		src, dst = d, d.Migration.Target.document(d)
	case kind == kindRollback && d.Archive != nil:
		src, dst = d, d.Archive.Setup.document(d)
	case kind == kindCatchUp && d.Archive != nil:
		src, dst, mode = d.Archive.Setup.document(d), d, mirrorStale
	default:
		unlock()
		return core.ErrNotFound
	}
	var buckets []Bucket
	for _, b := range d.Buckets {
		if !b.Retired {
			buckets = append(buckets, b)
		}
	}
	unlock()
	from, err := m.primary(ctx, os, src)
	if err != nil {
		return err
	}
	to, err := m.primary(ctx, os, dst)
	if err != nil {
		return err
	}
	for _, b := range buckets {
		if err = to.CreateBucket(ctx, b.Name); err != nil {
			return err
		}
		if mode != mirrorStale {
			if err = to.Settings(ctx, b.Name, b.BucketSettings); err != nil {
				return err
			}
		}
		if err = m.mirrorBucket(ctx, from, to, b.Name, mode, time.Time{}, st); err != nil && !(mode == mirrorStale && notFoundBucket(err)) {
			return err
		}
	}
	return nil
}

// finishPass records a pass and decides what comes next: another diff, the final diff, or the
// switch. Under the project lock.
func (m *Manager) finishPass(ctx context.Context, org, project, kind, id string, pass int, step string, st *passStats, passErr error) {
	unlock := m.lock(org, project)
	defer unlock()
	os := m.Store.Org(org)
	d, err := load(ctx, os, project)
	if err != nil {
		return
	}
	if kind == kindCatchUp {
		m.finishCatchUp(ctx, os, project, d, id, passErr)
		return
	}
	tr := d.transferOf(kind)
	if tr == nil || tr.ID != id || tr.Pass != pass || tr.Step != step || tr.Failed {
		return
	}
	if passErr != nil {
		tr.Attempts++
		tr.Error = "Copying objects failed. It is tried again."
		if tr.Attempts >= maxPassAttempts {
			tr.Failed, tr.Error = true, "Copying objects failed several times. Check the old and the new storage, then retry or cancel. The storage in use was not changed."
		}
		_ = m.save(ctx, os, project, d)
		return
	}
	objects, bytes := st.copied.Load(), st.copiedBytes.Load()
	failedSwitches := tr.Attempts // a final pass that succeeds does not forgive a switch that keeps failing
	tr.Attempts, tr.Error = 0, ""
	tr.Objects += objects
	tr.Bytes += bytes
	tr.LastObjects, tr.LastBytes = objects, bytes
	tr.PassObjects, tr.PassBytes, tr.Scanned, tr.ScannedBytes = 0, 0, 0, 0
	small := converged(objects, bytes)
	next := func(step string) {
		tr.Step = step
		tr.Pass++
	}
	switch tr.Step {
	case stepCopying:
		next(stepDiffing)
	case stepDiffing:
		switch {
		case small:
			next(stepFinal)
		case tr.Pass >= maxPasses:
			tr.Failed, tr.Error = true, "Objects keep changing faster than they are copied. Retry at a quieter time. The storage in use was not changed."
		default:
			next(stepDiffing)
		}
	case stepFinal:
		if !small {
			next(stepDiffing)
			break
		}
		// The final diff found little: the switch follows at once, in this same locked section.
		if err := m.switchStorage(ctx, org, project, os, d, kind); err != nil {
			tr = d.transferOf(kind)
			if tr == nil { // the switch took effect but a later step failed: nothing to retry here
				return
			}
			tr.Attempts = failedSwitches + 1
			tr.Error = "Switching over failed. It is tried again."
			if tr.Attempts >= maxPassAttempts {
				tr.Failed, tr.Error = true, "Switching over failed several times. Retry or cancel. The storage in use was not changed."
			}
			_ = m.save(ctx, os, project, d)
		}
		return
	}
	_ = m.save(ctx, os, project, d)
}

// cloneDoc is a deep copy: the switch changes the copy and takes it over only when the transaction
// that stores it succeeded.
func cloneDoc(d *document) (*document, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	var n document
	if err = json.Unmarshal(b, &n); err != nil {
		return nil, err
	}
	return &n, nil
}

// switchStorage moves the project's storage to the other setup of a transfer, in one transaction:
// the document's service, administrator key and endpoint and domain rows, and every binding's key.
// The serving setup becomes the archive; its keys are revoked and the bound running applications
// restarted by drainArchive right after, so an application that was bound loses its old key
// exactly when it is redeployed with the new one (the same window as a failover). Binding keys on
// the target are issued before the transaction, so a failure leaves the serving storage untouched.
// Called with the project lock held.
func (m *Manager) switchStorage(ctx context.Context, org, project string, os store.OrgStore, d *document, kind string) error {
	tr := d.transferOf(kind)
	var to storageSetup
	if kind == kindMigrate {
		to = d.Migration.Target
	} else {
		to = d.Archive.Setup
	}
	dst, err := m.primary(ctx, os, to.document(d))
	if err != nil {
		return err
	}
	if tr.Keys == nil {
		tr.Keys = map[string]sealed{}
	}
	active := map[string]bool{}
	for i := range d.Bindings {
		r := &d.Bindings[i]
		if r.Status != "active" {
			continue
		}
		active[r.ID] = true
		if _, ok := tr.Keys[r.ID]; ok {
			continue
		}
		b, err := bucket(d, r.EnvironmentID, r.Bucket)
		if err != nil {
			continue // the bucket is gone: the binding is closed below
		}
		cred, err := dst.Grant(ctx, r.User, r.Policy, b.Name, r.Permission)
		if err != nil {
			return upstreamError(err)
		}
		key, err := m.seal(ctx, org, d.SourceEnvironmentID+"/binding/"+r.ID+"/"+to.ServiceID, cred)
		if err != nil {
			_ = dst.Revoke(context.WithoutCancel(ctx), r.User, r.Policy, cred.AccessKey)
			return err
		}
		tr.Keys[r.ID] = key
		if err = m.save(ctx, os, project, d); err != nil {
			return err
		}
	}
	for id, key := range tr.Keys { // a binding that was removed since its key was issued
		if active[id] {
			continue
		}
		if cred, err := m.open(ctx, org, key); err == nil {
			_ = dst.Revoke(ctx, id, id, cred.AccessKey)
		}
		delete(tr.Keys, id)
	}
	n, err := cloneDoc(d)
	if err != nil {
		return err
	}
	from := n.setup()
	var refs []revokeRef
	var redeploy []redeployRef
	seen := map[[2]string]bool{}
	for i := range n.Bindings {
		r := &n.Bindings[i]
		if r.Status != "active" {
			continue
		}
		refs = append(refs, revokeRef{Via: from.accessServices(), Admin: from.Admin, User: r.User, Policy: r.Policy, Key: r.Secret})
		for svc, key := range r.Members {
			if k := standbyIndex(n, svc); k >= 0 {
				refs = append(refs, revokeRef{Via: []string{svc}, Admin: n.Standbys[k].Admin, User: r.User, Policy: r.Policy, Key: key})
			}
		}
		key, ok := tr.Keys[r.ID]
		if !ok {
			r.Status = "revoked"
			continue
		}
		r.Secret, r.Members = key, nil
		x := [2]string{r.ServiceID, r.EnvironmentID}
		if env, err := os.Environment(ctx, r.EnvironmentID); err == nil && !env.Status.RemovesData() && !seen[x] && m.redeployed(ctx, os, r.ServiceID, r.EnvironmentID) {
			seen[x] = true
			redeploy = append(redeploy, redeployRef{ServiceID: r.ServiceID, EnvironmentID: r.EnvironmentID})
		}
	}
	now := m.now()
	n.ServiceID, n.Admin, n.Standbys, n.Cluster = to.ServiceID, to.Admin, to.Standbys, to.Cluster
	n.Migration = nil
	n.Archive = &archiveRecord{Setup: from, Since: now, ExpiresAt: now.Add(archiveTTL), Revoke: refs, Redeploy: redeploy, CatchUp: catchUpPending, By: tr.By}
	n.Status, n.Error = "provisioning", ""
	action := "storage.migrate.switched"
	if kind == kindRollback {
		action = "storage.archive.rolled_back"
	}
	err = m.Store.Tx(ctx, func(tx store.Store) error {
		tos := tx.Org(org)
		domains, err := tos.Domains(ctx, from.ServiceID, n.SourceEnvironmentID)
		if err != nil {
			return err
		}
		for _, dom := range domains {
			dom.ServiceID = to.ServiceID
			if err := tos.UpdateDomain(ctx, &dom); err != nil {
				return err
			}
		}
		if err := m.save(ctx, tos, project, n); err != nil {
			return err
		}
		return audit.Record(ctx, tos, tr.By, action, audit.Target("project", project), map[string]any{"from_service": from.ServiceID, "to_service": to.ServiceID, "apps": len(redeploy)})
	})
	if err != nil {
		return err
	}
	*d = *n
	m.mu.Lock()
	if m.switchGen == nil {
		m.switchGen = map[string]uint64{}
	}
	m.switchGen[org+"/"+project]++
	m.mu.Unlock()
	if m.Routes != nil {
		_ = m.Routes.RefreshRoutes(ctx)
	}
	m.pushProject(ctx, os, project) // the gateways follow the new members
	if m.drainArchive(ctx, org, os, d) {
		_ = m.save(ctx, os, project, d)
	}
	return nil
}
