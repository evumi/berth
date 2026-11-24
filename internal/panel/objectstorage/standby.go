package objectstorage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// MaxStandbys bounds the whole-instance copies of a project's storage.
const MaxStandbys = 2

// standbyVerify is how often a ready standby is compared with the primary in full, catching
// writes a push missed (a peer restart drops its in-memory queue).
const standbyVerify = time.Hour

// startScript is constant: peers arrive as environment variables the panel generates
// (internal hostnames and server-generated keys), never user input. Only the primary gets
// peers; VaultS3's push mode is one-way, configured on the source alone.
const startScript = `set -eu
cfg=/etc/vaults3/vaults3.yaml
if [ -n "${BERTH_S3_PEER_0_URL:-}" ]; then
  sed 's/^replication:$/replication_disabled:/' "$cfg" > /tmp/berth-vaults3.yaml
  peer() { printf '    - name: "%s"\n      url: "%s"\n      access_key: "%s"\n      secret_key: "%s"\n' "$1" "$2" "$3" "$4"; }
  {
    printf 'replication:\n  enabled: true\n  mode: "push"\n  scan_interval_secs: 1\n  max_retries: 5\n  batch_size: 100\n  peers:\n'
    peer p0 "$BERTH_S3_PEER_0_URL" "$BERTH_S3_PEER_0_AK" "$BERTH_S3_PEER_0_SK"
    if [ -n "${BERTH_S3_PEER_1_URL:-}" ]; then peer p1 "$BERTH_S3_PEER_1_URL" "$BERTH_S3_PEER_1_AK" "$BERTH_S3_PEER_1_SK"; fi
  } >> /tmp/berth-vaults3.yaml
  cfg=/tmp/berth-vaults3.yaml
fi
exec vaults3 -config "$cfg"`

// MemberCommand starts a storage instance that may be a primary or a standby.
func MemberCommand() []string { return []string{"sh", "-c", startScript} }

// liveStandby is a standby the primary pushes to: not a former primary still catching up.
func liveStandby(s standbyRecord) bool { return s.Status != "offline" && s.Status != "recovering" }

// SetStandbys makes the standby set of a managed storage exactly nodes (at most two, none the
// primary's). New standbys are provisioned and seeded; removed ones are deleted with their
// copy. Every change redeploys the primary so it pushes to the new set.
func (m *Manager) SetStandbys(ctx context.Context, org, project string, nodes []string, by string) (*View, error) {
	return m.SetStandbysRead(ctx, org, project, nodes, nil, by)
}

