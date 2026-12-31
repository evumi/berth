package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// Forced promotion of a PostgreSQL or MySQL primary whose node is lost (docs/ARCHITECTURE.md,
// "Forced promotion"). These engines never fail over by themselves: with no witness the panel
// cannot tell a dead node from a cut link, and a second primary costs more than waiting for a
// person. The owner picks the replica; the panel refuses unless every safety check holds:
//
//   - the recorded primary's node is offline, out of contact for longer than the grace, and no
//     agent is connected for it;
//   - every reachable member answers, none reports itself the primary (a deployment that
//     promoted one without recording it is the owner's to settle), and none still streams from
//     the primary (the primary is alive and only this panel lost it);
//   - the chosen replica is the most advanced of the reachable ones, or the owner typed the
//     confirmation phrase that names the measured loss;
//   - no deployment or recovery holds the database's slot.
//
// The promotion then follows the switchover's own order and markers: PromotionPending is
// persisted before the replica is promoted (a failure that provably changed nothing withdraws it,
// one that cannot be read keeps it and the proxies held), the primary is recorded in one
// transaction with the old primary (and any member that may hold other writes) marked
// DBSyncing so it is copied again, the replicas and proxies are repointed, and MySQL and
// Postgres get a start marker (mark_promoted) instead of a restart. When the old primary's node
// returns, fencePromotedPrimaries fences it before anything else and queues the deployment that
// replaces it.

// defaultForcedPromotionGrace applies when the node failover is off (OfflineGrace < 0).
const defaultForcedPromotionGrace = 2 * time.Minute

// promotionStatusTimeout bounds asking one member for its state while assessing.
const promotionStatusTimeout = 10 * time.Second

// PromotionRefusal is a forced promotion the panel will not run; Reasons are safe to show.
type PromotionRefusal struct{ Reasons []string }

func (e *PromotionRefusal) Error() string {
	return "promotion refused: " + strings.Join(e.Reasons, "; ")
}

// PromotionConfirmError is a missing or wrong confirmation: Want is the exact phrase.
type PromotionConfirmError struct{ Want string }

func (e *PromotionConfirmError) Error() string { return "type \"" + e.Want + "\" to confirm" }

// PromotionMember is what the panel measured on one member.
type PromotionMember struct {
	Ordinal  int         `json:"ordinal"`
	Role     core.DBRole `json:"role"`
	NodeID   string      `json:"node_id"`
	NodeName string      `json:"node_name"`
	// Reachable: its node is connected and its container answered. Only reachable replicas can
	// be promoted.
	Reachable bool `json:"reachable"`
	// ReportedRole and Streaming are what the member says about itself.
	ReportedRole string `json:"reported_role,omitempty"`
	Streaming    bool   `json:"streaming"`
	Position     string `json:"position,omitempty"`
	// Behind counts the writes another reachable replica has and this one lacks (bytes of WAL
	// for PostgreSQL, transactions for MySQL): what promoting this member would lose on top of
	// the primary's unreplicated tail.
	Behind int64 `json:"behind"`
	// Promotable members may be chosen; Confirm is the phrase that promotes this one.
	Promotable bool   `json:"promotable"`
	Confirm    string `json:"confirm,omitempty"`
	// Pending: an earlier promotion of this member did not finish.
	Pending bool `json:"promotion_pending,omitempty"`
	// Note says why a member cannot be promoted.
	Note string `json:"note,omitempty"`
}

// PromotionAssessment is the panel's view of a forced promotion: whether it may run and what
// each candidate would cost. Blockers are cluster-wide reasons it may not.
type PromotionAssessment struct {
	Kind         string            `json:"kind"`
	Unit         string            `json:"unit"`
	Primary      int               `json:"primary"`
	PrimaryNode  string            `json:"primary_node"`
	NodeName     string            `json:"primary_node_name"`
	OfflineSince *time.Time        `json:"offline_since,omitempty"`
	GraceSeconds int               `json:"grace_seconds"`
	Eligible     bool              `json:"eligible"`
	Blockers     []string          `json:"blockers"`
	Members      []PromotionMember `json:"members"`
}

// PromotionRequest is one forced promotion.
type PromotionRequest struct {
	OrgID, ServiceID, EnvironmentID string
	Member                          int
	Confirm                         string
	AcceptDataLoss                  bool
}

// PromotionOutcome is what a completed promotion did.
type PromotionOutcome struct {
	Member int `json:"member"`
	From   int `json:"from"`
	// Loss and Unit: the measured writes the promoted member lacked, which are gone.
	Loss int64  `json:"loss"`
	Unit string `json:"unit"`
	// Reseed lists the members marked to be copied again (the old primary, members that were
	// ahead of the promoted one or could not be asked).
	Reseed []int `json:"reseed"`
	// Warnings are steps that did not complete but leave the promotion standing (a replica or
	// proxy that could not be repointed).
	Warnings []string `json:"warnings"`
}

