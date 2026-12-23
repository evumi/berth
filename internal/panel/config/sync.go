package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// FlagsSource supplies an environment's feature-flag ruleset (panel/flags.ProjectService).
type FlagsSource interface {
	EnvFlags(ctx context.Context, orgID, projectID, envID string) (version int64, digest string, doc []byte, err error)
}

// KVSource is the kv part of an environment's entry (capabilities.Manager.EnvKV): nil when kv
// is off for the project.
type KVSource interface {
	EnvKV(ctx context.Context, orgID, projectID, envID string) (*agentpb.EnvKV, error)
}

// QueuesSource is the queues part of an environment's entry (capabilities.Manager.EnvQueues):
// nil when queues and alarms are off for the project.
type QueuesSource interface {
	EnvQueues(ctx context.Context, orgID, projectID, envID string) (*agentpb.EnvQueues, error)
}

// D2Source is the libSQL part of an environment's entry (d2.Manager.EnvD2).
type D2Source interface {
	EnvD2(ctx context.Context, orgID, projectID, envID string) (*agentpb.EnvD2, error)
}

// Node is what an entry depends on besides the environment: the node it is built for. The
// per-node parts of an entry (the D2 backend, the KV and queue cells) are chosen from it, so
// two nodes of one environment may get different backends.
type Node struct {
	ID string
	// Region is the node's region label ("": none).
	Region string
	// RegionalCells: its agent understands the per-node KV and queue cells (Hello.regional_cells).
	// False: it is sent the project's home cell, as before cells existed.
	RegionalCells bool
}

// NodeD2Source is a D2Source that also routes per node (d2.Manager.EnvD2On): the environment's
// database backend is the one nearest the node (a replica on it, else in its region). The syncer
// uses it when the source has it.
type NodeD2Source interface {
	EnvD2On(ctx context.Context, orgID, projectID, envID, nodeID string) (*agentpb.EnvD2, error)
}

// NodeKVSource is a KVSource that picks the Valkey cell per node (capabilities.Manager.EnvKVOn)
// and adds the read-only endpoint. It is used for nodes whose agent has Node.RegionalCells.
type NodeKVSource interface {
	EnvKVOn(ctx context.Context, orgID, projectID, envID string, n Node) (*agentpb.EnvKV, error)
}

// NodeQueuesSource is a QueuesSource that picks the node's cell and lists the others
// (capabilities.Manager.EnvQueuesOn).
type NodeQueuesSource interface {
	EnvQueuesOn(ctx context.Context, orgID, projectID, envID string, n Node) (*agentpb.EnvQueues, error)
}

// DatabasesSource is the shared preview database part of an environment's entry
// (databases.Manager.EnvDatabases): only pull request previews get entries.
type DatabasesSource interface {
	EnvDatabases(ctx context.Context, orgID, projectID, envID string) ([]*agentpb.EnvDatabase, error)
}

// StorageSource lists the object storage members an environment's applications reach through
// the agent's S3 gateway (objectstorage.Manager.EnvStorageMembers), in the panel's order of
// preference and with each member's node and region. bound is false when the environment has no
// storage binding. A single storage service and a cluster look the same from here.
type StorageSource interface {
	EnvStorageMembers(ctx context.Context, orgID, projectID, envID string) (members []*agentpb.EnvStorageMember, bound bool, err error)
}

// StorageKeySource is what a StorageSource may also offer: the keys the gateway signs with (the
// source's own for a failover, a read standby's for the read port) and the read port. Optional so
// a source without read standbys or key mapping stays a plain member list.
type StorageKeySource interface {
	EnvStorageKeys(ctx context.Context, orgID, projectID, envID string) (bindings []*agentpb.EnvStorageBinding, readPort int32, err error)
}

type Sender interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

