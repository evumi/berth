package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/releasepolicy"
	"github.com/evumi/berth/internal/panel/store"
)

// approvalLocks serializes concurrent approve/reject decisions for the same deployment inside
// this panel process (backing up the store transaction / CAS for both SQLite/PG and memstore).
var approvalLocks sync.Map

func lockApproval(deploymentID string) func() {
	v, _ := approvalLocks.LoadOrStore(deploymentID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// Production release controls (docs/API.md "Release controls"). The orchestrator's gate
// (releasepolicy.Gate) is what enforces a policy on every deployment; the checks here only
// answer the caller at once and decide who may do what.

// codeReleaseFrozen (409): a freeze window of the project's release policy is active.
const codeReleaseFrozen = "release_frozen"

// ReleaseNotifier is told about release-control events (notify.Notifier). Nil: no notices.
type ReleaseNotifier interface {
	ReleaseEvent(orgID string, d core.Deployment, svc core.Service, env core.Environment, phase, detail string)
}

const maxOverrideReason = 500

// releaseGuard checks a deployment the API is about to queue against the release policy of
// its project: who may release to production, and whether a freeze is active. It also takes
// the override an owner asked for (d.OverrideReason, set by the handler from the request).
// Missing approvals are not an error here: the orchestrator holds the deployment.
func (s *server) releaseGuard(r *http.Request, os store.OrgStore, d *core.Deployment) error {
	ctx := r.Context()
	d.OverrideReason = strings.TrimSpace(d.OverrideReason)
	if !d.IsRelease() {
		d.OverrideReason = ""
		return nil
	}
	svc, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		return err
	}
	env, err := os.Environment(ctx, d.EnvironmentID)
	if err != nil {
		return err
	}
	return s.guardReleaseTarget(r, os, d, svc, env)
}

// A fork or a sandbox publish may create its service atomically with the first deployment.
func (s *server) guardReleaseTarget(r *http.Request, os store.OrgStore, d *core.Deployment, svc *core.Service, env *core.Environment) error {
	ctx := r.Context()
	// An inbound script webhook has no member behind it; like a push, it is automation the
	// owners set up, and the freeze and the approvals still apply to it.
	m := membership(r)
	effRole := s.effectiveRole(r, svc.ProjectID)
	if env.Kind != core.EnvProduction {
		d.OverrideReason = ""
		if m != nil && !core.CanWriteEnv(effRole, env.Kind) {
			return forbidden("you do not have permission to deploy to this environment")
		}
		return nil
	}
	if !releasepolicy.Applies(svc) {
		d.OverrideReason = ""
		if m != nil && !core.CanWriteEnv(effRole, env.Kind) {
			return forbidden("you do not have permission to deploy this service to production")
		}
		return nil
	}
	p, err := releasepolicy.Effective(ctx, os, svc.ProjectID)
	if err != nil {
		return err
	}
	if m != nil && !releasepolicy.CanDeploy(p, effRole) {
		return forbidden(releasepolicy.DeployDenyMessage(p))
	}
	if p == nil {
		d.OverrideReason = "" // nothing to override
		return nil
	}
	if d.OverrideReason != "" {
		if m == nil || effRole != core.RoleOwner {
			return forbidden("only owners can release past the release policy")
		}
		if err := s.bearerNeeds(r, oauth.ScopeDeployApprove); err != nil {
			return err
		}
		if utf8.RuneCountInString(d.OverrideReason) > maxOverrideReason {
			return invalid("override_reason", "the reason is too long (500 characters at most)")
		}
	}
	if dec := releasepolicy.Evaluate(p, d, true, nil, s.now()); dec.Outcome == releasepolicy.Refuse {
		return &Error{Status: http.StatusConflict, Code: codeReleaseFrozen, Message: dec.Reason}
	}
	return nil
}

// releaseQueued records an override once its deployment is queued.
func (s *server) releaseQueued(r *http.Request, os store.OrgStore, d *core.Deployment) {
	if d.OverrideReason == "" {
		return
	}
	s.audit(r, os, "deployment.override", "deployment:"+d.ID, map[string]any{"service_id": d.ServiceID, "reason": d.OverrideReason})
	s.releaseNotice(r.Context(), os, d, "override", d.OverrideReason)
}

func (s *server) releaseNotice(ctx context.Context, os store.OrgStore, d *core.Deployment, phase, detail string) {
	if s.d.Releases == nil {
		return
	}
	svc, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		return
	}
	env, err := os.Environment(ctx, d.EnvironmentID)
	if err != nil {
		return
	}
	s.d.Releases.ReleaseEvent(os.OrgID(), *d, *svc, *env, phase, detail)
}