// forcedKind reports whether kind has the forced promotion (the others fail over by themselves).
func forcedKind(kind string) bool { return kind == "postgres" || kind == "mysql" }

func promotionUnit(kind string) string {
	if kind == "mysql" {
		return "transactions"
	}
	return "bytes"
}

// PromotionPhrase is what the owner types to promote member of the database slug; loss > 0
// names the writes that are given up.
func PromotionPhrase(slug string, member int, loss int64, unit string) string {
	p := fmt.Sprintf("promote %s member %d", slug, member)
	if loss > 0 {
		p += fmt.Sprintf(" and lose %d %s", loss, unit)
	}
	return p
}

// promotionState is a member's measured state during one assessment.
type promotionState struct {
	m        core.DBMember
	inst     *core.Instance
	res      *PromotionMember
	recv     uint64  // Postgres: WAL position received
	gtid     gtidSet // MySQL
	answered bool
}

type promotionPlan struct {
	k       redisTarget
	ms      []core.DBMember
	aliases []string
	primary int // ordinal of the recorded primary, -1 when none
	states  map[int]*promotionState
	proxies []*core.Instance // proxies on nodes this panel can reach
	view    *PromotionAssessment
}

// promotionTarget loads the database the promotion is for; the ids go through the org store, so
// another organization's service is "not found".
func (o *Orchestrator) promotionTarget(ctx context.Context, orgID, serviceID, envID string) (redisTarget, error) {
	os := o.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return redisTarget{}, err
	}
	if _, err := os.Environment(ctx, envID); err != nil {
		return redisTarget{}, err
	}
	if !databases.Replicated(svc) || !forcedKind(svc.Source.DatabaseKind) {
		return redisTarget{}, &PromotionRefusal{Reasons: []string{"forced promotion applies to replicated PostgreSQL and MySQL databases; Redis and libSQL fail over by themselves and MongoDB elects"}}
	}
	if svc.Deleting || svc.Paused {
		return redisTarget{}, &PromotionRefusal{Reasons: []string{"the database is paused or being deleted"}}
	}
	return redisTarget{os: os, svc: svc, env: envID, any: core.Instance{OrgID: orgID, ServiceID: svc.ID, EnvironmentID: envID}}, nil
}

// AssessForcedPromotion measures a forced promotion without changing anything.
func (o *Orchestrator) AssessForcedPromotion(ctx context.Context, orgID, serviceID, envID string) (*PromotionAssessment, error) {
	k, err := o.promotionTarget(ctx, orgID, serviceID, envID)
	if err != nil {
		return nil, err
	}
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		return nil, fmt.Errorf("load instances: %w", err)
	}
	p, err := o.planPromotion(ctx, k, live)
	if err != nil {
		return nil, err
	}
	return p.view, nil
}

