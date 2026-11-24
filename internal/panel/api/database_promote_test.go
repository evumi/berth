package api

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/store"
)

type fakePromoter struct {
	mu      sync.Mutex
	assess  []string // "org svc env"
	promote []deploy.PromotionRequest
	err     error
}

func (f *fakePromoter) AssessForcedPromotion(_ context.Context, orgID, serviceID, envID string) (*deploy.PromotionAssessment, error) {
	f.mu.Lock()
	f.assess = append(f.assess, orgID+" "+serviceID+" "+envID)
	f.mu.Unlock()
	return &deploy.PromotionAssessment{Kind: "postgres", Unit: "bytes", Primary: 0, Eligible: true, Blockers: []string{},
		Members: []deploy.PromotionMember{{Ordinal: 1, Role: core.DBReplica, Reachable: true, Promotable: true, Behind: 12, Confirm: "promote pg member 1 and lose 12 bytes"}}}, nil
}

func (f *fakePromoter) ForcePromote(_ context.Context, req deploy.PromotionRequest) (*deploy.PromotionOutcome, error) {
	f.mu.Lock()
	f.promote = append(f.promote, req)
	f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return &deploy.PromotionOutcome{Member: req.Member, From: 0, Loss: 12, Unit: "bytes", Reseed: []int{0}, Warnings: []string{}}, nil
}

func TestDatabaseForcedPromotionEndpoints(t *testing.T) {
	sw := newScaleWorld(t)
	base := sw.o
	var pg, redis databaseView
	sw.w.owner.must(201, "POST", base+"/projects/"+sw.w.project+"/services", map[string]any{"name": "pg", "source": map[string]any{"type": "database", "database_kind": "postgres"}}, &pg)
	sw.w.owner.must(201, "POST", base+"/projects/"+sw.w.project+"/services", map[string]any{"name": "cache", "source": map[string]any{"type": "database", "database_kind": "redis"}}, &redis)
	promotion, promote := base+"/services/"+pg.ID+"/database/promotion", base+"/services/"+pg.ID+"/database/promote"
	body := map[string]any{"member": 1, "confirm": "promote pg member 1 and lose 12 bytes", "accept_data_loss": true}

	// Without an orchestrator both answer 503.
	sw.w.owner.must(503, "GET", promotion, nil, nil)
	sw.w.owner.must(503, "POST", promote, body, nil)

	f := &fakePromoter{}
	sw.h.s.d.Promoter = f

	// The assessment is readable by every member; promoting is the owner's.
	var a deploy.PromotionAssessment
	sw.viewer.must(200, "GET", promotion, nil, &a)
	if !a.Eligible || len(a.Members) != 1 || a.Members[0].Confirm != "promote pg member 1 and lose 12 bytes" {
		t.Fatalf("assessment %+v", a)
	}
	if want := sw.w.orgA + " " + pg.ID + " " + sw.w.prod; len(f.assess) != 1 || f.assess[0] != want {
		t.Fatalf("assess calls %v, want %q", f.assess, want)
	}
	for _, c := range []*client{sw.viewer, sw.member} {
		if r := c.do("POST", promote, body); r.status != 403 {
			t.Fatalf("non-owner promote: %d %s", r.status, r.body)
		}
	}
	if len(f.promote) != 0 {
		t.Fatalf("a refused role reached the orchestrator: %+v", f.promote)
	}

	// Only PostgreSQL and MySQL; a body without a member is invalid.
	sw.w.owner.must(422, "GET", base+"/services/"+redis.ID+"/database/promotion", nil, nil)
	sw.w.owner.must(422, "POST", base+"/services/"+redis.ID+"/database/promote", body, nil)
	sw.w.owner.must(422, "POST", promote, map[string]any{"confirm": "x"}, nil)
	sw.w.owner.must(404, "POST", base+"/services/svc_nope/database/promote", body, nil)

	// The orchestrator's refusals: a refusal is a 409 that names why (and is not audited as a
	// failed attempt), a wrong phrase a 422 on confirm that names the phrase.
	f.err = &deploy.PromotionRefusal{Reasons: []string{"the primary's node is online"}}
	if r := sw.w.owner.do("POST", promote, body); r.status != 409 || r.errCode() != "conflict" || !strings.Contains(string(r.body), "the primary's node is online") {
		t.Fatalf("refusal: %d %s", r.status, r.body)
	}
	f.err = &deploy.PromotionConfirmError{Want: "promote pg member 1"}
	if r := sw.w.owner.do("POST", promote, body); r.status != 422 || !strings.Contains(string(r.body), "promote pg member 1") || !strings.Contains(string(r.body), `"confirm"`) {
		t.Fatalf("confirm: %d %s", r.status, r.body)
	}
	f.err = errors.New("proxy exploded")
	if r := sw.w.owner.do("POST", promote, body); r.status != 500 || strings.Contains(string(r.body), "exploded") {
		t.Fatalf("failure: %d %s", r.status, r.body)
	}
	f.err = nil

	var out deploy.PromotionOutcome
	sw.w.owner.must(200, "POST", promote, body, &out)
	if out.Member != 1 || out.Loss != 12 || len(out.Reseed) != 1 {
		t.Fatalf("outcome %+v", out)
	}
	last := f.promote[len(f.promote)-1]
	if last.OrgID != sw.w.orgA || last.ServiceID != pg.ID || last.EnvironmentID != sw.w.prod || last.Member != 1 || !last.AcceptDataLoss || last.Confirm != body["confirm"] {
		t.Fatalf("request %+v", last)
	}

	// Audited: the success and the failed attempt, without the confirm phrase or any error text.
	log, err := sw.h.db.Org(sw.w.orgA).AuditLog(context.Background(), 50, store.AuditCursor{})
	must(t, err)
	var ok, failed int
	for _, e := range log {
		switch e.Action {
		case "database.promote":
			ok++
			if !strings.Contains(e.Meta, `"member":1`) || !strings.Contains(e.Meta, `"loss":12`) || strings.Contains(e.Meta, "confirm") {
				t.Fatalf("audit meta %s", e.Meta)
			}
		case "database.promote_failed":
			failed++
			if strings.Contains(e.Meta, "exploded") {
				t.Fatalf("audit meta %s", e.Meta)
			}
		}
	}
	if ok != 1 || failed != 1 {
		t.Fatalf("audit: %d promotions, %d failures (refusals are not failures)", ok, failed)
	}
}

