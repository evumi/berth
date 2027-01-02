package api

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/waf"
	"github.com/go-chi/chi/v5"
)

// The IP block list (docs/WAF.md "IP blocks"). It needs neither the platform WAF nor its plugin.

type wafBlocker interface {
	BlockNodes(context.Context) ([]waf.DetectionNode, error)
	CheckBlock(ctx context.Context, b *core.WAFIPBlock, self netip.Addr) ([]waf.BlockProblem, error)
	AddBlock(ctx context.Context, st store.WAFIPBlockStore, b *core.WAFIPBlock) ([]waf.DetectionNode, error)
	RemoveBlock(ctx context.Context, st store.WAFIPBlockStore, id, by string) (*core.WAFIPBlock, []waf.DetectionNode, error)
}

func (s *server) blocker() (wafBlocker, error) {
	if b, ok := s.d.WAF.(wafBlocker); ok {
		return b, nil
	}
	return nil, unavailable("IP blocks")
}

// blockOwner is whose list a request is about: a project of an organization, or the platform.
type blockOwner struct {
	st      store.WAFIPBlockStore
	org     store.OrgStore // nil: the platform
	orgID   string
	project string
}

func (s *server) blockOwner(r *http.Request) blockOwner {
	if project := chi.URLParam(r, "project"); project != "" {
		os := s.org(r)
		return blockOwner{st: os, org: os, orgID: chi.URLParam(r, "org"), project: project}
	}
	return blockOwner{st: s.d.Store.System().PlatformIPBlocks()}
}

func (o blockOwner) isOwner(r *http.Request) bool {
	return o.org == nil || membership(r).Role == core.RoleOwner
}