func (o *Orchestrator) planPromotion(ctx context.Context, k redisTarget, live []core.Instance) (*promotionPlan, error) {
	ms, inst, aliases, err := redisMembers(ctx, k, live)
	if err != nil {
		return nil, err
	}
	kind := k.svc.Source.DatabaseKind
	v := &PromotionAssessment{Kind: kind, Unit: promotionUnit(kind), Primary: -1, Blockers: []string{}, Members: []PromotionMember{}}
	grace := o.cfg.OfflineGrace
	if grace <= 0 {
		grace = defaultForcedPromotionGrace
	}
	v.GraceSeconds = int(grace / time.Second)
	p := &promotionPlan{k: k, ms: ms, aliases: aliases, primary: -1, states: map[int]*promotionState{}, view: v}
	block := func(format string, a ...any) { v.Blockers = append(v.Blockers, fmt.Sprintf(format, a...)) }

	for _, m := range ms {
		if m.Role == core.DBPrimary {
			p.primary = m.Ordinal
		}
	}
	v.Primary = p.primary
	if p.primary < 0 {
		block("the database records no primary")
	}
	for _, m := range ms {
		pm := PromotionMember{Ordinal: m.Ordinal, Role: m.Role, NodeID: m.NodeID, Pending: m.PromotionPending}
		if n, err := o.store.System().Node(ctx, m.NodeID); err == nil {
			pm.NodeName = n.Name
		}
		v.Members = append(v.Members, pm)
	}
	for i, m := range ms {
		p.states[m.Ordinal] = &promotionState{m: m, inst: inst[m.Ordinal], res: &v.Members[i]}
	}

	// The primary's node must be gone, and for longer than the grace.
	if p.primary >= 0 {
		pm := ms[slices.IndexFunc(ms, func(m core.DBMember) bool { return m.Ordinal == p.primary })]
		v.PrimaryNode = pm.NodeID
		n, err := o.store.System().Node(ctx, pm.NodeID)
		switch {
		case err != nil:
			block("the primary's node %s cannot be read", pm.NodeID)
		default:
			v.NodeName = n.Name
			since := n.LastSeen
			online := n.Status != core.NodeOffline || o.connected(n.ID)
			// LastSeen of a connected node is only its last heartbeat.
			if !since.IsZero() && !online {
				v.OfflineSince = &since
			}
			switch {
			case online:
				block("the primary's node %s is online; a primary on a reachable node is switched by a deployment, not promoted", n.Name)
			case since.IsZero():
				block("it is not known when the primary's node %s was last seen", n.Name)
			case o.cfg.Now().Sub(since) < grace:
				block("the primary's node %s has been out of contact for %s; promotion waits until it has been for %s",
					n.Name, o.cfg.Now().Sub(since).Round(time.Second), grace)
			}
		}
	}

	// Ask every other member that can answer.
	var pendingOrdinal = -1
	for _, m := range ms {
		if m.PromotionPending {
			pendingOrdinal = m.Ordinal
		}
	}
	for _, m := range ms {
		if m.Ordinal == p.primary {
			continue
		}
		s := p.states[m.Ordinal]
		if s.inst == nil || s.inst.NodeID != m.NodeID || !o.connected(m.NodeID) {
			s.res.Note = "not running on a connected node"
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, promotionStatusTimeout)
		st, err := o.memberControl(sctx, kind, s.inst, "status", "", aliases)
		cancel()
		if err != nil {
			s.res.Note = "did not answer"
			block("member %d did not answer, so it cannot be ruled out as a second primary or as the most advanced copy", m.Ordinal)
			continue
		}
		s.answered = true
		s.res.Reachable, s.res.ReportedRole, s.res.Streaming, s.res.Position = true, st.GetRole(), st.GetReady() && st.GetRole() == "replica", st.GetPosition()
		switch kind {
		case "postgres":
			pos, ok := parseLSN(st.GetPosition())
			if !ok {
				s.answered = false
				s.res.Note = "reported no WAL position"
				block("member %d reported no WAL position, so it cannot be compared", m.Ordinal)
				continue
			}
			s.recv = pos + uint64(max(st.GetLag(), 0))
		case "mysql":
			g, ok := parseGTIDSet(st.GetPosition())
			if !ok {
				s.answered = false
				s.res.Note = "reported no GTID set"
				block("member %d reported no GTID set, so it cannot be compared", m.Ordinal)
				continue
			}
			s.gtid = g
		}
		switch {
		case st.GetRole() == "primary" && m.Ordinal != pendingOrdinal:
			block("member %d reports itself as a primary although it is recorded as a %s; settle that first (deploy the database, or stop that member)", m.Ordinal, m.Role)
		case st.GetRole() != "primary" && st.GetReady() && streamsFrom(st.GetUpstream(), databases.MemberAlias(k.svc.Slug, p.primary)):
			block("member %d still streams from the primary, so the primary is alive and only this panel lost it", m.Ordinal)
		case st.GetRole() != "primary" && st.GetReady():
			s.res.Note = "streams from " + st.GetUpstream() + ", another replica"
		}
	}
	if pendingOrdinal >= 0 {
		for i := range v.Members {
			if v.Members[i].Ordinal != pendingOrdinal {
				v.Members[i].Note = fmt.Sprintf("member %d has an unresolved promotion; only it can be promoted until that is settled", pendingOrdinal)
			}
		}
	}

	// Candidates: reachable replicas that hold a full copy.
	var cands []*promotionState
	for _, m := range ms {
		s := p.states[m.Ordinal]
		if m.Ordinal == p.primary || !s.answered {
			continue
		}
		switch {
		case m.Role != core.DBReplica:
			s.res.Note = "waits to be copied again; its data is no candidate"
		case pendingOrdinal >= 0 && m.Ordinal != pendingOrdinal:
			// noted above
		case s.res.ReportedRole == "primary" && m.Ordinal != pendingOrdinal:
			s.res.Note = "reports itself as a primary"
		default:
			cands = append(cands, s)
		}
	}
	if len(cands) == 0 {
		block("no replica on a connected node is a candidate")
	}
	p.measure(cands, kind)
	for _, s := range cands {
		s.res.Promotable = true
		s.res.Confirm = PromotionPhrase(k.svc.Slug, s.m.Ordinal, s.res.Behind, v.Unit)
	}
	v.Eligible = len(v.Blockers) == 0 && len(cands) > 0

	// Proxies this panel can still reach (the others are repointed when their node returns).
	for _, i := range live {
		if i.OrgID == k.svc.OrgID && i.ServiceID == k.svc.ID && i.EnvironmentID == k.env && i.Member == databases.ProxyMember && o.connected(i.NodeID) {
			i := i
			p.proxies = append(p.proxies, &i)
		}
	}
	sort.Slice(p.proxies, func(a, b int) bool { return p.proxies[a].NodeID < p.proxies[b].NodeID })
	return p, nil
}