// Rule 2: another organization's service is "not found", whichever path names it, and the
// orchestrator is never asked.
func TestDatabaseForcedPromotionIsOrgScoped(t *testing.T) {
	sw := newScaleWorld(t)
	f := &fakePromoter{}
	sw.h.s.d.Promoter = f
	var pg databaseView
	sw.w.owner.must(201, "POST", sw.o+"/projects/"+sw.w.project+"/services", map[string]any{"name": "pg", "source": map[string]any{"type": "database", "database_kind": "postgres"}}, &pg)

	sw.h.createUser("b@example.com", "b password!")
	b := sw.h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	body := map[string]any{"member": 1, "confirm": "promote pg member 1"}
	for _, base := range []string{"/orgs/" + orgB.ID, sw.o} {
		b.must(404, "GET", base+"/services/"+pg.ID+"/database/promotion", nil, nil)
		b.must(404, "POST", base+"/services/"+pg.ID+"/database/promote", body, nil)
	}
	// The environment query cannot reach across either: an environment of org A under org B's
	// service id is not found.
	b.must(404, "GET", "/orgs/"+orgB.ID+"/services/"+pg.ID+"/database/promotion?environment="+sw.w.prod, nil, nil)
	if len(f.assess) != 0 || len(f.promote) != 0 {
		t.Fatalf("another organization reached the orchestrator: %v %+v", f.assess, f.promote)
	}
}