type frozenView struct {
	Name  string    `json:"name"`
	Until time.Time `json:"until"`
}

type releasePolicyView struct {
	// Policy is what is stored for this scope (the org default, or the project's own).
	Policy *core.ReleasePolicy `json:"policy"`
	// Effective and Source are set for a project: the policy that applies to it, and where it
	// comes from ("project", "org" or "none").
	Effective *core.ReleasePolicy `json:"effective,omitempty"`
	Source    string              `json:"source,omitempty"`
	Frozen    *frozenView         `json:"frozen"`
}

func (s *server) frozen(p *core.ReleasePolicy) *frozenView {
	if w, until, ok := releasepolicy.ActiveFreeze(p, s.now()); ok {
		return &frozenView{Name: w.Name, Until: until}
	}
	return nil
}

func (s *server) releasePolicyView(ctx context.Context, os store.OrgStore, projectID string) (*releasePolicyView, error) {
	own, err := os.ReleasePolicy(ctx, projectID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if errors.Is(err, core.ErrNotFound) {
		own = nil
	}
	v := &releasePolicyView{Policy: own}
	if projectID == "" {
		v.Frozen = s.frozen(own)
		return v, nil
	}
	if v.Effective, err = releasepolicy.Effective(ctx, os, projectID); err != nil {
		return nil, err
	}
	switch {
	case own != nil:
		v.Source = "project"
	case v.Effective != nil:
		v.Source = "org"
	default:
		v.Source = "none"
	}
	v.Frozen = s.frozen(v.Effective)
	return v, nil
}

// releaseScope resolves the route's policy scope: "" for the org default, else the project.
func (s *server) releaseScope(r *http.Request, os store.OrgStore) (string, error) {
	id := chi.URLParam(r, "project")
	if id == "" {
		return "", nil
	}
	p, err := os.Project(r.Context(), id)
	if err != nil {
		return "", err
	}
	return p.ID, nil
}

// getReleasePolicy is GET /orgs/{org}/release-policy and
// GET /orgs/{org}/projects/{project}/release-policy.
func (s *server) getReleasePolicy(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	projectID, err := s.releaseScope(r, os)
	if err == nil {
		var v *releasePolicyView
		if v, err = s.releasePolicyView(r.Context(), os, projectID); err == nil {
			writeJSON(w, http.StatusOK, v)
			return
		}
	}
	s.writeError(w, r, err)
}

// putReleasePolicy is PUT on the same routes (owner).
func (s *server) putReleasePolicy(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	projectID, err := s.releaseScope(r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// Only what a client sets: a body that echoes the server's stamps (updated_at, even an
	// empty one) must not fail to decode or be taken at its word.
	var in struct {
		Deployers             core.Role           `json:"deployers"`
		DeployerRoles         []core.Role         `json:"deployer_roles"`
		RequiredApprovals     int                 `json:"required_approvals"`
		Approvers             core.Role           `json:"approvers"`
		ApproverRoles         []core.Role         `json:"approver_roles"`
		ForbidSelfApproval    bool                `json:"forbid_self_approval"`
		RollbackNeedsApproval bool                `json:"rollback_needs_approval"`
		ApprovalTimeoutHours  int                 `json:"approval_timeout_hours"`
		Freezes               []core.FreezeWindow `json:"freezes"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	p := core.ReleasePolicy{OrgID: os.OrgID(), ProjectID: projectID, Deployers: in.Deployers, DeployerRoles: in.DeployerRoles,
		RequiredApprovals: in.RequiredApprovals, Approvers: in.Approvers, ApproverRoles: in.ApproverRoles,
		ForbidSelfApproval: in.ForbidSelfApproval, RollbackNeedsApproval: in.RollbackNeedsApproval,
		ApprovalTimeoutHours: in.ApprovalTimeoutHours, Freezes: in.Freezes, UpdatedBy: s.user(r).ID, UpdatedAt: s.now()}
	if err := releasepolicy.Validate(&p); err != nil {
		if fe, ok := errors.AsType[*releasepolicy.FieldError](err); ok {
			err = invalid(fe.Field, fe.Message)
		}
		s.writeError(w, r, err)
		return
	}
	if err := os.PutReleasePolicy(ctx, &p); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "release_policy.update", releaseTarget(projectID), map[string]any{"deployers": p.Deployers, "deployer_roles": p.DeployerRoles,
		"required_approvals": p.RequiredApprovals, "approvers": p.Approvers, "approver_roles": p.ApproverRoles,
		"forbid_self_approval": p.ForbidSelfApproval, "rollback_needs_approval": p.RollbackNeedsApproval,
		"approval_timeout_hours": p.ApprovalTimeoutHours, "freezes": len(p.Freezes)})
	s.reevaluateAwaiting(ctx, os)
	v, err := s.releasePolicyView(ctx, os, projectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// deleteReleasePolicy is DELETE on the same routes (owner): a project falls back to the org
// default, the org to no policy.
func (s *server) deleteReleasePolicy(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	projectID, err := s.releaseScope(r, os)
	if err == nil {
		err = os.DeleteReleasePolicy(ctx, projectID)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "release_policy.delete", releaseTarget(projectID), nil)
	s.reevaluateAwaiting(ctx, os)
	noContent(w)
}

func releaseTarget(projectID string) string {
	if projectID == "" {
		return "org"
	}
	return "project:" + projectID
}

// reevaluateAwaiting releases the org's held deployments that the policies no longer hold
// (a policy was removed, or needs fewer approvals than a deployment already has).
func (s *server) reevaluateAwaiting(ctx context.Context, os store.OrgStore) {
	ds, err := os.AwaitingDeployments(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "release policy: list held deployments", "err", err)
		return
	}
	released := false
	for i := range ds {
		d := &ds[i]
		svc, err := os.Service(ctx, d.ServiceID)
		if err != nil {
			continue
		}
		dec, err := releasepolicy.Check(ctx, os, d, svc, s.now())
		if err != nil || dec.Outcome != releasepolicy.Allow {
			continue // still short of approvals, or frozen: the sweep releases it when it may go
		}
		if s.release(ctx, os, d, "Released to the queue: the release policy changed.") == nil {
			released = true
		}
	}
	if released {
		s.kick()
	}
}

// release puts a held deployment back into the queue.
func (s *server) release(ctx context.Context, os store.OrgStore, d *core.Deployment, msg string) error {
	if err := os.SetDeploymentAwaiting(ctx, d.ID, time.Time{}); err != nil {
		return err
	}
	if err := os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: s.now(), Status: core.DeployQueued, Message: msg}); err != nil {
		s.log.WarnContext(ctx, "deploy event", "err", err)
	}
	d.AwaitingApproval, d.AwaitingSince = false, time.Time{}
	return nil
}

type approvalView struct {
	UserID   string    `json:"user_id"`
	UserName string    `json:"user_name,omitempty"`
	Decision string    `json:"decision"`
	Comment  string    `json:"comment,omitempty"`
	At       time.Time `json:"at"`
}

type approvalsView struct {
	Required  int            `json:"required"`
	Approved  int            `json:"approved"`
	Approvals []approvalView `json:"approvals"`
	// CanApprove: the caller may decide on this deployment now; Reason says why not.
	CanApprove bool   `json:"can_approve"`
	Reason     string `json:"reason,omitempty"`
}

// awaiting loads the route's deployment with its service and the policy that applies.
func (s *server) awaiting(r *http.Request, os store.OrgStore) (*core.Deployment, *core.Service, *core.ReleasePolicy, error) {
	ctx := r.Context()
	d, err := os.Deployment(ctx, chi.URLParam(r, "deployment"))
	if err != nil {
		return nil, nil, nil, err
	}
	svc, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		return nil, nil, nil, err
	}
	p, err := releasepolicy.Effective(ctx, os, svc.ProjectID)
	return d, svc, p, err
}

// listApprovals is GET /orgs/{org}/deployments/{deployment}/approvals.
func (s *server) listApprovals(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	d, svc, p, err := s.awaiting(r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	as, err := os.DeploymentApprovals(ctx, d.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	names := map[string]string{}
	if _, users, err := s.d.Store.Org(os.OrgID()).Members(ctx); err == nil {
		for _, u := range users {
			names[u.ID] = u.Name
			if u.Name == "" {
				names[u.ID] = u.Email
			}
		}
	}
	required, approved := releasepolicy.Approvals(p, d, as)
	v := approvalsView{Required: required, Approved: approved, Approvals: []approvalView{}}
	me := s.user(r).ID
	decided := false
	for _, a := range as {
		v.Approvals = append(v.Approvals, approvalView{UserID: a.UserID, UserName: names[a.UserID], Decision: a.Decision, Comment: a.Comment, At: a.At})
		decided = decided || a.UserID == me
	}
	switch {
	case !d.AwaitingApproval:
		v.Reason = "this deployment is not waiting for approval"
	case decided:
		v.Reason = "you already decided on this release"
	default:
		if err := releasepolicy.CanApprove(p, s.effectiveRole(r, svc.ProjectID), me, d); err != nil {
			v.Reason = err.Error()
		} else {
			v.CanApprove = true
		}
	}
	writeJSON(w, http.StatusOK, v)
}

type approvalReq struct {
	Comment string `json:"comment"`
}

// approveDeployment is POST /orgs/{org}/deployments/{deployment}/approve and rejectDeployment
// its /reject twin. Who may decide is the release policy's call (releasepolicy.CanApprove);
// bearer tokens need the deploy:approve scope, which is never granted by default, so an agent
// that can deploy cannot approve its own release.
func (s *server) approveDeployment(w http.ResponseWriter, r *http.Request) {
	s.decide(w, r, core.ApprovalApproved)
}

func (s *server) rejectDeployment(w http.ResponseWriter, r *http.Request) {
	s.decide(w, r, core.ApprovalRejected)
}

func (s *server) decide(w http.ResponseWriter, r *http.Request, decision string) {
	ctx := r.Context()
	os := s.org(r)
	d, svc, p, err := s.awaiting(r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req approvalReq
	if err := decodeOptional(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	req.Comment = strings.TrimSpace(req.Comment)
	if utf8.RuneCountInString(req.Comment) > maxOverrideReason {
		s.writeError(w, r, invalid("comment", "the comment is too long (500 characters at most)"))
		return
	}
	out, err := s.applyApprovalDecision(ctx, os, s.user(r), s.effectiveRole(r, svc.ProjectID), d, svc, p, decision, req.Comment, "")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out.Deployment)
}

type approvalOutcome struct {
	Deployment   *core.Deployment
	Summary      string
	StillPending bool // true when a partial approval was recorded and more approvals are still needed
	Approved     int
	Required     int
}

// applyApprovalDecision enforces authorization and performs the atomic CAS approval or rejection
// for both HTTP endpoints and signed ChatOps interaction webhooks.
func (s *server) applyApprovalDecision(ctx context.Context, os store.OrgStore, u *core.User, effRole core.Role, d *core.Deployment, svc *core.Service, p *core.ReleasePolicy, decision, comment, via string) (*approvalOutcome, error) {
	if !d.AwaitingApproval {
		return nil, conflict("this deployment is not waiting for approval")
	}
	if err := releasepolicy.CanApprove(p, effRole, u.ID, d); err != nil {
		return nil, forbidden(err.Error())
	}
	meta := map[string]any{"service_id": d.ServiceID}
	if via != "" {
		meta["via"] = via
	}
	actorName := u.Name
	if actorName == "" {
		actorName = u.Email
	}
	now := s.now()
	var (
		out          *core.Deployment
		summary      string
		released     bool
		stillPending bool
		approved     int
		required     int
	)
	unlock := lockApproval(d.ID)
	txErr := s.d.Store.Tx(ctx, func(tx store.Store) error {
		tos := tx.Org(os.OrgID())
		cur, err := tos.Deployment(ctx, d.ID)
		if err != nil {
			return err
		}
		if cur.Status != core.DeployQueued || !cur.AwaitingApproval {
			return conflict("this deployment is not waiting for approval any more")
		}
		if err := tos.AddDeploymentApproval(ctx, &core.DeploymentApproval{
			DeploymentID: d.ID, UserID: u.ID, Decision: decision, Comment: comment, At: now,
		}); err != nil {
			if errors.Is(err, core.ErrConflict) {
				return conflict("you already decided on this release")
			}
			return err
		}
		if decision == core.ApprovalRejected {
			msg := "Rejected by " + u.Email + "."
			if err := tos.RejectAwaitingDeployment(ctx, d.ID, msg, now); err != nil {
				if errors.Is(err, core.ErrConflict) {
					return conflict("this deployment is not waiting for approval any more")
				}
				return err
			}
			if err := tos.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: now, Status: core.DeployCancelled, Message: msg}); err != nil {
				s.log.WarnContext(ctx, "deploy event", "err", err)
			}
			summary = "Rejected by " + actorName
		} else {
			dec, err := releasepolicy.Check(ctx, tos, cur, svc, now)
			if err != nil {
				return err
			}
			as, err := tos.DeploymentApprovals(ctx, d.ID)
			if err != nil {
				return err
			}
			required, approved = releasepolicy.Approvals(p, cur, as)
			stillPending = approved < required
			msg := "Approved by " + u.Email + "."
			summary = "Approved by " + actorName
			switch {
			case stillPending && dec.Outcome == releasepolicy.Refuse:
				msg += " It deploys when the freeze ends. " + dec.Reason
				summary = fmt.Sprintf("Approved by %s (%d/%d approved — waiting for remaining approvals; frozen)", actorName, approved, required)
			case stillPending:
				msg += " " + dec.Reason
				summary = fmt.Sprintf("Approved by %s (%d/%d approved — waiting for remaining approvals)", actorName, approved, required)
			case dec.Outcome == releasepolicy.Refuse:
				// Approved, but frozen now: releasing it would only fail it at the gate. It stays
				// held and the sweep releases it when the freeze is over.
				msg += " It deploys when the freeze ends. " + dec.Reason
				if required > 1 {
					summary = fmt.Sprintf("Approved by %s (%d/%d approved — frozen)", actorName, approved, required)
				} else {
					summary += " (frozen)"
				}
			case required > 1:
				summary = fmt.Sprintf("Approved by %s (%d/%d approved)", actorName, approved, required)
			}
			if err := tos.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: now, Status: core.DeployQueued, Message: msg}); err != nil {
				s.log.WarnContext(ctx, "deploy event", "err", err)
			}
			if dec.Outcome == releasepolicy.Allow {
				if err := tos.SetDeploymentAwaiting(ctx, d.ID, time.Time{}); err != nil {
					if errors.Is(err, core.ErrConflict) {
						return conflict("this deployment is not waiting for approval any more")
					}
					return err
				}
				if err := tos.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: now, Status: core.DeployQueued, Message: "Released to the queue: approved."}); err != nil {
					s.log.WarnContext(ctx, "deploy event", "err", err)
				}
				released = true
			}
		}
		out, err = tos.Deployment(ctx, d.ID)
		return err
	})
	unlock()
	if txErr != nil {
		return nil, txErr
	}
	if decision == core.ApprovalRejected {
		s.kick()
		_ = s.auditActor(ctx, os, u.ID, "deployment.reject", "deployment:"+d.ID, meta)
		detail := actorName
		if comment != "" {
			detail += ": " + comment
		}
		s.releaseNotice(ctx, os, out, "rejected", detail)
	} else {
		_ = s.auditActor(ctx, os, u.ID, "deployment.approve", "deployment:"+d.ID, meta)
		if released {
			s.kick()
			s.releaseNotice(ctx, os, out, "approved", actorName)
		}
	}
	return &approvalOutcome{
		Deployment:   out,
		Summary:      summary,
		StillPending: stillPending,
		Approved:     approved,
		Required:     required,
	}, nil
}

func (s *server) auditActor(ctx context.Context, os store.OrgStore, actor, action, target string, meta map[string]any) error {
	if err := audit.Record(ctx, os, actor, action, target, meta); err != nil {
		s.log.ErrorContext(ctx, "audit", "action", action, "err", err)
		return err
	}
	return nil
}

// listAwaiting is GET /orgs/{org}/approvals: every deployment of the org held for approval.
func (s *server) listAwaiting(w http.ResponseWriter, r *http.Request) {
	ds, err := s.org(r).AwaitingDeployments(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(ds))
}