// SetStandbysRead is SetStandbys with the read role: read names the nodes whose standbys serve
// reads (WP4b), each one of nodes; nil leaves every standby's role as it is, and a standby the
// call creates starts without one.
func (m *Manager) SetStandbysRead(ctx context.Context, org, project string, nodes []string, read *[]string, by string) (*View, error) {
	if len(nodes) > MaxStandbys {
		return nil, invalid("nodes", "Choose at most two standby nodes.")
	}
	seen := map[string]bool{}
	for _, n := range nodes {
		if n == "" || seen[n] {
			return nil, invalid("nodes", "Choose distinct nodes.")
		}
		seen[n] = true
	}
	if read != nil {
		for _, n := range *read {
			if !seen[n] {
				return nil, invalid("read_nodes", "Choose read standbys among the standby nodes.")
			}
		}
	}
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
	if err = enabled(d); err != nil {
		return nil, err
	}
	if err = validateOwner(ctx, os, project, d.OwnerServiceID); err != nil {
		return nil, err
	}
	if d.Mode != "managed" || d.Cluster != nil {
		return nil, &Error{409, "conflict", "Standbys need single-node storage that Berth manages; a cluster replicates by itself.", "nodes"}
	}
	if d.Migration != nil {
		return nil, &Error{409, "conflict", "A migration of this storage is running. Change the standbys after it has finished or been cancelled.", "nodes"}
	}
	primaryNode, _ := os.VolumeNode(ctx, d.ServiceID, d.SourceEnvironmentID)
	keep := map[string]bool{}
	for _, s := range d.Standbys {
		if seen[s.NodeID] {
			keep[s.NodeID] = true
		}
	}
	for _, n := range nodes {
		if n == primaryNode {
			return nil, invalid("nodes", "Choose nodes other than the primary's.")
		}
		if keep[n] {
			continue
		}
		node, err := m.Store.System().Node(ctx, n)
		if errors.Is(err, core.ErrNotFound) {
			return nil, invalid("nodes", "Choose an online worker node.")
		}
		if err != nil {
			return nil, err
		}
		if !node.Worker || node.Status != core.NodeOnline {
			return nil, invalid("nodes", "Choose an online worker node.")
		}
	}
	changed, rolesChanged := false, false
	var kept []standbyRecord
	for _, s := range d.Standbys {
		if keep[s.NodeID] {
			kept = append(kept, s)
			continue
		}
		if m.Teardown == nil {
			return nil, unavailable()
		}
		if _, err := m.Teardown.DeleteService(ctx, org, s.ServiceID); err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		for i := range d.Bindings {
			d.Bindings[i].forget(s.ServiceID)
		}
		changed = true
	}
	d.Standbys = kept
	if read != nil {
		for i := range d.Standbys {
			if want := slices.Contains(*read, d.Standbys[i].NodeID); want != d.Standbys[i].Read {
				d.Standbys[i].Read, d.Standbys[i].ReadError = want, ""
				rolesChanged = true
			}
		}
	}
	if changed {
		if err = m.save(ctx, os, p.ID, d); err != nil {
			return nil, err
		}
	}
	organization, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if keep[n] {
			continue
		}
		s := m.serviceSpec(project, "S3 standby", organization.Slug)
		s.Public = false
		s.Command = MemberCommand()
		r := standbyRecord{ServiceID: s.ID, NodeID: n, Status: "provisioning", Read: read != nil && slices.Contains(*read, n)}
		r.Admin, err = m.seal(ctx, org, project+"/standby/"+s.ID, credential{"berth-" + ids.Random(20), ids.Random(48)})
		if err != nil {
			return nil, err
		}
		d.Standbys = append(d.Standbys, r)
		if err = m.createManaged(ctx, org, project, d.SourceEnvironmentID, n, by, s, d); err != nil {
			return nil, err
		}
		changed = true
	}
	if rolesChanged {
		// No restart: the primary's push set is the same. Reconcile issues or revokes the keys.
		if err = m.save(ctx, os, p.ID, d); err != nil {
			return nil, err
		}
		m.pushProject(ctx, os, p.ID)
	}
	if changed {
		if err = m.redeployPrimary(ctx, os, d, by); err != nil {
			return nil, err
		}
	}
	return m.view(ctx, os, p, e, d)
}

// redeployPrimary gives the primary the start script and queues it, so it pushes to the
// current standbys. Recreate: S3 requests fail for the few seconds of the restart.
func (m *Manager) redeployPrimary(ctx context.Context, os store.OrgStore, d *document, by string) error {
	svc, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		return err
	}
	if !slices.Equal(svc.Command, MemberCommand()) {
		svc.Command = MemberCommand()
		if err = os.UpdateService(ctx, svc); err != nil {
			return err
		}
	}
	return m.queueDeploy(ctx, os, d.ServiceID, d.SourceEnvironmentID, by)
}

func (m *Manager) queueDeploy(ctx context.Context, os store.OrgStore, serviceID, envID, by string) error {
	return m.queue(ctx, os, &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: serviceID, EnvironmentID: envID, Trigger: "config", Status: core.DeployQueued, CreatedBy: by, CreatedAt: m.now()})
}

// imageKeeper makes a redeploy run the live version instead of building the branch head.
type imageKeeper interface {
	KeepImage(ctx context.Context, os store.OrgStore, d *core.Deployment)
}

