package waf

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// The IP block list (docs/WAF.md "IP blocks"): stored here, told to every ingress node over the
// stream of the automatic bans, enforced by the nodes alone.

type blockCaps interface {
	SupportsWAFIPBlocks(nodeID string) bool
}

func (m *Manager) supportsBlocks(node string) bool {
	c, ok := m.c.Agents.(blockCaps)
	return ok && c.SupportsWAFIPBlocks(node)
}

const blockIDMark = "-wib_"

func newBlockID(now time.Time) string {
	return fmt.Sprintf("%020d-%s", now.UnixNano(), ids.New("wib"))
}

func isBlockID(id string) bool { return strings.Contains(id, blockIDMark) }

func (m *Manager) blockHits(org string) func(context.Context, string, int64) error {
	var st store.WAFIPBlockStore
	if org == core.WAFBlockPlatformID {
		st = m.c.Store.System().PlatformIPBlocks()
	} else {
		st = m.c.Store.Org(org)
	}
	return func(ctx context.Context, id string, n int64) error {
		return st.AddWAFIPBlockHits(ctx, id, n, m.det.now())
	}
}

// readBlocks reads every entry in force. One that covers a trusted proxy (added to the settings
// after it) is left out: it would close the door to everybody behind that proxy.
func (m *Manager) readBlocks(ctx context.Context, orgs []core.Org, trusted []string, now time.Time) (map[string]core.WAFIPBlock, error) {
	out := map[string]core.WAFIPBlock{}
	stores := []store.WAFIPBlockStore{m.c.Store.System().PlatformIPBlocks()}
	for _, o := range orgs {
		stores = append(stores, m.c.Store.Org(o.ID))
	}
	for _, st := range stores {
		bs, err := st.WAFIPBlocks(ctx, core.WAFIPBlockFilter{ActiveAt: now, Limit: core.WAFMaxOrgBlocks})
		if err != nil {
			return nil, err
		}
		for _, b := range bs {
			if p, err := core.ParseWAFBlock(b.Address); err == nil && !allowed(trusted, p) && len(out) < core.WAFMaxNodeBlocks {
				out[b.ID] = b
			}
		}
	}
	return out, nil
}

// blockPush adds what changed in the block list to msg and returns what the node will hold. The
// caller holds mu.
func (d *detections) blockPush(nb *nodeBans, msg *agentpb.SetWAFBans, now time.Time) map[string]core.WAFIPBlock {
	sent := map[string]core.WAFIPBlock{}
	wire := func(b core.WAFIPBlock) *agentpb.WAFBan {
		org := b.OrgID
		if org == "" {
			org = core.WAFBlockPlatformID
		}
		return &agentpb.WAFBan{Id: b.ID, OrgId: org, ScopeId: b.ScopeID, Client: b.Address, Block: true}
	}
	// Lifted first: a new entry for the same address may follow.
	for id, b := range nb.sentBlocks {
		if _, still := d.blocks[id]; !still && b.Active(now) && !nb.full {
			msg.Bans = append(msg.Bans, wire(b))
		}
	}
	for id, b := range d.blocks {
		if !b.Active(now) {
			continue
		}
		sent[id] = b
		if _, ok := nb.sentBlocks[id]; ok && !nb.full {
			continue // an entry never changes
		}
		w := wire(b)
		if w.Permanent = b.ExpiresAt == nil; !w.Permanent {
			w.TtlSeconds = uint32((b.ExpiresAt.Sub(now) + time.Second - 1) / time.Second)
		}
		msg.Bans = append(msg.Bans, w)
	}
	return sent
}

// BlockNodes says for every ingress node whether the block list holds there.
func (m *Manager) BlockNodes(ctx context.Context) ([]DetectionNode, error) {
	nodes, err := m.DetectionNodes(ctx)
	for i, n := range nodes {
		if (n.State == DetectionOK || n.State == DetectionSyncing) && !m.supportsBlocks(n.Node) {
			nodes[i].State = DetectionUnsupported
		}
	}
	return nodes, err
}

// BlockProblem is a reason not to block an address. Hard ones cannot be overruled.
type BlockProblem struct {
	Kind  string `json:"kind"` // proxy, node, allow_list, self, wide
	Hard  bool   `json:"hard"`
	Value string `json:"value,omitempty"`
}