// Syncer keeps each agent's config cache equal to the documents (and token hashes) of the
// environments that have live instances on its node, and nothing else. It pushes on Hello (a
// full sync), on every change (the nodes hosting that environment), before an instance starts
// (Agents), and every Resync to drop environments that left a node. Pushes to one node are
// serialized and built from the store inside that node's lock, so they apply in order.
type Syncer struct {
	Store  store.Store
	Sender Sender
	Log    *slog.Logger
	// Resync is the period of the full reconcile (default 1 min); PushTimeout bounds one push
	// (default 30 s); BatchBytes bounds the documents in one message (default 3 MB, under the
	// agent's 4 MB gRPC receive limit).
	Resync      time.Duration
	PushTimeout time.Duration
	BatchBytes  int
	// Flags adds the environment's feature-flag ruleset (panel/flags.ProjectService); nil: none.
	Flags FlagsSource
	// KV adds the project KV entry (capabilities.Manager); nil: none.
	KV KVSource
	// Queues adds the queues entry (capabilities.Manager); nil: none.
	Queues QueuesSource
	D2     D2Source
	// Databases adds the shared preview database gateways (databases.Manager); nil: none.
	Databases DatabasesSource
	// Storage adds the S3 gateway's members (objectstorage.Manager); nil: none. S3Gateway says
	// whether a node's agent runs the gateway (Hello.s3_gateway); other nodes get no entry.
	Storage   StorageSource
	S3Gateway func(nodeID string) bool
	// S3Keys says whether a node's gateway serves the read port and signs for the member it goes
	// to (Hello.s3_keys); other nodes are sent neither read standbys nor keys.
	S3Keys func(nodeID string) bool

	mu        sync.Mutex
	supported map[string]bool              // node -> its agent serves config (Hello)
	regional  map[string]bool              // node -> its agent understands regional cells (Hello)
	sent      map[string]map[string]string // node -> env -> fingerprint the agent acknowledged
	// gen counts a node's connections and losses: a sync that began before one must not record
	// what it sent as the state of the agent after it.
	gen   map[string]uint64
	locks map[string]chan struct{}
	bg    sync.WaitGroup // background pushes (tests wait for them)
}

func (s *Syncer) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func (s *Syncer) init() {
	if s.supported == nil {
		s.supported, s.sent, s.locks = map[string]bool{}, map[string]map[string]string{}, map[string]chan struct{}{}
		s.regional = map[string]bool{}
		s.gen = map[string]uint64{}
	}
}

func (s *Syncer) timeout() time.Duration {
	if s.PushTimeout > 0 {
		return s.PushTimeout
	}
	return 30 * time.Second
}

// NodeConnected records whether the node's agent serves config (Hello.config) and sends it a
// full sync: a reconnected agent may have restarted with an empty cache.
func (s *Syncer) NodeConnected(nodeID string, serves bool) { s.NodeHello(nodeID, serves, false) }

// NodeHello is NodeConnected for an agent that also says whether it understands regional Valkey
// cells (Hello.regional_cells): the others are sent the home cell only.
func (s *Syncer) NodeHello(nodeID string, serves, regionalCells bool) {
	s.mu.Lock()
	s.init()
	s.supported[nodeID] = serves
	s.regional[nodeID] = regionalCells
	delete(s.sent, nodeID)
	s.gen[nodeID]++
	s.mu.Unlock()
	if !serves {
		return
	}
	s.bg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*s.timeout())
		defer cancel()
		if err := s.SyncNode(ctx, nodeID); err != nil {
			s.log().Warn("config sync after connect", "node", nodeID, "err", err)
		}
	})
}

// NodeGone forgets the node.
func (s *Syncer) NodeGone(nodeID string) {
	s.mu.Lock()
	s.init()
	delete(s.supported, nodeID)
	delete(s.regional, nodeID)
	delete(s.sent, nodeID)
	s.gen[nodeID]++
	s.mu.Unlock()
}

// node is what entries for nodeID depend on. An unknown node has no region.
func (s *Syncer) node(ctx context.Context, nodeID string) Node {
	s.mu.Lock()
	s.init()
	n := Node{ID: nodeID, RegionalCells: s.regional[nodeID]}
	s.mu.Unlock()
	if nd, err := s.Store.System().Node(ctx, nodeID); err == nil {
		n.Region = nd.Region
	} else {
		s.log().Debug("config: node region", "node", nodeID, "err", err)
	}
	return n
}

// EnvChanged pushes the environment to every node that hosts it or still caches it.
func (s *Syncer) EnvChanged(orgID, envID string) {
	s.bg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*s.timeout())
		defer cancel()
		hosting, err := s.hosting(ctx)
		if err != nil {
			s.log().Warn("config push", "environment", envID, "err", err)
			return
		}
		s.mu.Lock()
		s.init()
		var nodes []string
		for n, ok := range s.supported {
			if !ok {
				continue
			}
			_, has := s.sent[n][envID]
			if _, hosts := hosting[n][envID]; hosts || has {
				nodes = append(nodes, n)
			}
		}
		s.mu.Unlock()
		sort.Strings(nodes)
		for _, n := range nodes {
			if err := s.pushEnv(ctx, n, orgID, envID, hosting[n]); err != nil {
				s.log().Warn("config push", "node", n, "environment", envID, "err", err)
			}
		}
	})
}

