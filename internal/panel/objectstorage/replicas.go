package objectstorage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/minio/minio-go/v7"
)

func (m *Manager) AddReplica(ctx context.Context, org, project, env string, in ReplicaInput, by string) (*Replica, error) {
	if in.Mode != "node" && in.Mode != "s3" {
		return nil, invalid("mode", "Choose a node or an external S3 destination.")
	}
	if in.IntervalSeconds == 0 {
		in.IntervalSeconds = 300
	}
	if in.IntervalSeconds < 30 || in.IntervalSeconds > 86400 {
		return nil, invalid("interval_seconds", "Use an interval between 30 and 86400 seconds.")
	}
	if strings.ContainsAny(in.Prefix, "\x00\r\n") {
		return nil, invalid("prefix", "Invalid object prefix.")
	}
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if err = enabled(d); err != nil {
		return nil, err
	}
	b, err := bucket(d, e.ID, in.SourceBucket)
	if err != nil {
		return nil, err
	}
	if in.Bucket == "" {
		in.Bucket = b.Name
	}
	if !validBucket(in.Bucket) {
		return nil, invalid("bucket", "Use a valid destination bucket name.")
	}
	r := replicaRecord{Replica: Replica{ID: ids.New("srep"), SourceBucket: b.ID, EnvironmentID: e.ID, Mode: in.Mode, NodeID: in.NodeID, Endpoint: in.Endpoint, Region: in.Region, Bucket: in.Bucket, Prefix: in.Prefix, IntervalSeconds: in.IntervalSeconds, Status: "pending", CreatedAt: m.now()}, Pending: true}
	if r.Region == "" {
		r.Region = Region
	}
	if in.Mode == "node" {
		if in.NodeID == "" {
			return nil, invalid("node_id", "Choose a worker node.")
		}
		n, err := m.Store.System().Node(ctx, in.NodeID)
		if err != nil {
			return nil, err
		}
		if !n.Worker || n.Status != core.NodeOnline {
			return nil, invalid("node_id", "Choose an online worker node.")
		}
		sourceNode, err := os.VolumeNode(ctx, d.ServiceID, d.SourceEnvironmentID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		if sourceNode == "" {
			instances, _ := os.ServiceInstances(ctx, d.ServiceID, d.SourceEnvironmentID)
			for _, i := range instances {
				if i.State == core.InstanceHealthy {
					sourceNode = i.NodeID
					break
				}
			}
		}
		if sourceNode == in.NodeID {
			return nil, invalid("node_id", "Choose a different node from the primary storage.")
		}
		for _, old := range d.Replicas {
			if old.NodeID == in.NodeID && old.SourceBucket == b.ID && !old.Retired {
				return nil, invalid("node_id", "This bucket already has a replica on the selected node.")
			}
		}
		for _, old := range d.Replicas {
			if old.Mode == "node" && old.NodeID == in.NodeID {
				if _, err := os.Service(ctx, old.ServiceID); err == nil {
					r.ServiceID = old.ServiceID
					r.Secret = old.Secret
					r.Status = "pending"
					break
				}
			}
		}
		if r.ServiceID != "" {
			d.Replicas = append(d.Replicas, r)
			if err = m.save(ctx, os, p.ID, d); err != nil {
				return nil, err
			}
			return &r.Replica, nil
		}
		r.Secret, err = m.seal(ctx, org, project+"/replica/"+r.ID, credential{"berth-" + ids.Random(20), ids.Random(48)})
		if err != nil {
			return nil, err
		}
		organization, err := os.Get(ctx)
		if err != nil {
			return nil, err
		}
		s := m.serviceSpec(project, "S3 replica", organization.Slug)
		s.Public = false
		r.ServiceID = s.ID
		r.Status = "provisioning"
		d.Replicas = append(d.Replicas, r)
		if err = m.createManaged(ctx, org, project, d.SourceEnvironmentID, in.NodeID, by, s, d); err != nil {
			return nil, err
		}
	} else {
		if in.AccessKey == "" || in.SecretKey == "" {
			return nil, invalid("secret_key", "Destination credentials are required.")
		}
		connection, err := m.externalConnection(in.Endpoint, r.Region, credential{in.AccessKey, in.SecretKey})
		if err != nil {
			return nil, err
		}
		host, _ := url.Parse(connection.Endpoint)
		if r.Bucket == b.Name {
			ownHosts := []string{d.DefaultDomain, d.PrimaryDomain}
			domains, err := os.Domains(ctx, d.ServiceID, d.SourceEnvironmentID)
			if err != nil {
				return nil, err
			}
			for _, domain := range domains {
				if domain.StorageEndpoint {
					ownHosts = append(ownHosts, domain.Hostname)
				}
			}
			for _, own := range ownHosts {
				if strings.EqualFold(strings.TrimSuffix(host.Hostname(), "."), strings.TrimSuffix(own, ".")) {
					return nil, invalid("endpoint", "A replica cannot target its own source bucket.")
				}
			}
		}
		c, err := m.newClient(ctx, connection)
		if err != nil {
			return nil, upstreamError(err)
		}
		if _, err = c.List(ctx, r.Bucket, "", "", 1, true); err != nil {
			return nil, upstreamError(err)
		}
		r.Secret, err = m.seal(ctx, org, project+"/replica/"+r.ID, credential{in.AccessKey, in.SecretKey})
		if err != nil {
			return nil, err
		}
		d.Replicas = append(d.Replicas, r)
		if err = m.save(ctx, os, p.ID, d); err != nil {
			return nil, err
		}
	}
	return &r.Replica, nil
}
func (m *Manager) SyncNow(ctx context.Context, org, project, env, id string) error {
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
	for i := range d.Replicas {
		r := &d.Replicas[i]
		if r.ID == id && r.EnvironmentID == e.ID && !r.Retired {
			r.Pending = true
			if r.Status != "syncing" {
				r.Status = "pending"
			}
			return m.save(ctx, os, p.ID, d)
		}
	}
	return core.ErrNotFound
}
func (m *Manager) RemoveReplica(ctx context.Context, org, project, env, id string, deleteManaged bool) error {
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
	for i, r := range d.Replicas {
		if r.ID != id || r.EnvironmentID != e.ID || r.Retired {
			continue
		}
		m.mu.Lock()
		busy := m.syncing[org+"/"+project+"/"+id]
		m.mu.Unlock()
		if busy {
			return &Error{409, "conflict", "Wait for the current synchronization to finish before removing this replica.", ""}
		}
		if deleteManaged && r.Mode == "node" {
			for _, other := range d.Replicas {
				if other.ID != r.ID && other.ServiceID == r.ServiceID {
					return invalid("delete_managed", "This storage instance also holds other replicas. Remove synchronization without deleting its data.")
				}
			}
			if m.Teardown == nil {
				return unavailable()
			}
			if _, err = m.Teardown.DeleteService(ctx, org, r.ServiceID); err != nil {
				return err
			}
		}
		if r.Mode == "node" && !deleteManaged {
			d.Replicas[i].Retired = true
			d.Replicas[i].Status = "retained"
			d.Replicas[i].Pending = false
		} else {
			d.Replicas = append(d.Replicas[:i], d.Replicas[i+1:]...)
		}
		return m.save(ctx, os, p.ID, d)
	}
	return core.ErrNotFound
}

// Run only reconciles existing records. A disabled or never-enabled project cannot create
// a service as a side effect of a read, a restart or a scheduled pass.
func (m *Manager) Run(ctx context.Context) {
	interval := m.Interval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	m.reconcile(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.reconcile(ctx)
		}
	}
}
func (m *Manager) reconcile(ctx context.Context) {
	rows, err := m.Store.System().ObjectStorages(ctx)
	if err != nil {
		return
	}
	m.beginPass()
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		environments, err := m.Store.Org(row.OrgID).Environments(ctx, row.ProjectID)
		if err == nil {
			for _, e := range environments {
				if e.Kind == core.EnvPreview && e.Status.RemovesData() {
					_ = m.Reclaim(ctx, row.OrgID, e.ID)
				}
			}
		}
		m.reconcileProject(ctx, row.OrgID, row.ProjectID)
	}
	m.endPass()
}
func (m *Manager) reconcileProject(ctx context.Context, org, project string) {
	unlock := m.lock(org, project)
	os := m.Store.Org(org)
	p, err := os.Project(ctx, project)
	if err != nil || p.Deleting {
		unlock()
		return
	}
	d, err := load(ctx, os, project)
	if err != nil || !d.Enabled {
		unlock()
		return
	}
	snapshotBytes := func(doc *document) []byte {
		cp := *doc
		cp.Version = 2
		if cp.Cluster != nil {
			cp.Version = 3
		}
		b, _ := json.Marshal(&cp)
		return b
	}
	// Keep the raw persisted bytes (before version upgrade) so a legacy v1 document still upgrades once.
	persistedBytes, _ := json.Marshal(d)
	saveIfChanged := func() error {
		cur := snapshotBytes(d)
		if bytes.Equal(cur, persistedBytes) {
			return nil
		}
		if err := m.save(ctx, os, project, d); err != nil {
			return err
		}
		persistedBytes = cur
		return nil
	}
	// An archive whose time is up goes first: it needs no answering storage to be deleted.
	if m.expireArchive(ctx, org, project, os, d) {
		_ = saveIfChanged()
	}
	gateway := d.gatewayFingerprint()
	source, err := m.verifiedPrimary(ctx, os, d)
	if err != nil {
		if d.Cluster != nil && m.reconcileCluster(ctx, org, project, os, d) {
			unlock()
			return
		}
		deps, _ := os.Deployments(ctx, d.ServiceID, d.SourceEnvironmentID, 1)
		starting := false
		for _, dep := range deps {
			switch dep.Status {
			case core.DeployQueued, core.DeployDispatching, core.DeployWaitingRunner, core.DeployArtifactReady, core.DeployBuilding, core.DeployStarting, core.DeployHealthy, core.DeploySwitching:
				starting = true
			}
		}
		if starting {
			d.Status = "provisioning"
			d.Error = ""
		} else {
			d.Status = "failed"
			d.Error = "The primary storage is unavailable or its credentials need attention."
		}
		_ = saveIfChanged()
		unlock()
		return
	}
	d.Status = "ready"
	d.Error = ""
	// Upgrade an existing source's default address without removing any previous alias.
	// Reads remain side-effect free; an offline source keeps its existing endpoint.
	env, err := os.Environment(ctx, d.SourceEnvironmentID)
	if err == nil {
		prevPrimary, prevDefault := d.PrimaryDomain, d.DefaultDomain
		err = m.ensureDomain(ctx, org, os, p, env, d)
		if err == nil && (d.PrimaryDomain != prevPrimary || d.DefaultDomain != prevDefault) {
			persistedBytes = snapshotBytes(d)
		}
	}
	if err != nil {
		d.Error = "The storage endpoint could not be updated; the existing address is retained."
		_ = saveIfChanged()
		unlock()
		return
	}
	for i := range d.Buckets {
		b := &d.Buckets[i]
		if !b.Public {
			continue
		}
		e, err := os.Environment(ctx, b.EnvironmentID)
		if errors.Is(err, core.ErrNotFound) || err == nil && e.Status.RemovesData() {
			s := b.BucketSettings
			s.Public = false
			if source.Settings(ctx, b.Name, s) == nil {
				b.Public = false
			}
		}
	}
	// A closed preview never keeps an active application identity or a scheduled replica.
	for i := range d.Bindings {
		b := &d.Bindings[i]
		if b.Status != "active" {
			continue
		}
		e, err := os.Environment(ctx, b.EnvironmentID)
		_, serviceErr := os.Service(ctx, b.ServiceID)
		if err != nil || e.Status.RemovesData() || errors.Is(serviceErr, core.ErrNotFound) {
			if m.revokeBinding(ctx, org, source, b) == nil {
				b.Status = "revoked"
			}
		}
	}
	m.revokeMembers(ctx, os, d)
	var standbyJobs []func()
	if d.Cluster != nil {
		if m.reconcileCluster(ctx, org, project, os, d) {
			unlock()
			return
		}
		if d.Cluster.Op != nil && d.Cluster.Op.Kind == opForm {
			d.Status = "provisioning"
		}
	} else {
		standbyJobs = m.reconcileStandbys(ctx, org, project, os, d, source)
		standbyJobs = append(standbyJobs, m.reconcileMigration(ctx, org, project, os, d)...)
	}
	standbyJobs = append(standbyJobs, m.reconcileArchive(ctx, org, project, os, d)...)
	var ready []replicaRecord
	for i := range d.Replicas {
		r := &d.Replicas[i]
		if r.Retired {
			continue
		}
		owner := d.OwnerServiceID
		for _, b := range d.Buckets {
			if b.ID == r.SourceBucket && b.OwnerServiceID != "" {
				owner = b.OwnerServiceID
			}
		}
		if err := validateOwner(ctx, os, project, owner); err != nil {
			continue
		}
		e, err := os.Environment(ctx, r.EnvironmentID)
		if err != nil || e.Status.RemovesData() {
			continue
		}
		if !r.Pending && r.LastSyncAt != nil && m.now().Sub(*r.LastSyncAt) < timeSeconds(r.IntervalSeconds) {
			continue
		}
		key := org + "/" + project + "/" + r.ID
		m.mu.Lock()
		if m.syncing == nil {
			m.syncing = map[string]bool{}
		}
		busy := m.syncing[key]
		if !busy {
			m.syncing[key] = true
		}
		m.mu.Unlock()
		if busy {
			continue
		}
		r.Status = "syncing"
		r.Error = ""
		r.Pending = false
		ready = append(ready, *r)
	}
	if err = saveIfChanged(); err == nil && d.gatewayFingerprint() != gateway {
		m.pushProject(ctx, os, project) // read standbys and keys the gateways use changed
	}
	if err != nil {
		m.mu.Lock()
		for _, r := range ready {
			delete(m.syncing, org+"/"+project+"/"+r.ID)
		}
		m.mu.Unlock()
		unlock()
		// Each job re-checks the stored state before applying its outcome, and releases its
		// busy mark when done.
		for _, job := range standbyJobs {
			go job()
		}
		return
	}
	snapshot := *d
	unlock()
	for _, job := range standbyJobs {
		go job()
	}
	for _, r := range ready {
		go m.syncReplica(ctx, org, project, &snapshot, r)
	}
}
func (m *Manager) replicaClient(ctx context.Context, os store.OrgStore, d *document, r replicaRecord) (Client, error) {
	if r.Mode == "node" {
		return m.localClient(ctx, os, r.ServiceID, d.SourceEnvironmentID, r.Secret)
	}
	creds, err := m.open(ctx, os.OrgID(), r.Secret)
	if err != nil {
		return nil, err
	}
	connection, err := m.externalConnection(r.Endpoint, r.Region, creds)
	if err != nil {
		return nil, err
	}
	return m.newClient(ctx, connection)
}
func (m *Manager) syncReplica(ctx context.Context, org, project string, d *document, r replicaRecord) {
	key := org + "/" + project + "/" + r.ID
	initialUnlock := m.lock(org, project)
	currentState, loadErr := load(ctx, m.Store.Org(org), project)
	valid := false
	if loadErr == nil {
		for _, current := range currentState.Replicas {
			if current.ID == r.ID && !current.Retired {
				e, err := m.Store.Org(org).Environment(ctx, current.EnvironmentID)
				valid = err == nil && !e.Status.RemovesData()
				break
			}
		}
	}
	if loadErr != nil || !currentState.Enabled || !valid {
		m.mu.Lock()
		delete(m.syncing, key)
		m.mu.Unlock()
		initialUnlock()
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	m.mu.Lock()
	if m.cancels == nil {
		m.cancels = map[string]context.CancelFunc{}
	}
	m.cancels[key] = cancel
	m.mu.Unlock()
	initialUnlock()
	defer func() { cancel(); m.mu.Lock(); delete(m.syncing, key); delete(m.cancels, key); m.mu.Unlock() }()
	os := m.Store.Org(org)
	source, err := m.primary(ctx, os, d)
	var target Client
	var b *Bucket
	if err == nil {
		b, err = bucket(d, r.EnvironmentID, r.SourceBucket)
	}
	if err == nil {
		target, err = m.replicaClient(ctx, os, d, r)
	}
	if err == nil && r.Mode == "node" {
		err = target.CreateBucket(ctx, r.Bucket)
	}
	var objects, bytes int64
	if err == nil {
		objects, bytes, err = m.copyObjects(ctx, source, target, b.Name, r.Bucket, r.Prefix)
	}
	unlock := m.lock(org, project)
	defer unlock()
	current, e := load(context.WithoutCancel(ctx), os, project)
	if e != nil {
		return
	}
	for i := range current.Replicas {
		v := &current.Replicas[i]
		if v.ID != r.ID || v.Retired {
			continue
		}
		now := m.now()
		v.LastSyncAt = &now
		v.ObjectsCopied += objects
		v.BytesCopied += bytes
		if !current.Enabled {
			v.Status = "paused"
			v.Error = ""
		} else if err != nil {
			v.Status = "failed"
			v.Error = "Synchronization failed; copied objects are retained. Check the source, destination and credentials."
		} else {
			v.Status = "ready"
			v.Error = ""
			v.LastSuccessAt = &now
		}
		_ = m.save(context.WithoutCancel(ctx), os, project, current)
		return
	}
}

// maxTransfers bounds interactive object bodies moving through the panel at once: each may hold
// an SDK part buffer of 16 MiB. Background replica/mirror syncs use a separate semaphore so
// background traffic never starves interactive uploads and downloads.
const (
	maxTransfers   = 3
	maxBgTransfers = 3
)

func (m *Manager) transferSlot(ctx context.Context) (func(), error) {
	m.mu.Lock()
	if m.transfers == nil {
		m.transfers = make(chan struct{}, maxTransfers)
	}
	sem := m.transfers
	m.mu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *Manager) bgTransferSlot(ctx context.Context) (func(), error) {
	m.mu.Lock()
	if m.bgTransfers == nil {
		m.bgTransfers = make(chan struct{}, maxBgTransfers)
	}
	sem := m.bgTransfers
	m.mu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// listStream streams S3 List pages sequentially so source and target listings can be
// merge-joined in sorted key order without buffering entire buckets in memory.
type listStream struct {
	c      Client
	bucket string
	prefix string
	cursor string
	items  []Object
	idx    int
	done   bool
}

func (s *listStream) peek(ctx context.Context) (Object, bool, error) {
	for s.idx >= len(s.items) {
		if s.done {
			return Object{}, false, nil
		}
		page, err := s.c.List(ctx, s.bucket, s.prefix, s.cursor, 1000, true)
		if err != nil {
			return Object{}, false, err
		}
		s.items = page.Items
		s.idx = 0
		if page.Next == "" {
			s.done = true
		} else if page.Next == s.cursor {
			return Object{}, false, errors.New("storage repeated a continuation cursor")
		} else {
			s.cursor = page.Next
		}
		if len(s.items) == 0 && s.done {
			return Object{}, false, nil
		}
	}
	return s.items[s.idx], true, nil
}

func (s *listStream) advance() {
	s.idx++
}

func listingUnchanged(src, tgt Object) bool {
	if src.Size != tgt.Size || src.ETag == "" || src.ETag != tgt.ETag {
		return false
	}
	if !src.LastModified.IsZero() && !tgt.LastModified.IsZero() && tgt.LastModified.Before(src.LastModified) {
		return false
	}
	return true
}

func (m *Manager) copyObjects(ctx context.Context, source, target Client, sourceBucket, targetBucket, prefix string) (int64, int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan Object)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	var objects, bytes int64
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if first == nil {
			first = err
			cancel()
		}
	}
	for range 3 {
		wg.Go(func() {
			for o := range jobs {
				release, err := m.bgTransferSlot(ctx)
				if err != nil {
					fail(err)
					return
				}
				n, err := copyObject(ctx, source, target, sourceBucket, targetBucket, o.Key)
				release()
				if err != nil {
					fail(err)
					return
				}
				if n >= 0 {
					mu.Lock()
					objects++
					bytes += n
					mu.Unlock()
				}
			}
		})
	}
	srcStream := &listStream{c: source, bucket: sourceBucket, prefix: prefix}
	tgtStream := &listStream{c: target, bucket: targetBucket, prefix: prefix}
	tgtAvailable := true
scan:
	for {
		srcObj, hasSrc, err := srcStream.peek(ctx)
		if err != nil {
			fail(err)
			break
		}
		if !hasSrc {
			break
		}
		srcStream.advance()

		// Merge-join against sorted target listing to skip HEAD Stat() storms on unchanged objects.
		skip := false
		for tgtAvailable {
			tgtObj, hasTgt, err := tgtStream.peek(ctx)
			if err != nil {
				// Fall back to per-object Stat on target list errors (e.g., bucket missing).
				tgtAvailable = false
				break
			}
			if !hasTgt {
				tgtAvailable = false
				break
			}
			if tgtObj.Key < srcObj.Key {
				tgtStream.advance()
				continue
			}
			if tgtObj.Key == srcObj.Key {
				tgtStream.advance()
				if listingUnchanged(srcObj, tgtObj) {
					skip = true
				}
			}
			break
		}
		if skip {
			continue
		}
		select {
		case jobs <- srcObj:
		case <-ctx.Done():
			break scan
		}
	}
	close(jobs)
	wg.Wait()
	return objects, bytes, first
}
func copyObject(ctx context.Context, source, target Client, sb, tb, key string) (int64, error) {
	o, err := source.Stat(ctx, sb, key)
	if err != nil {
		if notFoundObject(err) {
			return -1, nil
		}
		return 0, err
	}
	existing, err := target.Stat(ctx, tb, key)
	if err == nil && existing.Size == o.Size && existing.Metadata["berth-source-etag"] == o.ETag && existing.Metadata["berth-source-modified"] == o.LastModified.UTC().Format(time.RFC3339Nano) {
		return -1, nil
	}
	if err != nil && !notFoundObject(err) {
		return 0, err
	}
	body, err := source.Read(ctx, sb, key)
	if err != nil {
		return 0, err
	}
	defer body.Close()
	metadata := map[string]string{}
	maps.Copy(metadata, o.Metadata)
	metadata["berth-source-etag"] = o.ETag
	metadata["berth-source-modified"] = o.LastModified.UTC().Format(time.RFC3339Nano)
	metadata["berth-source-size"] = strconv.FormatInt(o.Size, 10)
	o.Metadata = metadata
	if err = target.Write(ctx, tb, o, body); err != nil {
		return 0, err
	}
	return o.Size, nil
}
func notFoundObject(err error) bool {
	if errors.Is(err, core.ErrNotFound) {
		return true
	}
	r := minio.ToErrorResponse(err)
	return r.Code == "NoSuchKey" || r.Code == "NoSuchObject" || r.StatusCode == 404
}

// DeploymentFinished is a wake hint; Run performs the authenticated readiness probe before
// declaring a source ready. Deployment error messages never enter storage's public status.
func (m *Manager) DeploymentFinished(org string, d core.Deployment, s core.Service, e core.Environment, status core.DeployStatus, msg string) {
	if s.Platform != Platform {
		return
	}
	ctx := context.Background()
	unlock := m.lock(org, s.ProjectID)
	defer unlock()
	os := m.Store.Org(org)
	doc, err := load(ctx, os, s.ProjectID)
	if err != nil {
		return
	}
	if s.ID == doc.ServiceID {
		if status == core.DeployFailed {
			doc.Status = "failed"
			doc.Error = "Storage deployment failed. Check its deployment logs."
		} else if status == core.DeployLive {
			doc.Status = "provisioning"
		}
	}
	for i := range doc.Replicas {
		if doc.Replicas[i].ServiceID == s.ID {
			doc.Replicas[i].Pending = true
		}
	}
	_ = m.save(ctx, os, s.ProjectID, doc)
	m.pushProject(ctx, os, s.ProjectID) // a redeployed member has a new address
}
