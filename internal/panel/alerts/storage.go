package alerts

import (
	"context"
	"strings"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// Object storage cluster alerts (docs/proposals/multi-node-object-storage.md §5). The facts come
// from the storage manager's own reconcile loop (objectstorage.Manager.Health, wired in
// cmd/berth-panel); this file turns them into incidents. Every kind but the member ones has one
// target per cluster, and the member ones one per member. All six are org-wide, so a cluster is
// only ever judged against its own org's rules and shown to its own org.
//
// The rule's window is a grace period for all of them: the condition must have held that long
// (measured from the first evaluation that saw it) before it fires. While it holds but the window
// has not run out, an open incident neither resolves nor repeats (a restart of the panel forgets
// when a condition began, and must not close what is still true).

// StorageMember is one joined member of a cluster.
type StorageMember struct {
	ServiceID string
	NodeID    string
	NodeName  string
	// Down: its node is offline, or it does not answer or is not a voter.
	Down bool
	// DiskFreePct is the free share of the member's filesystem; negative while unknown.
	DiskFreePct float64
}

// StorageHealth is one project's cluster.
type StorageHealth struct {
	ProjectID string
	// Stale: the storage manager has not refreshed it lately; nothing can be concluded.
	Stale bool
	// Forming: the cluster is being created.
	Forming bool
	Joined  int
	// Live and Quorum: members that answer, and the majority of Joined.
	Live, Quorum int
	HasLeader    bool
	// Unrecoverable counts objects the repair scans found with no copy left; RepairKnown is false
	// until a scan completed.
	RepairKnown   bool
	Unrecoverable int
	Replicas      int
	ObjectBytes   int64
	// Amplification is stored bytes over object bytes; 0 while unknown.
	Amplification float64
	Members       []StorageMember
}

// minAmplificationBytes: below it the ratio is dominated by metadata and Raft files, not copies.
const minAmplificationBytes = 1 << 30

// storageKinds are the kinds this file evaluates.
var storageKinds = []string{KindStorageMemberOffline, KindStorageNoQuorum, KindStorageNoLeader, KindStorageRepair, KindStorageDisk, KindStorageAmplification}

func isStorageKind(kind string) bool {
	for _, k := range storageKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// held tells whether a condition has lasted w. It tracks when each (org, kind, target) condition
// began; an inactive one is forgotten.
func (m *Manager) held(key string, active bool, now time.Time, w time.Duration, touched map[string]bool) (firing, pending bool) {
	touched[key] = true
	m.mu.Lock()
	defer m.mu.Unlock()
	if !active {
		delete(m.since, key)
		return false, false
	}
	at, ok := m.since[key]
	if !ok {
		at = now
		m.since[key] = at
	}
	if now.Sub(at) >= w {
		return true, false
	}
	return false, true
}

// forgetSince drops the begin times of an org's targets that were not evaluated this round.
func (m *Manager) forgetSince(orgID string, touched map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.since {
		if strings.HasPrefix(k, orgID+"|") && !touched[k] {
			delete(m.since, k)
		}
	}
}

// observeStorage evaluates the org's storage clusters. open are the org's open incidents: while
// the storage manager has not completed a pass since the panel started, absence says nothing, so
// each open storage incident is kept as it is.
func (m *Manager) observeStorage(ctx context.Context, os store.OrgStore, orgID string, rules []store.AlertRule, open []store.AlertIncident, now time.Time) []observation {
	if m.cfg.Storage == nil {
		return nil
	}
	clusters, ready := m.cfg.Storage(ctx, orgID)
	var out []observation
	touched := map[string]bool{}
	seen := map[string]bool{}
	names := map[string]string{}
	projectName := func(id string) string {
		n, ok := names[id]
		if !ok {
			if p, err := os.Project(ctx, id); err == nil {
				n = p.Name
			}
			names[id] = n
		}
		if n == "" {
			n = id
		}
		return n
	}
	for _, h := range clusters {
		pname := projectName(h.ProjectID)
		cluster := &target{key: "storage:" + h.ProjectID, name: pname, projectID: h.ProjectID, project: pname}
		add := func(kind string, t *target, active bool, value float64, extra func(*observation)) {
			seen[kind+"|"+t.key] = true
			o := observation{kind: kind, t: t, rule: resolve(rules, kind, t), value: value}
			if o.rule == nil || !o.rule.Enabled {
				out = append(out, o)
				return
			}
			if h.Stale || h.Forming {
				o.unknown = true
				out = append(out, o)
				return
			}
			firing, pending := m.held(orgID+"|"+kind+"|"+t.key, active, now, window(o.rule), touched)
			o.firing, o.unknown = firing, pending
			if extra != nil {
				extra(&o)
			}
			out = append(out, o)
		}
		majorityLost := h.Joined > 0 && h.Live < h.Quorum
		cluster.replicas = h.Replicas
		add(KindStorageNoQuorum, cluster, majorityLost, float64(h.Live), func(o *observation) {
			if o.rule != nil { // the message names the majority the cluster needs
				r := *o.rule
				r.Threshold = float64(h.Quorum)
				o.rule = &r
			}
		})
		// Without a majority there is no leader by construction: that is the quorum alert, not a
		// second one.
		add(KindStorageNoLeader, cluster, h.Joined > 0 && !majorityLost && !h.HasLeader, 0, nil)
		add(KindStorageRepair, cluster, h.RepairKnown && h.Unrecoverable > 0, float64(h.Unrecoverable), nil)
		amp := h.Amplification > 0 && h.ObjectBytes >= minAmplificationBytes && h.Replicas > 0
		if r := resolve(rules, KindStorageAmplification, cluster); r != nil {
			amp = amp && h.Amplification > float64(h.Replicas)*(1+r.Threshold/100)
		}
		add(KindStorageAmplification, cluster, amp, h.Amplification, nil)
		for _, mem := range h.Members {
			name := mem.NodeName
			if name == "" {
				name = mem.NodeID
			}
			t := &target{key: "storage-member:" + h.ProjectID + ":" + mem.ServiceID, name: pname + " / " + name, projectID: h.ProjectID, project: pname,
				nodeID: mem.NodeID, nodeName: name}
			add(KindStorageMemberOffline, t, mem.Down, 0, nil)
			low := false
			if r := resolve(rules, KindStorageDisk, t); r != nil {
				low = mem.DiskFreePct >= 0 && !mem.Down && mem.DiskFreePct < r.Threshold
			}
			add(KindStorageDisk, t, low, max(mem.DiskFreePct, 0), nil)
		}
	}
	if !ready {
		for _, inc := range open {
			k := inc.Kind + "|" + inc.TargetKey
			if !isStorageKind(inc.Kind) || seen[k] {
				continue
			}
			t := &target{key: inc.TargetKey, name: inc.TargetName, projectID: inc.ProjectID, nodeID: inc.NodeID}
			out = append(out, observation{kind: inc.Kind, t: t, rule: resolve(rules, inc.Kind, t), unknown: true, value: inc.Value})
		}
	}
	m.forgetSince(orgID, touched)
	return out
}