// measure fills each candidate's Behind: how much of what the other candidates hold it lacks.
func (p *promotionPlan) measure(cands []*promotionState, kind string) {
	switch kind {
	case "postgres":
		var best uint64
		for _, s := range cands {
			best = max(best, s.recv)
		}
		for _, s := range cands {
			s.res.Behind = int64(best - s.recv)
		}
	case "mysql":
		all := gtidSet{}
		for _, s := range cands {
			all.add(s.gtid)
		}
		for _, s := range cands {
			s.res.Behind = int64(s.gtid.missingFrom(all))
		}
	}
}

// aheadOf lists the answering members, replicas or not, that hold writes the target lacks: they
// diverge from the new primary's history and are copied again.
func (p *promotionPlan) aheadOf(target int, kind string) []int {
	t := p.states[target]
	var out []int
	for o, s := range p.states {
		if o == target || o == p.primary || !s.answered {
			continue
		}
		switch kind {
		case "postgres":
			if s.recv > t.recv {
				out = append(out, o)
			}
		case "mysql":
			if t.gtid.missingFrom(s.gtid) > 0 {
				out = append(out, o)
			}
		}
	}
	sort.Ints(out)
	return out
}

// ForcePromote promotes a replica of a PostgreSQL or MySQL database whose primary's node is
// lost. A refusal (*PromotionRefusal, *PromotionConfirmError) changed nothing. An error after
// the promotion began says what state it left: a promotion that provably did not happen is
// withdrawn, one that cannot be read stays pending (retry it to settle it).
func (o *Orchestrator) ForcePromote(ctx context.Context, req PromotionRequest) (*PromotionOutcome, error) {
	k, err := o.promotionTarget(ctx, req.OrgID, req.ServiceID, req.EnvironmentID)
	if err != nil {
		return nil, err
	}
	// The slot keeps a deployment (and the node failover's own promotions) from changing the
	// primary at the same time.
	ctx, release, err := o.claimRecoveryWait(ctx, k.any, promotionSlotWait)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, &PromotionRefusal{Reasons: []string{"a deployment or recovery of this database is running; try again when it has finished"}}
	}
	defer release()
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		return nil, fmt.Errorf("load instances: %w", err)
	}
	p, err := o.planPromotion(ctx, k, live)
	if err != nil {
		return nil, err
	}
	v := p.view
	if len(v.Blockers) > 0 {
		return nil, &PromotionRefusal{Reasons: v.Blockers}
	}
	target := -1
	var chosen *PromotionMember
	for i := range v.Members {
		if v.Members[i].Ordinal == req.Member {
			chosen = &v.Members[i]
		}
	}
	switch {
	case chosen == nil:
		return nil, &PromotionRefusal{Reasons: []string{fmt.Sprintf("member %d does not exist", req.Member)}}
	case !chosen.Promotable:
		why := chosen.Note
		if why == "" {
			why = "it is the recorded primary"
		}
		return nil, &PromotionRefusal{Reasons: []string{fmt.Sprintf("member %d cannot be promoted: %s", req.Member, why)}}
	}
	target = chosen.Ordinal
	loss := chosen.Behind
	if loss > 0 && !req.AcceptDataLoss {
		return nil, &PromotionRefusal{Reasons: []string{fmt.Sprintf("member %d lacks %d %s that another reachable replica holds; promote that replica, or accept the data loss", target, loss, v.Unit)}}
	}
	if strings.TrimSpace(req.Confirm) != chosen.Confirm {
		return nil, &PromotionConfirmError{Want: chosen.Confirm}
	}
	return o.runForcedPromotion(ctx, p, target, loss)
}

