package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/deploy"
)

// DatabasePromoter assesses and runs the operator-confirmed promotion of a PostgreSQL or MySQL
// replica when the primary's node is lost (deploy.Orchestrator). Nil: 503.
type DatabasePromoter interface {
	AssessForcedPromotion(ctx context.Context, orgID, serviceID, envID string) (*deploy.PromotionAssessment, error)
	ForcePromote(ctx context.Context, req deploy.PromotionRequest) (*deploy.PromotionOutcome, error)
}

// promotionError turns the orchestrator's refusals into API errors: a refusal changed nothing
// (409), a wrong confirmation names the exact phrase (422).
func promotionError(err error) error {
	if r, ok := errors.AsType[*deploy.PromotionRefusal](err); ok {
		return conflict(strings.Join(r.Reasons, "; "))
	}
	if c, ok := errors.AsType[*deploy.PromotionConfirmError](err); ok {
		return invalid("confirm", c.Error())
	}
	return err
}

// promotionScope loads the service and environment a forced promotion is for.
func (s *server) promotionScope(w http.ResponseWriter, r *http.Request) (string, string, string, bool) {
	ctx := r.Context()
	os := s.org(r)
	svc, env, err := s.serviceEnv(ctx, r, os)
	if err != nil {
		s.writeError(w, r, err)
		return "", "", "", false
	}
	if !databases.IsCluster(svc) || (svc.Source.DatabaseKind != "postgres" && svc.Source.DatabaseKind != "mysql") {
		s.writeError(w, r, invalid("service", "forced promotion applies to replicated PostgreSQL and MySQL databases; Redis and libSQL fail over by themselves and MongoDB elects"))
		return "", "", "", false
	}
	if s.d.Promoter == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return "", "", "", false
	}
	return os.OrgID(), svc.ID, env.ID, true
}

// databasePromotion is GET /orgs/{org}/services/{service}/database/promotion: whether a forced
// promotion may run now, why not, and what promoting each replica would lose. It changes nothing.
func (s *server) databasePromotion(w http.ResponseWriter, r *http.Request) {
	orgID, svcID, envID, ok := s.promotionScope(w, r)
	if !ok {
		return
	}
	a, err := s.d.Promoter.AssessForcedPromotion(r.Context(), orgID, svcID, envID)
	if err != nil {
		s.writeError(w, r, promotionError(err))
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// databasePromote is POST /orgs/{org}/services/{service}/database/promote (owner): promote a
// replica of a database whose primary's node is lost. The panel refuses unless that node has been
// out of contact past the grace, no member claims to be the primary or still streams from it, and
// the chosen replica is the most advanced reachable one (or the owner accepted the measured loss
// and typed its phrase).
func (s *server) databasePromote(w http.ResponseWriter, r *http.Request) {
	orgID, svcID, envID, ok := s.promotionScope(w, r)
	if !ok {
		return
	}
	var req struct {
		Member         *int   `json:"member"`
		Confirm        string `json:"confirm"`
		AcceptDataLoss bool   `json:"accept_data_loss"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Member == nil || *req.Member < 0 {
		s.writeError(w, r, invalid("member", "member is the ordinal of the replica to promote"))
		return
	}
	out, err := s.d.Promoter.ForcePromote(r.Context(), deploy.PromotionRequest{OrgID: orgID, ServiceID: svcID, EnvironmentID: envID,
		Member: *req.Member, Confirm: req.Confirm, AcceptDataLoss: req.AcceptDataLoss})
	meta := map[string]any{"environment_id": envID, "member": *req.Member, "accept_data_loss": req.AcceptDataLoss}
	if err != nil {
		perr := promotionError(err)
		if _, refused := errors.AsType[*Error](perr); !refused {
			// Not a refusal: the promotion may have begun, so the attempt is on record.
			s.audit(r, s.org(r), "database.promote_failed", "service:"+svcID, meta)
		}
		s.writeError(w, r, perr)
		return
	}
	meta["from"], meta["loss"], meta["unit"], meta["reseed"], meta["warnings"] = out.From, out.Loss, out.Unit, out.Reseed, len(out.Warnings)
	s.audit(r, s.org(r), "database.promote", "service:"+svcID, meta)
	writeJSON(w, http.StatusOK, out)
}
