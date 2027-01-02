package waf

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/routing"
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
// after it) is left out: it would close the door to everybody behind that proxy. AddBlock keeps the
// list within what a node holds; should it be longer all the same, the platform's entries and then
// the oldest stay, and omitted says how many do not.
func (m *Manager) readBlocks(ctx context.Context, orgs []core.Org, trusted []string, now time.Time) (out map[string]core.WAFIPBlock, omitted int, err error) {
	var all []core.WAFIPBlock
	stores := []store.WAFIPBlockStore{m.c.Store.System().PlatformIPBlocks()}
	for _, o := range orgs {
		stores = append(stores, m.c.Store.Org(o.ID))
	}
	for _, st := range stores {
		bs, err := st.WAFIPBlocks(ctx, core.WAFIPBlockFilter{ActiveAt: now, Limit: core.WAFMaxOrgBlocks})
		if err != nil {
			return nil, 0, err
		}
		for _, b := range bs {
			if p, err := core.ParseWAFBlock(b.Address); err == nil && !allowed(trusted, p) {
				all = append(all, b)
			}
		}
	}
	if omitted = max(len(all)-core.WAFMaxNodeBlocks, 0); omitted > 0 {
		slices.SortFunc(all, func(a, b core.WAFIPBlock) int {
			if (a.OrgID == "") != (b.OrgID == "") {
				return strings.Compare(a.OrgID, b.OrgID)
			}
			return cmp.Compare(a.ID, b.ID) // an ID starts with the time
		})
		all = all[:core.WAFMaxNodeBlocks]
	}
	out = make(map[string]core.WAFIPBlock, len(all))
	for _, b := range all {
		out[b.ID] = b
	}
	return out, omitted, nil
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
	for _, id := range slices.Sorted(maps.Keys(d.blocks)) {
		b := d.blocks[id]
		if !b.Active(now) {
			continue
		}
		sent[id] = b
		if _, ok := nb.sentBlocks[id]; ok && !nb.full {
			continue // an entry never changes
		}
		w := wire(b)
		if w.Permanent = b.ExpiresAt == nil; !w.Permanent {
			w.TtlSeconds, w.EndUnixMs = uint32((b.ExpiresAt.Sub(now)+time.Second-1)/time.Second), b.ExpiresAt.UnixMilli()
		}
		msg.Bans = append(msg.Bans, w)
	}
	return sent
}

// routeStates is the registry's side: the routes a node confirmed, and whether they are the newest
// it was sent.
type routeStates interface {
	RoutesConfirmed(nodeID string) (version string, current bool)
}

// blocksRouted: routes from version on cover the first added entries of the list.
type blocksRouted struct {
	added   uint64
	version string
}

func (m *Manager) blocksComputed(added uint64, version string) {
	for {
		old := m.routed.Load()
		if old != nil && old.added >= added || m.routed.CompareAndSwap(old, &blocksRouted{added, version}) {
			return
		}
	}
}

// blocksCovered reports whether the routes of that version were computed with every entry. Not
// "computed": they may not have been sent.
func (m *Manager) blocksCovered(version string) bool {
	added := m.blocksAdded.Load()
	if added == 0 {
		return true
	}
	r := m.routed.Load()
	return r != nil && r.added >= added && routing.VersionSeq(version) >= routing.VersionSeq(r.version)
}

// BlockNodes says for every ingress node whether the block list holds there. The list alone is not
// enough: a host that bypassed the edge is only covered once the node runs the routes that changed
// it, so "ok" takes both.
func (m *Manager) BlockNodes(ctx context.Context) ([]DetectionNode, error) {
	nodes, err := m.DetectionNodes(ctx)
	rs, known := m.c.Agents.(routeStates)
	for i := range nodes {
		n := &nodes[i]
		if n.State == DetectionOffline || n.State == DetectionUnsupported {
			continue
		}
		if !m.supportsBlocks(n.Node) {
			*n = DetectionNode{Node: n.Node, State: DetectionUnsupported}
			continue
		}
		if !known {
			continue
		}
		var current bool
		if n.RouteVersion, current = rs.RoutesConfirmed(n.Node); n.State == DetectionOK && !(current && m.blocksCovered(n.RouteVersion)) {
			n.State = DetectionRoutes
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

// allowLists are the allow lists of the environments b is for. An organization's block has none: a
// project's list does not open it.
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

// roomForBlock refuses an entry that the nodes would not hold. The last WAFMaxOrgBlocks places are
// the platform's: tenants cannot use up what protects everybody.
func (m *Manager) roomForBlock(b *core.WAFIPBlock) error {
	m.det.mu.Lock()
	defer m.det.mu.Unlock()
	limit := core.WAFMaxNodeBlocks
	if b.OrgID != "" {
		limit -= core.WAFMaxOrgBlocks
	}
	n := 0
	for _, x := range m.det.blocks {
		if x.Active(b.CreatedAt) && (x.OrgID != "" || b.OrgID == "") {
			n++
		}
	}
	if n >= limit {
		return core.ErrWAFBlockLimit{Limit: limit, Platform: true}
	}
	return nil
}

// AddBlock stores an entry and tells the nodes. nodes are their states afterwards; the routes come
// after that (BlockNodes).
func (m *Manager) AddBlock(ctx context.Context, st store.WAFIPBlockStore, b *core.WAFIPBlock) ([]DetectionNode, error) {
	b.ID = newBlockID(b.CreatedAt)
	m.det.work.Lock()
	err := m.roomForBlock(b)
	if err == nil {
		err = st.CreateWAFIPBlock(ctx, b)
	}
	if err == nil {
		m.det.mu.Lock()
		m.det.blocks[b.ID] = *b
		m.det.mu.Unlock()
		m.blocksAdded.Add(1)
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