// queueRestart redeploys a bound application on the version it runs now: a failover changes its
// key, never its code.
func (m *Manager) queueRestart(ctx context.Context, os store.OrgStore, serviceID, envID string) error {
	dep := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: serviceID, EnvironmentID: envID, Trigger: "config", Status: core.DeployQueued, CreatedAt: m.now()}
	k, ok := m.Deploys.(imageKeeper)
	if !ok {
		return errors.New("storage failover: no orchestrator to keep the live version")
	}
	k.KeepImage(ctx, os, dep)
	return m.queue(ctx, os, dep)
}

func (m *Manager) queue(ctx context.Context, os store.OrgStore, dep *core.Deployment) error {
	if err := os.CreateDeployment(ctx, dep); err != nil {
		return err
	}
	if m.Deploys != nil {
		m.Deploys.Kick()
	}
	return nil
}

// peerEnv is the primary's push configuration: every live standby's internal address and its
// administrator key. Former primaries still catching up are left out until they are seeded.
func (m *Manager) peerEnv(ctx context.Context, os store.OrgStore, d *document) (map[string]string, []string, error) {
	env := map[string]string{}
	var redact []string
	i := 0
	for _, s := range d.Standbys {
		if !liveStandby(s) || i >= MaxStandbys {
			continue
		}
		svc, err := os.Service(ctx, s.ServiceID)
		if err != nil {
			continue
		}
		c, err := m.open(ctx, os.OrgID(), s.Admin)
		if err != nil {
			return nil, nil, err
		}
		n := strconv.Itoa(i)
		env["BERTH_S3_PEER_"+n+"_URL"] = "http://" + svc.Slug + ":9000"
		env["BERTH_S3_PEER_"+n+"_AK"] = c.AccessKey
		env["BERTH_S3_PEER_"+n+"_SK"] = c.SecretKey
		redact = append(redact, c.AccessKey, c.SecretKey)
		i++
	}
	return env, redact, nil
}

func standbyIndex(d *document, serviceID string) int {
	for i := range d.Standbys {
		if d.Standbys[i].ServiceID == serviceID {
			return i
		}
	}
	return -1
}

// settingsFingerprint covers what the panel writes to a standby's buckets.
func settingsFingerprint(d *document) string {
	type b struct {
		Name string
		BucketSettings
	}
	var bs []b
	for _, x := range d.Buckets {
		if !x.Retired {
			bs = append(bs, b{x.Name, x.BucketSettings})
		}
	}
	sort.Slice(bs, func(i, j int) bool { return bs[i].Name < bs[j].Name })
	raw, _ := json.Marshal(bs)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:8])
}

// revokeMembers removes standby keys of bindings that are no longer active. It also runs while
// storage is disabled: a standby can become the primary.
func (m *Manager) revokeMembers(ctx context.Context, os store.OrgStore, d *document) bool {
	changed := false
	clients := map[string]Client{}
	client := func(svcID string) Client {
		c, ok := clients[svcID]
		if !ok {
			if k := standbyIndex(d, svcID); k >= 0 {
				c, _ = m.localClient(ctx, os, svcID, d.SourceEnvironmentID, d.Standbys[k].Admin)
			}
			clients[svcID] = c
		}
		return c
	}
	for i := range d.Bindings {
		b := &d.Bindings[i]
		if b.Status == "active" || len(b.Members)+len(b.ReadMembers) == 0 {
			continue
		}
		for svcID, key := range b.Members {
			if standbyIndex(d, svcID) < 0 {
				delete(b.Members, svcID)
				changed = true
				continue
			}
			c := client(svcID)
			if c == nil {
				continue
			}
			cred, err := m.open(ctx, os.OrgID(), key)
			if err == nil && c.Revoke(ctx, b.User, b.Policy, cred.AccessKey) == nil {
				delete(b.Members, svcID)
				changed = true
			}
		}
		for svcID, key := range b.ReadMembers {
			if standbyIndex(d, svcID) < 0 {
				delete(b.ReadMembers, svcID)
				changed = true
				continue
			}
			c := client(svcID)
			if c == nil {
				continue
			}
			cred, err := m.open(ctx, os.OrgID(), key)
			if err == nil && c.Revoke(ctx, readUser(b), readPolicy(b), cred.AccessKey) == nil {
				delete(b.ReadMembers, svcID)
				changed = true
			}
		}
		b.ReadOK, b.Former = nil, nil // nothing of the binding is left to serve or to map
	}
	return changed
}