func (o *Orchestrator) runForcedPromotion(ctx context.Context, p *promotionPlan, target int, loss int64) (*PromotionOutcome, error) {
	k := p.k
	kind := k.svc.Source.DatabaseKind
	ts := p.states[target]
	from := p.primary
	out := &PromotionOutcome{Member: target, From: from, Loss: loss, Unit: promotionUnit(kind), Reseed: []int{}, Warnings: []string{}}
	// The warning shown to the owner carries no agent text; the log has the error.
	warn := func(err error, format string, a ...any) {
		w := fmt.Sprintf(format, a...)
		out.Warnings = append(out.Warnings, w)
		o.log.Warn("forced promotion: "+w, "service", k.svc.ID, "environment", k.env, "member", target, "err", err)
	}
	// From here the promotion completes even if the request goes away: a member promoted but
	// not recorded would leave a second primary nobody knows.
	ctx = context.WithoutCancel(ctx)
	tm := ts.m
	tm.PromotionPending = true
	if err := k.os.PutDBMember(ctx, &tm); err != nil {
		return nil, fmt.Errorf("mark member %d as promoting: %w", target, err)
	}
	held := o.holdProxies(ctx, p, target, warn)
	// withdraw undoes a promotion that provably did not happen.
	withdraw := func(cause error) (*PromotionOutcome, error) {
		tm.PromotionPending = false
		if err := k.os.PutDBMember(ctx, &tm); err != nil {
			return nil, errors.Join(cause, fmt.Errorf("withdraw the pending promotion of member %d: %w", target, err))
		}
		o.releaseProxies(ctx, p, target, -1, held, warn)
		return nil, fmt.Errorf("the promotion of member %d did not happen and nothing changed: %w", target, cause)
	}
	unresolved := func(cause error) (*PromotionOutcome, error) {
		// Pending stays and the proxies stay held (nothing is writable meanwhile): the retry
		// reads the member again and either records it or withdraws.
		return nil, fmt.Errorf("the promotion of member %d is unresolved (retry it to settle it): %w", target, cause)
	}
	// A member already answering as primary was promoted by an earlier attempt that could not
	// record it: the promote is not sent again.
	if ts.res.ReportedRole != "primary" {
		if _, err := o.memberControl(ctx, kind, ts.inst, "promote", "", p.aliases); err != nil {
			st, serr := o.memberControl(ctx, kind, ts.inst, "status", "", p.aliases)
			if serr != nil {
				return unresolved(errors.Join(err, serr))
			}
			if st.GetRole() != "primary" {
				return withdraw(err)
			}
		}
	}
	st, err := o.memberControl(ctx, kind, ts.inst, "status", "", p.aliases)
	if err != nil {
		return unresolved(err)
	}
	if st.GetRole() != "primary" || !st.GetReady() {
		return unresolved(fmt.Errorf("member %d reports %s after the promotion", target, st.GetRole()))
	}

	reseed, err := o.recordPromotion(ctx, p, target)
	if err != nil {
		return unresolved(err)
	}
	out.Reseed = reseed
	// The member keeps its replica container: its restart (an OOM kill) must start it as the
	// primary, which the marker says. Without it (an agent that predates it) the restart is
	// refused until a deployment settles the roles.
	if _, err := o.memberControl(ctx, kind, ts.inst, "mark_promoted", "", p.aliases); err != nil {
		warn(err, "member %d could not be marked as promoted, so a restart of its container waits for a deployment", target)
	}
	o.releaseProxies(ctx, p, target, target, held, warn)
	to := databases.MemberAlias(k.svc.Slug, target)
	for _, m := range p.ms {
		s := p.states[m.Ordinal]
		if m.Ordinal == target || m.Ordinal == from || !s.answered || slices.Contains(reseed, m.Ordinal) {
			continue
		}
		if _, err := o.memberControl(ctx, kind, s.inst, "follow", to, p.aliases); err != nil {
			warn(err, "member %d could not be repointed at the new primary (a deployment copies it again if it does not catch up)", m.Ordinal)
		}
	}
	// Members that were ahead of the target (or could not be asked) are marked to be copied again;
	// on a connected node nothing else would copy them, so the copy is queued now (it runs once this
	// promotion releases the slot). The old primary's node is away: its return queues its own.
	var copyNow []int
	for _, ord := range reseed {
		if s := p.states[ord]; ord != from && s != nil && s.inst != nil && o.connected(s.inst.NodeID) {
			copyNow = append(copyNow, ord)
		}
	}
	if len(copyNow) > 0 {
		if err := o.queueReseedAfterPromotion(ctx, k, copyNow, target); err != nil {
			warn(err, "the copy of the new primary to member(s) %v could not be queued; deploy the database to copy them", copyNow)
		}
	}
	o.log.Warn("forced promotion: promoted a replica of a lost primary", "service", k.svc.ID, "environment", k.env,
		"member", target, "from", from, "lost", loss, "unit", out.Unit, "reseed", reseed)
	o.backendsChanged(ctx, k.os, k.svc, k.env)
	o.kickReadRoutes()
	return out, nil
}