// NodeRelabeled pushes right away what a changed region label of a node changes, instead of at
// the next full reconcile: the entries of that node (its Valkey cell and read members are chosen
// by region) first, then those of the other connected nodes, whose consumers, Valkey members and
// fallback order may be placed by the label too (queue routing to the nearest consumer, nearest
// read member). Every entry carries a fingerprint, so a node whose entries come out the same gets
// no message at all; the pushes are serialized per node like any other.
func (s *Syncer) NodeRelabeled(nodeID string) {
	s.bg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*s.timeout())
		defer cancel()
		s.mu.Lock()
		s.init()
		var nodes []string
		for n, ok := range s.supported {
			if ok && n != nodeID {
				nodes = append(nodes, n)
			}
		}
		own := s.supported[nodeID]
		s.mu.Unlock()
		sort.Strings(nodes)
		if own {
			nodes = append([]string{nodeID}, nodes...)
		}
		for _, n := range nodes {
			if err := s.SyncNode(ctx, n); err != nil && ctx.Err() == nil {
				s.log().Warn("config sync after node relabel", "node", n, "relabeled", nodeID, "err", err)
			}
		}
	})
}

// EnsureEnv makes sure the node has the environment's current config before an instance of
// it starts there (the instance row exists by then, so the next full sync keeps it).
func (s *Syncer) EnsureEnv(ctx context.Context, nodeID, orgID, envID string) error {
	s.mu.Lock()
	s.init()
	ok := s.supported[nodeID]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	return s.pushEnv(ctx, nodeID, orgID, envID, map[string]string{envID: orgID})
}

// Run reconciles every connected node every Resync until ctx ends.
func (s *Syncer) Run(ctx context.Context) error {
	every := s.Resync
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		s.mu.Lock()
		s.init()
		var nodes []string
		for n, ok := range s.supported {
			if ok {
				nodes = append(nodes, n)
			}
		}
		s.mu.Unlock()
		sort.Strings(nodes)
		for _, n := range nodes {
			if err := s.SyncNode(ctx, n); err != nil && ctx.Err() == nil {
				s.log().Warn("config sync", "node", n, "err", err)
			}
		}
	}
}