// prepareStandby writes buckets, their settings and the binding keys to a reachable standby.
func (m *Manager) prepareStandby(ctx context.Context, os store.OrgStore, d *document, s *standbyRecord, c Client) error {
	org := os.OrgID()
	if fp := settingsFingerprint(d); s.Applied != fp {
		for _, b := range d.Buckets {
			if b.Retired {
				continue
			}
			if err := c.CreateBucket(ctx, b.Name); err != nil {
				return err
			}
			if err := c.Settings(ctx, b.Name, b.BucketSettings); err != nil {
				return err
			}
		}
		s.Applied = fp
	}
	for i := range d.Bindings {
		r := &d.Bindings[i]
		if r.Status != "active" {
			continue
		}
		if _, ok := r.Members[s.ServiceID]; ok {
			continue
		}
		b, err := bucket(d, r.EnvironmentID, r.Bucket)
		if err != nil {
			continue
		}
		cred, err := c.Grant(ctx, r.User, r.Policy, b.Name, r.Permission)
		if err != nil {
			return err
		}
		key, err := m.seal(ctx, org, d.SourceEnvironmentID+"/binding/"+r.ID+"/"+s.ServiceID, cred)
		if err != nil {
			_ = c.Revoke(context.WithoutCancel(ctx), r.User, r.Policy, cred.AccessKey)
			return err
		}
		if r.Members == nil {
			r.Members = map[string]sealed{}
		}
		r.Members[s.ServiceID] = key
	}
	m.prepareReadKeys(ctx, os, d, s, c)
	return nil
}

