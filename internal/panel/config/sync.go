package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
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

// Sender delivers a command to a node's agent (agentsrv.Registry).
type D2Source interface {
	EnvD2(ctx context.Context, orgID, projectID, envID string) (*agentpb.EnvD2, error)
}

// DatabasesSource is the shared preview database part of an environment's entry
// (databases.Manager.EnvDatabases): only pull request previews get entries.
type DatabasesSource interface {
	EnvDatabases(ctx context.Context, orgID, projectID, envID string) ([]*agentpb.EnvDatabase, error)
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
	// KV adds the project KV entry (capabilities.Manager); nil: none.
	KV KVSource
	// Queues adds the queues entry (capabilities.Manager); nil: none.
	Queues QueuesSource
	D2     D2Source
	// Databases adds the shared preview database gateways (databases.Manager); nil: none.
	Databases DatabasesSource

	mu        sync.Mutex
	supported map[string]bool              // node -> its agent serves config (Hello)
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
func (s *Syncer) NodeConnected(nodeID string, serves bool) {
	s.mu.Lock()
	s.init()
	s.supported[nodeID] = serves
	delete(s.sent, nodeID)
	s.gen[nodeID]++
	s.mu.Unlock()
	if !serves {
		return
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 2*s.timeout())
		defer cancel()
		if err := s.SyncNode(ctx, nodeID); err != nil {
			s.log().Warn("config sync after connect", "node", nodeID, "err", err)
		}
	}()
}

// NodeGone forgets the node.
func (s *Syncer) NodeGone(nodeID string) {
	s.mu.Lock()
	s.init()
	delete(s.supported, nodeID)
	delete(s.sent, nodeID)
	s.gen[nodeID]++
	s.mu.Unlock()
}

// EnvChanged pushes the environment to every node that hosts it or still caches it.
func (s *Syncer) EnvChanged(orgID, envID string) {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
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
	}()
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

// entry builds an environment's cache entry from the store (rule 2: through its org). nil, nil:
// the environment is gone or closed, so no node should keep it.
func (s *Syncer) entry(ctx context.Context, orgID, envID string) (*agentpb.EnvConfig, string, error) {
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
		kv, err := s.KV.EnvKV(ctx, orgID, e.ProjectID, e.ID)
		if err != nil {
			return nil, "", err
		}
		if kv != nil {
			ec.Kv = kv
			sum := sha256.Sum256([]byte(kv.GetPassword()))
			fp = append(fp, "kv", kv.GetBackend(), kv.GetUser(), hex.EncodeToString(sum[:8]))
		}
	}
	if s.Queues != nil {
		q, err := s.Queues.EnvQueues(ctx, orgID, e.ProjectID, e.ID)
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
	return ec, strings.Join(fp, "|"), nil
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
		if ec, fp, err = s.entry(ctx, orgID, envID); err != nil {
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
	next := map[string]string{}
	var ups []*agentpb.EnvConfig
	var keep []string
	for _, id := range ids {
		ec, fp, err := s.entry(ctx, want[id], id)
		if err != nil {
			return err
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
			return nil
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
	return nil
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
		if len(cur.Upsert) > 0 && size+len(u.Document) > limit {
			cur = &agentpb.SetConfig{}
			out = append(out, cur)
			size = 0
		}
		cur.Upsert = append(cur.Upsert, u)
		size += len(u.Document)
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