// CheckBlock lists what speaks against b. self is the address of the person who asks.
func (m *Manager) CheckBlock(ctx context.Context, b *core.WAFIPBlock, self netip.Addr) ([]BlockProblem, error) {
	p, err := core.ParseWAFBlock(b.Address)
	if err != nil {
		return nil, err
	}
	out := []BlockProblem{}
	trusted, err := m.trustedProxies(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range trusted {
		if x, err := core.ParseIPOrPrefix(t); err == nil && x.Overlaps(p) {
			out = append(out, BlockProblem{Kind: "proxy", Hard: true, Value: t})
			break
		}
	}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		// Berth's own servers call each other's domains. The address itself stays out of the answer:
		// a tenant has no business knowing it.
		if a, err := netip.ParseAddr(n.PublicIP); err == nil && p.Contains(a.Unmap()) {
			out = append(out, BlockProblem{Kind: "node", Hard: true})
			break
		}
	}
	if b.OrgID != "" {
		lists, err := m.allowLists(ctx, b)
		if err != nil {
			return nil, err
		}
		// Allowed as a whole everywhere the block is for, it would do nothing.
		value, whole := "", len(lists) > 0
		for _, list := range lists {
			covered := false
			for _, s := range list {
				if x, err := core.ParseIPOrPrefix(s); err == nil && x.Overlaps(p) {
					if value == "" {
						value = s
					}
					covered = covered || x.Bits() <= p.Bits()
				}
			}
			whole = whole && covered
		}
		if value != "" {
			out = append(out, BlockProblem{Kind: "allow_list", Hard: whole, Value: value})
		}
	}
	if self.IsValid() && p.Contains(self.Unmap()) {
		out = append(out, BlockProblem{Kind: "self", Value: self.Unmap().String()})
	}
	if core.WAFWideBlock(p) {
		out = append(out, BlockProblem{Kind: "wide"})
	}
	return out, nil
}

// allowLists are the allow lists of the environments b is for. An organization's block passes
// over those of its projects: they open it again for themselves.
func (m *Manager) allowLists(ctx context.Context, b *core.WAFIPBlock) ([][]string, error) {
	if b.ProjectID == "" {
		return nil, nil
	}
	os := m.c.Store.Org(b.OrgID)
	s, err := os.WAFSettings(ctx, b.ProjectID)
	if err != nil {
		return nil, err
	}
	if b.EnvironmentID == "" {
		return [][]string{s.Production.Detection.Normalized().AllowIPs, s.Previews.Detection.Normalized().AllowIPs}, nil
	}
	env, err := os.Environment(ctx, b.EnvironmentID)
	if err != nil {
		return nil, err
	}
	return [][]string{detectionPolicy(s, env.Kind).AllowIPs}, nil
}

// AddBlock stores an entry and tells the nodes. nodes are their states afterwards.
func (m *Manager) AddBlock(ctx context.Context, st store.WAFIPBlockStore, b *core.WAFIPBlock) ([]DetectionNode, error) {
	b.ID = newBlockID(b.CreatedAt)
	m.det.work.Lock()
	err := st.CreateWAFIPBlock(ctx, b)
	if err == nil {
		m.det.mu.Lock()
		m.det.blocks[b.ID] = *b
		m.det.mu.Unlock()
	}
	m.det.work.Unlock()
	if err != nil {
		return nil, err
	}
	return m.pushed(ctx), nil
}

// RemoveBlock ends an entry and tells the nodes: an offline one keeps it until it reconnects.
func (m *Manager) RemoveBlock(ctx context.Context, st store.WAFIPBlockStore, id, by string) (*core.WAFIPBlock, []DetectionNode, error) {
	m.det.work.Lock()
	b, err := st.RemoveWAFIPBlock(ctx, id, by, m.det.now())
	if err == nil {
		m.det.mu.Lock()
		delete(m.det.blocks, id)
		m.det.mu.Unlock()
	}
	m.det.work.Unlock()
	if err != nil {
		return nil, nil, err
	}
	return b, m.pushed(ctx), nil
}

func (m *Manager) pushed(ctx context.Context) []DetectionNode {
	cctx, cancel := context.WithTimeout(ctx, releaseWait)
	m.pushBans(cctx)
	cancel()
	nodes, err := m.BlockNodes(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("waf: read the nodes of an IP block", "err", err)
	}
	return nodes
}

// blockCover answers, for one computation of the routes, whether an environment has an entry in
// force: its domains then go through the edge even when nothing else asks for that.
type blockCover struct {
	m    *Manager
	orgs map[string][]core.WAFIPBlock // "" holds the platform's
}

func (c blockCover) cover(ctx context.Context, os store.OrgStore, env *core.Environment) (bool, error) {
	for _, org := range []string{"", env.OrgID} {
		bs, ok := c.orgs[org]
		if !ok {
			var st store.WAFIPBlockStore = os
			if org == "" {
				st = c.m.c.Store.System().PlatformIPBlocks()
			}
			var err error
			if bs, err = st.WAFIPBlocks(ctx, core.WAFIPBlockFilter{ActiveAt: c.m.det.now(), Limit: core.WAFMaxOrgBlocks}); err != nil {
				return false, err
			}
			c.orgs[org] = bs
		}
		for i := range bs {
			if bs[i].Covers(env.OrgID, env.ProjectID, env.ID) {
				return true, nil
			}
		}
	}
	return false, nil
}