// reconcileStandbys advances every standby one step; copies run in the background. Called
// with the project lock held and a verified primary client.
func (m *Manager) reconcileStandbys(ctx context.Context, org, project string, os store.OrgStore, d *document, primary Client) []func() {
	var jobs []func()
	m.ensurePrimaryReadKeys(ctx, org, d, primary)
	m.verifyPrimaryReadKeys(ctx, os, d)
	for i := range d.Standbys {
		s := &d.Standbys[i]
		key := org + "/" + project + "/standby/" + s.ServiceID
		m.mu.Lock()
		busy := m.syncing[key]
		m.mu.Unlock()
		if busy {
			continue
		}
		c, err := m.localClient(ctx, os, s.ServiceID, d.SourceEnvironmentID, s.Admin)
		if err == nil {
			err = c.Verify(ctx)
		}
		if err != nil {
			if s.Status == "ready" || s.Status == "seeding" {
				s.Status, s.Error = "failed", "The standby is unreachable."
			}
			continue
		}
		switch s.Status {
		case "offline":
			// The node came back before NodeReturned ran (a panel restart): restart it as a
			// standby first, so it stops pushing as the primary it was.
			if m.queueDeploy(ctx, os, s.ServiceID, d.SourceEnvironmentID, "") == nil {
				s.Status = "recovering"
			}
			continue
		case "recovering":
			if !m.redeployed(ctx, os, s.ServiceID, d.SourceEnvironmentID) {
				continue
			}
			buckets := bucketNames(d)
			var since time.Time
			if s.RecoverSince != nil {
				since = *s.RecoverSince
			}
			jobs = append(jobs, m.standbyJob(ctx, org, project, key, s.ServiceID, "recovering", func(ctx context.Context) error {
				// Writes the old primary accepted but never pushed: copy what the primary lacks,
				// never overwrite what it wrote since.
				for _, b := range buckets {
					if _, err := m.mirror(ctx, c, primary, b, false, since); err != nil && !notFoundBucket(err) {
						return err
					}
				}
				return nil
			}))
			continue
		}
		if err := m.prepareStandby(ctx, os, d, s, c); err != nil {
			s.Status, s.Error = "failed", "Bucket settings or keys could not be written to the standby."
			continue
		}
		if s.Status == "ready" && s.LastSyncAt != nil && m.now().Sub(*s.LastSyncAt) < standbyVerify {
			continue
		}
		if s.Status != "ready" {
			s.Status, s.Error = "seeding", ""
		}
		buckets := bucketNames(d)
		jobs = append(jobs, m.standbyJob(ctx, org, project, key, s.ServiceID, s.Status, func(ctx context.Context) error {
			for _, b := range buckets {
				if _, err := m.mirror(ctx, primary, c, b, true, time.Time{}); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	return jobs
}

func bucketNames(d *document) []string {
	var names []string
	for _, b := range d.Buckets {
		if !b.Retired {
			names = append(names, b.Name)
		}
	}
	return names
}

func notFoundBucket(err error) bool {
	return errors.Is(err, core.ErrNotFound) || notFoundObject(err)
}

// redeployed reports whether the service's newest deployment is live.
func (m *Manager) redeployed(ctx context.Context, os store.OrgStore, serviceID, envID string) bool {
	deps, err := os.Deployments(ctx, serviceID, envID, 1)
	return err == nil && len(deps) == 1 && deps[0].Status == core.DeployLive
}

// standbyJob marks the standby busy and returns the copy to run after the lock is released.
// The outcome is applied only if the standby is still in the state the copy started from.
func (m *Manager) standbyJob(ctx context.Context, org, project, key, serviceID, from string, copy func(context.Context) error) func() {
	m.mu.Lock()
	if m.syncing == nil {
		m.syncing = map[string]bool{}
	}
	m.syncing[key] = true
	m.mu.Unlock()
	return func() {
		defer func() { m.mu.Lock(); delete(m.syncing, key); m.mu.Unlock() }()
		cctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
		err := copy(cctx)
		cancel()
		unlock := m.lock(org, project)
		defer unlock()
		ctx := context.WithoutCancel(ctx)
		os := m.Store.Org(org)
		d, e := load(ctx, os, project)
		if e != nil {
			return
		}
		i := standbyIndex(d, serviceID)
		if i < 0 || d.Standbys[i].Status != from {
			return
		}
		s := &d.Standbys[i]
		if err != nil {
			if from == "ready" {
				s.Status = "failed"
			}
			s.Error = "Copying objects to the standby failed; it is retried."
			_ = m.save(ctx, os, project, d)
			return
		}
		now := m.now()
		s.Error = ""
		if from == "recovering" {
			// Its own unpushed writes are back on the primary: now bring it up to date, and
			// have the primary push to it again.
			s.Status, s.Recover, s.RecoverSince = "seeding", false, nil
			if m.save(ctx, os, project, d) == nil {
				_ = m.redeployPrimary(ctx, os, d, "")
			}
			return
		}
		s.Status, s.LastSyncAt = "ready", &now
		if m.save(ctx, os, project, d) == nil && s.Read {
			m.pushProject(ctx, os, project) // a read standby that is ready serves reads
		}
	}
}

// recoverMargin is how far before a lost node's last contact its unpushed writes are looked for.
const recoverMargin = 10 * time.Minute

// mirror copies source objects the target lacks (or holds differently, with overwrite). A
// non-zero since skips objects last modified before it. Deletions are not mirrored.
func (m *Manager) mirror(ctx context.Context, source, target Client, bucketName string, overwrite bool, since time.Time) (int64, error) {
	mode := mirrorMissing
	if overwrite {
		mode = mirrorDiffer
	}
	var st passStats
	err := m.mirrorBucket(ctx, source, target, bucketName, mode, since, &st)
	return st.copied.Load(), err
}

// NodeOffline promotes a ready standby of every storage whose primary is on the node, once the
// node has stayed offline past the grace period. The storage hostnames move to the standby,
// and bound applications are redeployed with their keys on it. Idempotent: a storage whose
// primary is elsewhere is left alone.
func (m *Manager) NodeOffline(ctx context.Context, nodeID string) error {
	rows, err := m.Store.System().ObjectStorages(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, row := range rows {
		if err := m.failover(ctx, row.OrgID, row.ProjectID, nodeID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) failover(ctx context.Context, org, project, nodeID string) error {
	unlock := m.lock(org, project)
	defer unlock()
	os := m.Store.Org(org)
	p, err := os.Project(ctx, project)
	if err != nil || p.Deleting {
		return nil
	}
	d, err := load(ctx, os, project)
	if err != nil {
		return err
	}
	if d.Enabled && d.Cluster != nil {
		return m.clusterNodeState(ctx, os, project, d, nodeID, true)
	}
	if !d.Enabled || d.Mode != "managed" || len(d.Standbys) == 0 {
		return nil
	}
	if node, _ := os.VolumeNode(ctx, d.ServiceID, d.SourceEnvironmentID); node != nodeID {
		return nil
	}
	n, err := m.Store.System().Node(ctx, nodeID)
	if err != nil || n.Status != core.NodeOffline {
		return err
	}
	// The most recently verified ready standby that answers.
	order := make([]int, 0, len(d.Standbys))
	for i, s := range d.Standbys {
		if s.Status == "ready" {
			order = append(order, i)
		}
	}
	sort.SliceStable(order, func(a, b int) bool {
		x, y := d.Standbys[order[a]].LastSyncAt, d.Standbys[order[b]].LastSyncAt
		return x != nil && (y == nil || x.After(*y))
	})
	pick := -1
	var c Client
	for _, i := range order {
		cl, err := m.localClient(ctx, os, d.Standbys[i].ServiceID, d.SourceEnvironmentID, d.Standbys[i].Admin)
		if err == nil && cl.Verify(ctx) == nil {
			pick, c = i, cl
			break
		}
	}
	if pick < 0 {
		return nil // nothing ready to take over; the storage waits for its node
	}
	next := d.Standbys[pick]
	// Push runs every second; the margin also covers a backlog and clock skew between the node
	// and the panel.
	lost := n.LastSeen
	if lost.IsZero() {
		lost = m.now()
	}
	since := lost.Add(-recoverMargin)
	old := standbyRecord{ServiceID: d.ServiceID, NodeID: nodeID, Admin: d.Admin, Status: "offline", Recover: true, RecoverSince: &since, Applied: next.Applied}
	// Every active binding needs a key on the new primary before the swap.
	for i := range d.Bindings {
		r := &d.Bindings[i]
		if r.Status != "active" {
			continue
		}
		if _, ok := r.Members[next.ServiceID]; ok {
			continue
		}
		b, err := bucket(d, r.EnvironmentID, r.Bucket)
		if err != nil {
			continue
		}
		cred, err := c.Grant(ctx, r.User, r.Policy, b.Name, r.Permission)
		if err != nil {
			return upstreamError(err)
		}
		key, err := m.seal(ctx, org, d.SourceEnvironmentID+"/binding/"+r.ID+"/"+next.ServiceID, cred)
		if err != nil {
			return err
		}
		if r.Members == nil {
			r.Members = map[string]sealed{}
		}
		r.Members[next.ServiceID] = key
	}
	// Applications that use the read gateway hold a read key on the primary; the new primary
	// needs one before the swap too.
	for i := range d.Bindings {
		r := &d.Bindings[i]
		if r.Status != "active" || r.ReadKey == nil {
			continue
		}
		if _, ok := r.ReadMembers[next.ServiceID]; ok {
			continue
		}
		key, err := m.grantRead(ctx, org, d, r, c, next.ServiceID)
		if err != nil {
			return err
		}
		if r.ReadMembers == nil {
			r.ReadMembers = map[string]sealed{}
		}
		r.ReadMembers[next.ServiceID] = key
		r.setReadVerified(next.ServiceID, false)
	}
	oldID := d.ServiceID
	var redeploy [][2]string
	for i := range d.Bindings {
		r := &d.Bindings[i]
		if r.Status != "active" {
			continue
		}
		r.Members[oldID] = r.Secret
		r.Secret = r.Members[next.ServiceID]
		delete(r.Members, next.ServiceID)
		// Applications deployed before may hold the old key: the gateways keep recognizing it and
		// sign for the new primary (WP4c). The read key moves the same way.
		if !slices.Contains(r.Former, oldID) {
			r.Former = append(r.Former, oldID)
		}
		if r.ReadKey != nil {
			if r.ReadMembers == nil {
				r.ReadMembers = map[string]sealed{}
			}
			r.ReadMembers[oldID] = *r.ReadKey
			rk := r.ReadMembers[next.ServiceID]
			r.ReadKey = &rk
			delete(r.ReadMembers, next.ServiceID)
		}
		redeploy = append(redeploy, [2]string{r.ServiceID, r.EnvironmentID})
	}
	d.ServiceID, d.Admin = next.ServiceID, next.Admin
	d.Standbys = append(append(d.Standbys[:pick:pick], d.Standbys[pick+1:]...), old)
	d.LastFailover = &Failover{At: m.now(), FromNode: nodeID, ToNode: next.NodeID}
	err = m.Store.Tx(ctx, func(tx store.Store) error {
		tos := tx.Org(org)
		domains, err := tos.Domains(ctx, oldID, d.SourceEnvironmentID)
		if err != nil {
			return err
		}
		for _, dom := range domains {
			dom.ServiceID = next.ServiceID
			if err := tos.UpdateDomain(ctx, &dom); err != nil {
				return err
			}
		}
		if err := m.save(ctx, tos, project, d); err != nil {
			return err
		}
		return audit.Record(ctx, tos, "", "storage.failover", audit.Target("project", project), map[string]any{"from_node": nodeID, "to_node": next.NodeID})
	})
	if err != nil {
		return err
	}
	if m.Routes != nil {
		_ = m.Routes.RefreshRoutes(ctx)
	}
	m.pushProject(ctx, os, project) // the gateways follow the new primary
	// Bound applications restart with their key on the new primary, keeping their image.
	errs := []error{m.redeployPrimary(ctx, os, d, "")}
	for _, x := range redeploy {
		if e, err := os.Environment(ctx, x[1]); err != nil || e.Status.RemovesData() || !m.redeployed(ctx, os, x[0], x[1]) {
			continue
		}
		errs = append(errs, m.queueRestart(ctx, os, x[0], x[1]))
	}
	return errors.Join(errs...)
}

// NodeReturned restarts a former primary on the reconnected node as a standby, so it stops
// pushing as the primary it was; reconcile then copies back what it never pushed.
func (m *Manager) NodeReturned(ctx context.Context, nodeID string) {
	rows, err := m.Store.System().ObjectStorages(ctx)
	if err != nil {
		return
	}
	for _, row := range rows {
		func() {
			unlock := m.lock(row.OrgID, row.ProjectID)
			defer unlock()
			os := m.Store.Org(row.OrgID)
			d, err := load(ctx, os, row.ProjectID)
			if err != nil {
				return
			}
			if d.Enabled && d.Cluster != nil {
				_ = m.clusterNodeState(ctx, os, row.ProjectID, d, nodeID, false)
				return
			}
			changed := false
			for i := range d.Standbys {
				s := &d.Standbys[i]
				if s.NodeID == nodeID && s.Status == "offline" && m.queueDeploy(ctx, os, s.ServiceID, d.SourceEnvironmentID, "") == nil {
					s.Status = "recovering"
					changed = true
				}
			}
			if changed {
				_ = m.save(ctx, os, row.ProjectID, d)
			}
		}()
	}
}

func (m *Manager) standbyViews(ctx context.Context, d *document) []Standby {
	out := []Standby{}
	names := map[string]string{}
	if nodes, err := m.Store.System().ListNodes(ctx); err == nil {
		for _, n := range nodes {
			names[n.ID] = n.Name
		}
	}
	for _, s := range d.Standbys {
		v := Standby{NodeID: s.NodeID, NodeName: names[s.NodeID], Status: s.Status, Error: s.Error, LastSyncAt: s.LastSyncAt, Read: s.Read, ReadStatus: readStatus(d, s)}
		if v.ReadStatus == "failed" {
			v.ReadError = s.ReadError // fixed texts, never a key
		}
		out = append(out, v)
	}
	return out
}
