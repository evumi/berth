package gate

import (
	"context"
	"net/url"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// A member limited to selected projects reaches the protected previews of those projects only.
func TestAuthorizeFollowsProjectIsolation(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	carl := &core.User{Email: "carl@example.com", Name: "Carl", PasswordHash: "x"}
	must(t, w.db.System().CreateUser(ctx, carl))
	os := w.db.Org(w.alpha.ID)
	must(t, os.AddMemberWithScope(ctx, carl.ID, core.RoleEng, core.ScopeSelectedProjects))
	cookie := w.session(t, carl)
	q := url.Values{"host": {w.prHost}, "rd": {"/"}, "state": {state}}

	if rec := w.authorize(t, q, cookie); rec.Code != 403 {
		t.Fatalf("without a grant on the project: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	must(t, os.PutProjectMembership(ctx, &core.ProjectMembership{ProjectID: w.project.ID, UserID: carl.ID, Role: core.RoleViewer}))
	if rec := w.authorize(t, q, cookie); rec.Code != 302 {
		t.Fatalf("with a grant on the project: %d", rec.Code)
	}
}