// recordPromotion records target as the primary in one transaction: the old primary, and every
// member that may hold writes the new primary lacks (it was ahead, or nobody could ask it), are
// marked to be copied again. It returns those members.
func (o *Orchestrator) recordPromotion(ctx context.Context, p *promotionPlan, target int) ([]int, error) {
	k := p.k
	ahead := p.aheadOf(target, k.svc.Source.DatabaseKind)
	var reseed []int
	rctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	err := o.store.Tx(rctx, func(tx store.Store) error {
		os := tx.Org(k.svc.OrgID)
		if err := os.SetDBPrimary(rctx, k.svc.ID, k.env, target); err != nil {
			return err
		}
		reseed = reseed[:0]
		for _, m := range p.ms {
			if m.Ordinal == target {
				continue
			}
			if m.Ordinal == p.primary || !p.states[m.Ordinal].answered || slices.Contains(ahead, m.Ordinal) {
				m.Role, m.PromotionPending = core.DBSyncing, false
				if err := os.PutDBMember(rctx, &m); err != nil {
					return err
				}
				reseed = append(reseed, m.Ordinal)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("record member %d as the primary: %w", target, err)
	}
	sort.Ints(reseed)
	return reseed, nil
}

// holdProxies makes the proxies the panel can reach hold queries while the primary changes.
// With the primary gone nothing is being protected, so a proxy that does not pause is a warning,
// not a reason to keep the database down.
func (o *Orchestrator) holdProxies(ctx context.Context, p *promotionPlan, target int, warn func(error, string, ...any)) []*core.Instance {
	kind := p.k.svc.Source.DatabaseKind
	var held []*core.Instance
	for _, px := range p.proxies {
		var err error
		switch {
		case kind == "mysql":
			_, err = o.memberControl(ctx, kind, px, "proxy_pause", databases.MemberAlias(p.k.svc.Slug, target), p.aliases)
		case databases.PostgresPoolMode(p.k.svc) == "session":
			_, err = o.memberControl(ctx, kind, px, "proxy_kill", "", p.aliases)
		default:
			_, err = o.memberControl(ctx, kind, px, "proxy_pause", "", p.aliases)
		}
		held = append(held, px) // a pause that failed may still hold: resume it too
		if err != nil {
			warn(err, "the proxy on node %s did not pause", px.NodeID)
		}
	}
	return held
}

// releaseProxies points the proxies at the new primary (PostgreSQL: PgBouncer's primary file;
// MySQL's ProxySQL follows read_only, so the paused member is only put back online) and resumes
// them. newPrimary < 0: the promotion was withdrawn, nothing is repointed.
func (o *Orchestrator) releaseProxies(ctx context.Context, p *promotionPlan, target, newPrimary int, held []*core.Instance, warn func(error, string, ...any)) {
	kind := p.k.svc.Source.DatabaseKind
	alias := databases.MemberAlias(p.k.svc.Slug, target)
	for _, px := range held {
		step := func(op, tgt string) {
			var err error
			for try := 0; try < 3; try++ {
				if _, err = o.memberControl(ctx, kind, px, op, tgt, p.aliases); err == nil {
					return
				}
				if serr := o.cfg.Sleep(ctx, time.Second); serr != nil {
					break
				}
			}
			o.mayBePaused(px.ID)
			warn(err, "the proxy on node %s could not %s, so its clients may keep failing until it is repointed", px.NodeID, strings.TrimPrefix(op, "proxy_"))
		}
		switch {
		case kind == "mysql":
			step("proxy_resume", alias)
		case newPrimary >= 0:
			step("proxy_primary", alias)
			step("proxy_resume", "")
		default:
			step("proxy_resume", "")
		}
	}
}

// ---------- the old primary returns ----------

// fencePromotedPrimaries runs when a node reconnects. A member recorded as a replica (or waiting
// to be copied again) that still answers as a primary is the old primary of a forced promotion:
// it refuses writes at once (Postgres: client connections rejected and terminated; MySQL:
// super_read_only), its node's PgBouncer is repointed at the recorded primary, and a deployment
// is queued to copy the primary to it. Any member recorded as a replica that answers as a primary
// is fenced the same way, wherever it runs: two primaries never both take writes, and the
// recorded one wins. A pending promotion whose member already answers as the primary is
// recorded first. The old primary never rejoins as a primary.
func (o *Orchestrator) fencePromotedPrimaries(ctx context.Context, nodeID string) error {
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		return fmt.Errorf("load instances: %w", err)
	}
	var errs []error
	for _, kind := range []string{"postgres", "mysql"} {
		for _, k := range replicatedClusters(ctx, o, live, kind, func(i core.Instance) bool { return i.NodeID == nodeID }) {
			if err := o.fencePromoted(ctx, k, nodeID, live); err != nil {
				errs = append(errs, fmt.Errorf("service %s: %w", k.svc.ID, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (o *Orchestrator) fencePromoted(ctx context.Context, k redisTarget, nodeID string, live []core.Instance) error {
	kind := k.svc.Source.DatabaseKind
	ms, inst, aliases, err := redisMembers(ctx, k, live)
	if err != nil {
		return err
	}
	status := func(i *core.Instance) (string, bool, error) {
		sctx, cancel := context.WithTimeout(ctx, promotionStatusTimeout)
		defer cancel()
		st, err := o.memberControl(sctx, kind, i, "status", "", aliases)
		if err != nil {
			return "", false, err
		}
		return st.GetRole(), st.GetReady(), nil
	}
	recorded := slices.IndexFunc(ms, func(m core.DBMember) bool { return m.Role == core.DBPrimary })
	if recorded < 0 {
		return nil
	}
	// A promotion that ran but could not be recorded (the panel stopped between the two).
	for _, m := range ms {
		i := inst[m.Ordinal]
		if !m.PromotionPending || i == nil || !o.connected(i.NodeID) || m.Ordinal == ms[recorded].Ordinal {
			continue
		}
		role, ready, err := status(i)
		if err != nil {
			return err
		}
		if role != "primary" || !ready {
			continue
		}
		plan := &promotionPlan{k: k, ms: ms, aliases: aliases, primary: ms[recorded].Ordinal, states: map[int]*promotionState{}}
		for _, x := range ms {
			// A member nobody asked may be ahead: it is copied again.
			plan.states[x.Ordinal] = &promotionState{m: x, inst: inst[x.Ordinal]}
		}
		if _, err := o.recordPromotion(ctx, plan, m.Ordinal); err != nil {
			return err
		}
		o.log.Warn("forced promotion: recorded a promotion that was not recorded", "service", k.svc.ID, "member", m.Ordinal)
		if ms, inst, aliases, err = redisMembers(ctx, k, live); err != nil {
			return err
		}
		if recorded = slices.IndexFunc(ms, func(m core.DBMember) bool { return m.Role == core.DBPrimary }); recorded < 0 {
			return nil
		}
		break
	}
	var errs []error
	var fenced []int
	stalePG := false
	for _, m := range ms {
		i := inst[m.Ordinal]
		if m.Role == core.DBPrimary || m.PromotionPending || i == nil || !o.connected(i.NodeID) {
			continue
		}
		role, _, err := status(i)
		if err != nil {
			errs = append(errs, fmt.Errorf("member %d: %w", m.Ordinal, err))
			continue
		}
		if role != "primary" {
			continue
		}
		if _, err := o.memberControl(ctx, kind, i, "fence", "", aliases); err != nil {
			errs = append(errs, fmt.Errorf("fence member %d: %w", m.Ordinal, err))
			continue
		}
		o.log.Warn("forced promotion: fenced a former primary that returned", "service", k.svc.ID, "member", m.Ordinal, "primary", ms[recorded].Ordinal, "node", i.NodeID)
		fenced = append(fenced, m.Ordinal)
		stalePG = stalePG || kind == "postgres"
		if m.Role != core.DBSyncing {
			m.Role = core.DBSyncing
			if err := k.os.PutDBMember(ctx, &m); err != nil {
				errs = append(errs, fmt.Errorf("mark member %d to be copied again: %w", m.Ordinal, err))
			}
		}
	}
	// PgBouncer files on the returning node still name the old primary.
	if kind == "postgres" && (stalePG || o.hasSyncingOn(ms, nodeID)) {
		if err := o.repointReturned(ctx, k, nodeID, live); err != nil {
			errs = append(errs, err)
		}
	}
	// A member waiting to be copied again whose node is back (fenced just now, or one that was
	// not running as a primary) is replaced by a deployment unless one is already on its way.
	waiting := slices.Clone(fenced)
	for _, m := range ms {
		if m.NodeID == nodeID && m.Role == core.DBSyncing && inst[m.Ordinal] != nil && !slices.Contains(waiting, m.Ordinal) {
			waiting = append(waiting, m.Ordinal)
		}
	}
	if len(waiting) > 0 && len(errs) == 0 {
		sort.Ints(waiting)
		if err := o.queueReplaceFenced(ctx, k, waiting, nodeID, len(fenced) > 0); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (o *Orchestrator) hasSyncingOn(ms []core.DBMember, nodeID string) bool {
	return slices.ContainsFunc(ms, func(m core.DBMember) bool { return m.NodeID == nodeID && m.Role == core.DBSyncing })
}

// queueReplaceFenced queues the deployment that copies the primary to the members waiting to be
// copied again (a member marked DBSyncing is replaced from the primary's data), unless one is
// already queued or running: that one replaces them. fenced: they ran as primaries.
func (o *Orchestrator) queueReplaceFenced(ctx context.Context, k redisTarget, members []int, nodeID string, fenced bool) error {
	ds, err := k.os.Deployments(ctx, k.svc.ID, k.env, 5)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if !d.Status.Terminal() {
			return nil
		}
	}
	d, err := o.queueClusterDeploy(ctx, k.os, k.svc, k.env)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("Queued to replace database member(s) %v with a copy of the primary: node %s returned and they wait to be copied again.", members, nodeID)
	if fenced {
		msg = fmt.Sprintf("Queued to replace database member(s) %v with a copy of the primary: node %s returned after a forced promotion and a member ran as a primary. It was fenced and takes no writes; its data after the promotion is discarded.", members, nodeID)
	}
	o.event(ctx, k.os, d.ID, core.DeployQueued, msg)
	o.Kick()
	return nil
}

// queueReseedAfterPromotion queues the deployment that copies the new primary to members whose
// data diverged from it, unless a deployment is already queued or running.
func (o *Orchestrator) queueReseedAfterPromotion(ctx context.Context, k redisTarget, members []int, target int) error {
	ds, err := k.os.Deployments(ctx, k.svc.ID, k.env, 5)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if !d.Status.Terminal() {
			return nil
		}
	}
	d, err := o.queueClusterDeploy(ctx, k.os, k.svc, k.env)
	if err != nil {
		return err
	}
	o.event(ctx, k.os, d.ID, core.DeployQueued, fmt.Sprintf("Queued to replace database member(s) %v with a copy of the new primary, member %d: a forced promotion chose a replica they were ahead of, so their data diverged from it.", members, target))
	o.Kick()
	return nil
}

// repointReturned points the PgBouncers on a returned node at the recorded primary, read again
// under the service's slot: a switchover since the fence began must not be undone. When a
// deployment or promotion holds the slot, the write route pass does it afterwards.
func (o *Orchestrator) repointReturned(ctx context.Context, k redisTarget, nodeID string, live []core.Instance) error {
	ctx, release, err := o.claimRecoveryWait(ctx, k.any, 10*time.Second)
	if release == nil {
		o.kickReadRoutes()
		return err
	}
	defer release()
	ms, _, aliases, err := redisMembers(ctx, k, live)
	if err != nil {
		return err
	}
	primary := settledPrimary(ms)
	if primary < 0 {
		return nil
	}
	var errs []error
	for _, i := range live {
		if i.OrgID == k.svc.OrgID && i.ServiceID == k.svc.ID && i.EnvironmentID == k.env && i.Member == databases.ProxyMember && i.NodeID == nodeID {
			if _, err := o.memberControl(ctx, "postgres", &i, "proxy_primary", databases.MemberAlias(k.svc.Slug, primary), aliases); err != nil {
				errs = append(errs, fmt.Errorf("repoint the proxy on node %s: %w", nodeID, err))
			}
		}
	}
	return errors.Join(errs...)
}

// fencePromotedUntilDone retries like fenceRedisUntilDone.
func (o *Orchestrator) fencePromotedUntilDone(nodeID string) {
	for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
		fctx, cancel := context.WithTimeout(o.runCtx, 2*controlTimeout)
		err := o.fencePromotedPrimaries(fctx, nodeID)
		cancel()
		if err == nil {
			return
		}
		o.log.Warn("forced promotion fence: retrying", "node", nodeID, "err", err)
		select {
		case <-o.runCtx.Done():
			return
		case <-time.After(wait):
		}
		if !o.connected(nodeID) {
			return
		}
	}
}

// promotionSlotWait bounds how long a promotion waits for container recoveries of the service.
// While the primary is lost its proxies fail their checks and are re-probed every few seconds,
// each probe holding the slot: refusing at once made the promotion refuse nearly every time.
const promotionSlotWait = 90 * time.Second

// claimRecoveryWait is claimRecovery that waits, up to max, for container recoveries and health
// checks holding the slot. A deployment or a hold still refuses at once (nil release).
func (o *Orchestrator) claimRecoveryWait(parent context.Context, i core.Instance, max time.Duration) (context.Context, func(), error) {
	deadline := time.NewTimer(max)
	defer deadline.Stop()
	for {
		ctx, release, _ := o.claimRecovery(parent, i)
		if release != nil {
			return ctx, release, nil
		}
		done := o.recoveryInFlight(i)
		if done == nil {
			// The recovery may have ended between the claim and this check: claim once more
			// before reading the slot as held by a deployment or a hold.
			if ctx, release, _ := o.claimRecovery(parent, i); release != nil {
				return ctx, release, nil
			}
			return parent, nil, parent.Err()
		}
		select {
		case <-done:
		case <-deadline.C:
			return parent, nil, nil
		case <-parent.Done():
			return parent, nil, parent.Err()
		}
	}
}

// streamsFrom reports whether a streaming replica's upstream is the primary's member alias.
// A replica can cascade from another replica, which proves nothing about the primary. An agent
// that does not report the upstream ("") is taken to stream from the primary.
func streamsFrom(upstream, primary string) bool {
	if upstream == "" {
		return true
	}
	return strings.TrimSuffix(upstream, "."+databases.AgentSearchDomain) == primary
}