func (s *Syncer) lock(ctx context.Context, nodeID string) (func(), error) {
	s.mu.Lock()
	s.init()
	ch := s.locks[nodeID]
	if ch == nil {
		ch = make(chan struct{}, 1)
		s.locks[nodeID] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// hosting maps node -> environment -> org for every live instance.
func (s *Syncer) hosting(ctx context.Context) (map[string]map[string]string, error) {
	insts, err := s.Store.System().AllLiveInstances(ctx)
	if err != nil {
		return nil, fmt.Errorf("load instances: %w", err)
	}
	out := map[string]map[string]string{}
	for _, i := range insts {
		if i.NodeID == "" {
			continue
		}
		if out[i.NodeID] == nil {
			out[i.NodeID] = map[string]string{}
		}
		out[i.NodeID][i.EnvironmentID] = i.OrgID
	}
	return out, nil
}

// entry builds an environment's cache entry for node n from the store (rule 2: through its org).
// nil, nil: the environment is gone or closed, so no node should keep it. The parts that depend
// on the node (the KV and queue cells, the D2 backend) are chosen here and the fingerprint
// covers the choice and the node's region, so a node changing region, or a cell coming up or
// going away, pushes the entry again.
func (s *Syncer) entry(ctx context.Context, orgID, envID string, n Node) (*agentpb.EnvConfig, string, error) {
	os := s.Store.Org(orgID)
	e, err := os.Environment(ctx, envID)
	if errors.Is(err, core.ErrNotFound) || (err == nil && e.Status.RemovesData()) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	d, err := os.ConfigDocument(ctx, envID)
	if errors.Is(err, core.ErrNotFound) {
		d, err = empty(envID), nil
	}
	if err != nil {
		return nil, "", err
	}
	ec := &agentpb.EnvConfig{OrgId: orgID, ProjectId: e.ProjectID, EnvId: e.ID, Network: "berth-" + strings.ToLower(e.ID),
		Version: d.Version, Digest: d.Digest, Document: d.Document}
	fp := []string{d.Digest, strconv.FormatInt(d.Version, 10)}
	if s.Flags != nil {
		fv, fd, fdoc, err := s.Flags.EnvFlags(ctx, orgID, e.ProjectID, e.ID)
		if err != nil {
			return nil, "", err
		}
		ec.FlagsVersion = fv
		ec.FlagsDigest = fd
		ec.FlagsDocument = fdoc
		fp = append(fp, "flags", fd, strconv.FormatInt(fv, 10))
	}
	t, err := os.ConfigToken(ctx, envID)
	switch {
	case err == nil:
		ec.Tokens = append(ec.Tokens, &agentpb.ConfigTokenHash{Sha256: t.Hash})
		fp = append(fp, hex.EncodeToString(t.Hash))
		if len(t.PrevHash) > 0 && t.PrevValidUntil.After(time.Now()) {
			ec.Tokens = append(ec.Tokens, &agentpb.ConfigTokenHash{Sha256: t.PrevHash, ExpiresUnix: t.PrevValidUntil.Unix()})
			fp = append(fp, hex.EncodeToString(t.PrevHash), strconv.FormatInt(t.PrevValidUntil.Unix(), 10))
		}
	case !errors.Is(err, core.ErrNotFound):
		return nil, "", err
	}
	if s.KV != nil {
		var kv *agentpb.EnvKV
		nk, perNode := s.KV.(NodeKVSource)
		if perNode && n.RegionalCells {
			kv, err = nk.EnvKVOn(ctx, orgID, e.ProjectID, e.ID, n)
		} else {
			kv, err = s.KV.EnvKV(ctx, orgID, e.ProjectID, e.ID)
		}
		if err != nil {
			return nil, "", err
		}
		if kv != nil {
			ec.Kv = kv
			sum := sha256.Sum256([]byte(kv.GetPassword()))
			fp = append(fp, "kv", kv.GetBackend(), kv.GetUser(), hex.EncodeToString(sum[:8]))
			if perNode && n.RegionalCells {
				// The cell, the read members and the node's region (the entry is for this region).
				b, err := proto.MarshalOptions{Deterministic: true}.Marshal(kv)
				if err != nil {
					return nil, "", err
				}
				sum := sha256.Sum256(b)
				fp = append(fp, "kvcell", n.Region, kv.GetCellRegion(), hex.EncodeToString(sum[:12]))
			}
		}
	}
	if s.Queues != nil {
		var q *agentpb.EnvQueues
		nq, perNode := s.Queues.(NodeQueuesSource)
		if perNode && n.RegionalCells {
			q, err = nq.EnvQueuesOn(ctx, orgID, e.ProjectID, e.ID, n)
		} else {
			q, err = s.Queues.EnvQueues(ctx, orgID, e.ProjectID, e.ID)
		}
		if err != nil {
			return nil, "", err
		}
		if q != nil {
			ec.Queues = q
			b, err := proto.MarshalOptions{Deterministic: true}.Marshal(q)
			if err != nil {
				return nil, "", err
			}
			sum := sha256.Sum256(b)
			fp = append(fp, "queues", hex.EncodeToString(sum[:12]))
		}
	}
	if s.D2 != nil {
		ec.D2, err = s.D2.EnvD2(ctx, orgID, e.ProjectID, e.ID)
		if err != nil {
			return nil, "", err
		}
		fp = append(fp, "d2", ec.D2.GetBackend(), ec.D2.GetNodeId(), ec.D2.GetResourceEnvironmentId())
		if nd, ok := s.D2.(NodeD2Source); ok && ec.D2 != nil {
			d, err := nd.EnvD2On(ctx, orgID, e.ProjectID, e.ID, n.ID)
			if err != nil {
				return nil, "", err
			}
			if d != nil && (d.GetBackend() != ec.D2.GetBackend() || d.GetNodeId() != ec.D2.GetNodeId()) {
				ec.D2 = d
				fp = append(fp, "d2node", d.GetBackend(), d.GetNodeId())
			}
		}
	}
	if s.Databases != nil {
		dbs, err := s.Databases.EnvDatabases(ctx, orgID, e.ProjectID, e.ID)
		if err != nil {
			return nil, "", err
		}
		if len(dbs) > 0 {
			ec.Databases = dbs
			b, err := proto.MarshalOptions{Deterministic: true}.Marshal(&agentpb.EnvConfig{Databases: dbs})
			if err != nil {
				return nil, "", err
			}
			sum := sha256.Sum256(b)
			fp = append(fp, "databases", hex.EncodeToString(sum[:12]))
		}
	}
	if s.Storage != nil {
		members, bound, err := s.Storage.EnvStorageMembers(ctx, orgID, e.ProjectID, e.ID)
		if err != nil {
			return nil, "", err
		}
		if bound {
			ec.Storage = &agentpb.EnvStorage{Members: members, GatewayPort: core.S3GatewayPort}
			if ks, ok := s.Storage.(StorageKeySource); ok {
				bs, readPort, err := ks.EnvStorageKeys(ctx, orgID, e.ProjectID, e.ID)
				if err != nil {
					return nil, "", err
				}
				ec.Storage.Bindings, ec.Storage.ReadPort = bs, readPort
			}
		}
	}
	// The S3 gateway's members, ordered for this node (and none for an agent without the gateway).
	return s.storageForNode(ctx, ec, strings.Join(fp, "|"), n.ID)
}

// pushEnv brings one environment on one node up to date: upsert while the node hosts it (per
// hosting), remove otherwise.
func (s *Syncer) pushEnv(ctx context.Context, nodeID, orgID, envID string, hosting map[string]string) error {
	unlock, err := s.lock(ctx, nodeID)
	if err != nil {
		return err
	}
	defer unlock()
	_, hosts := hosting[envID]
	var ec *agentpb.EnvConfig
	var fp string
	if hosts {
		if ec, fp, err = s.entry(ctx, orgID, envID, s.node(ctx, nodeID)); err != nil {
			return err
		}
	}
	s.mu.Lock()
	have, cached := s.sent[nodeID][envID]
	fresh := s.sent[nodeID] == nil
	s.mu.Unlock()
	msg := &agentpb.SetConfig{}
	switch {
	case ec != nil && cached && have == fp:
		return nil
	case ec != nil:
		msg.Upsert = []*agentpb.EnvConfig{ec}
	case cached || fresh:
		msg.RemoveEnvIds = []string{envID}
	default:
		return nil
	}
	if err := s.send(ctx, nodeID, msg); err != nil {
		return err
	}
	s.mu.Lock()
	if s.sent[nodeID] == nil {
		// The node's state is unknown until a full sync (SyncNode) prunes it; record nothing.
		s.mu.Unlock()
		return nil
	}
	if ec != nil {
		s.sent[nodeID][envID] = fp
	} else {
		delete(s.sent[nodeID], envID)
	}
	s.mu.Unlock()
	return nil
}

// storageForNode gives the node its own view of the S3 gateway's members: this node's member
// first, then the members in its region, then the rest, each group in the panel's order. A node
// whose agent does not run the gateway gets no entry (and its applications no internal
// endpoint). The fingerprint follows the order, so a member change or a node changing region
// pushes the entry again, and two nodes of one environment may be sent different lists.
func (s *Syncer) storageForNode(ctx context.Context, ec *agentpb.EnvConfig, fp, nodeID string) (*agentpb.EnvConfig, string, error) {
	if ec == nil || ec.Storage == nil {
		return ec, fp, nil
	}
	cp := proto.Clone(ec).(*agentpb.EnvConfig)
	if s.S3Gateway == nil || !s.S3Gateway(nodeID) {
		cp.Storage = nil
		return cp, fp, nil
	}
	if s.S3Keys == nil || !s.S3Keys(nodeID) {
		// An agent that predates the read port would forward writes to a read standby.
		cp.Storage.ReadPort, cp.Storage.Bindings = 0, nil
		cp.Storage.Members = slices.DeleteFunc(cp.Storage.Members, func(m *agentpb.EnvStorageMember) bool { return m.GetReadOnly() })
	}
	region := ""
	if n, err := s.Store.System().Node(ctx, nodeID); err == nil && n != nil {
		region = n.Region
	}
	rank := func(m *agentpb.EnvStorageMember) int {
		switch {
		case m.GetNodeId() == nodeID:
			return 0
		case region != "" && m.GetRegion() == region:
			return 1
		}
		return 2
	}
	sort.SliceStable(cp.Storage.Members, func(i, j int) bool { return rank(cp.Storage.Members[i]) < rank(cp.Storage.Members[j]) })
	cp.Storage.Region = region
	parts := []string{"s3", strconv.Itoa(int(cp.Storage.GatewayPort)), region}
	for _, m := range cp.Storage.Members {
		parts = append(parts, m.GetAddr()+"@"+m.GetNodeId()+"@"+m.GetRegion()+"@"+m.GetServiceId()+"@"+strconv.FormatBool(m.GetReadOnly()))
	}
	// The keys are secrets: only their hash joins the fingerprint, which stays in the panel.
	if len(cp.Storage.Bindings) > 0 || cp.Storage.ReadPort != 0 {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(&agentpb.EnvConfig{Storage: &agentpb.EnvStorage{Bindings: cp.Storage.Bindings}})
		if err != nil {
			return nil, "", err
		}
		sum := sha256.Sum256(b)
		parts = append(parts, "keys", strconv.Itoa(int(cp.Storage.ReadPort)), hex.EncodeToString(sum[:12]))
	}
	return cp, fp + "|" + strings.Join(parts, ","), nil
}

// SyncNode reconciles one node: a full sync (prune) when the node's state is unknown, else
// only what changed.
func (s *Syncer) SyncNode(ctx context.Context, nodeID string) error {
	unlock, err := s.lock(ctx, nodeID)
	if err != nil {
		return err
	}
	defer unlock()
	hosting, err := s.hosting(ctx)
	if err != nil {
		return err
	}
	want := hosting[nodeID]
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	s.mu.Lock()
	prev, gen := s.sent[nodeID], s.gen[nodeID]
	s.mu.Unlock()
	full := prev == nil
	node := s.node(ctx, nodeID)
	next := map[string]string{}
	var ups []*agentpb.EnvConfig
	var keep []string
	var failed []error
	for _, id := range ids {
		ec, fp, err := s.entry(ctx, want[id], id, node)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			// One environment's broken source must not stall the others on the node. It keeps
			// what the agent has: the old fingerprint, or "" so a later removal is still sent.
			failed = append(failed, fmt.Errorf("environment %s: %w", id, err))
			next[id] = prev[id]
			keep = append(keep, id)
			continue
		}
		if ec == nil {
			continue
		}
		next[id] = fp
		keep = append(keep, id)
		if full || prev[id] != fp {
			ups = append(ups, ec)
		}
	}
	var remove []string
	if !full {
		for id := range prev {
			if _, ok := next[id]; !ok {
				remove = append(remove, id)
			}
		}
		sort.Strings(remove)
		if len(ups) == 0 && len(remove) == 0 {
			return errors.Join(failed...)
		}
	}
	msgs := s.batches(ups)
	msgs[0].RemoveEnvIds = remove
	if full {
		msgs[0].Prune, msgs[0].KeepEnvIds = true, keep
	}
	for _, m := range msgs {
		if err := s.send(ctx, nodeID, m); err != nil {
			s.mu.Lock()
			delete(s.sent, nodeID) // unknown state: full sync next time
			s.mu.Unlock()
			return err
		}
	}
	s.mu.Lock()
	// The agent reconnected meanwhile (maybe restarted, with an empty cache): what was sent is
	// not its whole state, and the full sync its Hello queued must still find none recorded.
	if s.gen[nodeID] == gen {
		s.sent[nodeID] = next
	}
	s.mu.Unlock()
	return errors.Join(failed...)
}

func (s *Syncer) batches(ups []*agentpb.EnvConfig) []*agentpb.SetConfig {
	limit := s.BatchBytes
	if limit <= 0 {
		limit = 3 << 20
	}
	out := []*agentpb.SetConfig{{}}
	size := 0
	for _, u := range ups {
		cur := out[len(out)-1]
		entryBytes := len(u.Document) + len(u.FlagsDocument)
		if len(cur.Upsert) > 0 && size+entryBytes > limit {
			cur = &agentpb.SetConfig{}
			out = append(out, cur)
			size = 0
		}
		cur.Upsert = append(cur.Upsert, u)
		size += entryBytes
	}
	return out
}

func (s *Syncer) send(ctx context.Context, nodeID string, msg *agentpb.SetConfig) error {
	cctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()
	res, err := s.Sender.Send(cctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Config{Config: msg}})
	if err != nil {
		return err
	}
	if !res.GetOk() {
		return fmt.Errorf("agent refused config: %s", res.GetError())
	}
	return nil
}