func (s *server) getWAFIPBlocks(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	bl, err := s.blocker()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	o := s.blockOwner(r)
	f := core.WAFIPBlockFilter{ProjectID: o.project, Before: q.Get("before"), Limit: 50}
	if v := q.Get("limit"); v != "" {
		if f.Limit, err = strconv.Atoi(v); err != nil || f.Limit < 1 || f.Limit > 200 {
			s.writeError(w, r, invalid("limit", "must be 1–200"))
			return
		}
	}
	if q.Get("active") == "1" {
		f.ActiveAt = s.now()
	}
	items, err := o.st.WAFIPBlocks(r.Context(), f)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	nodes, err := bl.BlockNodes(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := map[string]any{"items": items, "nodes": nodes}
	if len(items) == f.Limit {
		out["next_before"] = items[len(items)-1].ID
	}
	writeJSON(w, http.StatusOK, out)
}

// codeIPBlockLimit: the list, or what a node holds, is full.
const codeIPBlockLimit = "ip_block_limit"

type blockResult struct {
	core.WAFIPBlock
	// InEffect: every ingress node confirmed the list and the routes with this entry.
	InEffect bool `json:"in_effect"`
	// PendingNodes have not taken the change yet, the list or the routes; UnsupportedNodes run an
	// agent that cannot, UnverifiedNodes one that cannot say whether it did.
	PendingNodes     []string            `json:"pending_nodes,omitempty"`
	UnsupportedNodes []string            `json:"unsupported_nodes,omitempty"`
	UnverifiedNodes  []string            `json:"unverified_nodes,omitempty"`
	Nodes            []waf.DetectionNode `json:"nodes,omitempty"`
}

func viewBlockResult(b core.WAFIPBlock, nodes []waf.DetectionNode) blockResult {
	out := blockResult{WAFIPBlock: b, Nodes: nodes}
	lifted := b.RemovedAt != nil
	for _, n := range nodes {
		switch n.State {
		case waf.DetectionSyncing, waf.DetectionOffline:
			out.PendingNodes = append(out.PendingNodes, n.Node)
		case waf.DetectionRoutes, waf.DetectionPartial:
			// A lifted entry needs neither the routes nor room.
			if !lifted {
				out.PendingNodes = append(out.PendingNodes, n.Node)
			}
		case waf.DetectionUnsupported:
			out.UnsupportedNodes = append(out.UnsupportedNodes, n.Node)
		case waf.DetectionUnverified:
			out.UnverifiedNodes = append(out.UnverifiedNodes, n.Node)
		}
	}
	out.InEffect = !lifted && len(out.PendingNodes)+len(out.UnsupportedNodes)+len(out.UnverifiedNodes) == 0 && len(nodes) > 0
	return out
}

func (s *server) createWAFIPBlock(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	bl, err := s.blocker()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var in struct {
		Address         string `json:"address"`
		Scope           string `json:"scope"`
		EnvironmentID   string `json:"environment_id"`
		DurationMinutes *int   `json:"duration_minutes"`
		Permanent       bool   `json:"permanent"`
		Reason          string `json:"reason"`
		// Confirm: the caller has read the warnings of an earlier answer.
		Confirm bool `json:"confirm"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	o := s.blockOwner(r)
	p, err := core.ParseWAFBlock(in.Address)
	if err != nil {
		s.writeError(w, r, invalid("address", err.Error()))
		return
	}
	b := &core.WAFIPBlock{Address: core.WAFClientText(p), Scope: in.Scope, Reason: in.Reason, CreatedAt: s.now().UTC(), OrgID: o.orgID}
	if u := s.user(r); u != nil {
		b.CreatedBy = u.ID
	}
	if o.org == nil {
		b.Scope = core.WAFBlockPlatform
	} else {
		switch b.Scope {
		case core.WAFBanOrganization:
			if !o.isOwner(r) {
				s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can block an address for the whole organization", Field: "scope"})
				return
			}
		case core.WAFBanProject:
			b.ProjectID = o.project
		case core.WAFBanEnvironment:
			env, err := o.org.Environment(r.Context(), in.EnvironmentID)
			if err == nil && (env.ProjectID != o.project || env.Status == core.EnvDeleted) {
				err = core.ErrNotFound
			}
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			b.ProjectID, b.EnvironmentID = o.project, env.ID
		default:
			s.writeError(w, r, invalid("scope", "must be environment, project or organization"))
			return
		}
	}
	switch {
	case in.Permanent && in.DurationMinutes != nil:
		s.writeError(w, r, invalid("permanent", "give either permanent or duration_minutes"))
		return
	case in.Permanent && !o.isOwner(r):
		s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can block an address permanently", Field: "permanent"})
		return
	case !in.Permanent:
		minutes := core.WAFDefaultBlockMinutes
		if in.DurationMinutes != nil {
			minutes = *in.DurationMinutes
		}
		if minutes < 1 || minutes > core.WAFMaxBlockMinutes {
			s.writeError(w, r, invalid("duration_minutes", "must be 1–"+strconv.Itoa(core.WAFMaxBlockMinutes)))
			return
		}
		until := b.CreatedAt.Add(time.Duration(minutes) * time.Minute)
		b.ExpiresAt = &until
	}
	if err := b.Normalize(); err != nil {
		s.writeError(w, r, invalid("reason", err.Error()))
		return
	}
	self, _ := netip.ParseAddr(auth.ClientIP(r))
	problems, err := bl.CheckBlock(r.Context(), b, self)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	hard := slices.ContainsFunc(problems, func(p waf.BlockProblem) bool { return p.Hard })
	if hard || len(problems) > 0 && !in.Confirm {
		e := &Error{Status: http.StatusConflict, Code: codeIPBlockConfirm, Message: "read the warnings, then send the request again with confirm", Field: "address", BlockProblems: problems}
		if hard {
			e.Code, e.Message = codeIPBlockRefused, "this address cannot be blocked"
		}
		s.writeError(w, r, e)
		return
	}
	nodes, err := bl.AddBlock(r.Context(), o.st, b)
	var limit core.ErrWAFBlockLimit
	if errors.As(err, &limit) {
		err = &Error{Status: http.StatusConflict, Code: codeIPBlockLimit, Message: limit.Error(), Field: "address"}
	} else if errors.Is(err, core.ErrConflict) {
		err = conflict("this address is blocked already in this scope")
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditBlock(r, o, "ip_block_add", b, map[string]any{"permanent": b.ExpiresAt == nil, "expires_at": b.ExpiresAt, "reason": b.Reason, "confirmed": len(problems) > 0})
	s.routesChanged(r.Context()) // a domain that bypassed the edge has to go through it now
	// Only now: a node that has the list and not yet these routes still lets that domain's visitors
	// past it.
	if after, err := bl.BlockNodes(r.Context()); err == nil {
		nodes = after
	}
	writeJSON(w, http.StatusCreated, viewBlockResult(*b, nodes))
}

func (s *server) deleteWAFIPBlock(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	bl, err := s.blocker()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	o := s.blockOwner(r)
	b, err := o.st.WAFIPBlock(r.Context(), chi.URLParam(r, "block"))
	if err == nil && o.org != nil && b.ProjectID != o.project && b.Scope != core.WAFBanOrganization {
		err = core.ErrNotFound
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if b.Scope == core.WAFBanOrganization && !o.isOwner(r) {
		s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can lift a block of the whole organization"})
		return
	}
	by := ""
	if u := s.user(r); u != nil {
		by = u.ID
	}
	b, nodes, err := bl.RemoveBlock(r.Context(), o.st, b.ID, by)
	if errors.Is(err, core.ErrConflict) {
		err = conflict("this block is no longer in force")
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditBlock(r, o, "ip_block_remove", b, nil)
	s.routesChanged(r.Context())
	writeJSON(w, http.StatusOK, viewBlockResult(*b, nodes))
}

func (s *server) auditBlock(r *http.Request, o blockOwner, action string, b *core.WAFIPBlock, meta map[string]any) {
	if meta == nil {
		meta = map[string]any{}
	}
	meta["block"], meta["address"], meta["scope"] = b.ID, b.Address, b.Scope
	if b.EnvironmentID != "" {
		meta["environment"] = b.EnvironmentID
	}
	if o.org == nil {
		s.auditPlatform(r, "platform.waf."+action, meta)
		return
	}
	s.audit(r, o.org, "project.waf."+action, "project:"+o.project, meta)
}
