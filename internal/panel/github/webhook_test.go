package github_test

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type jobSink struct{ got []github.WorkflowJobEvent }

func (s *jobSink) HandleWorkflowJob(_ context.Context, _ string, ev github.WorkflowJobEvent) error {
	s.got = append(s.got, ev)
	return nil
}

// Which runner GitHub used is the only way to know which machine a job is on.
func TestWorkflowJobEventCarriesRunnerName(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(testDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.System().CreateUser(ctx, &core.User{ID: "usr_1", Email: "a@example.com", PasswordHash: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := db.System().CreateOrg(ctx, &core.Org{ID: "org_a", Name: "A", Slug: "orga01"}, "usr_1", &core.OrgKey{OrgID: "org_a", KEKVersion: 1, WrappedDEK: []byte("k")}); err != nil {
		t.Fatal(err)
	}
	if err := db.Org("org_a").AddInstallation(ctx, &core.GitHubInstallation{InstallationID: 7, AccountLogin: "acme"}); err != nil {
		t.Fatal(err)
	}
	sink := &jobSink{}
	wh := &github.Webhook{Store: db, WorkflowJobs: sink}
	if err := wh.Handle(ctx, "workflow_job", []byte(`{"action":"in_progress","installation":{"id":7},
		"repository":{"id":10,"full_name":"acme/web","private":true},
		"workflow_job":{"id":1,"run_id":2,"runner_name":"berth-mls_abc","labels":["berth"]}}`)); err != nil {
		t.Fatal(err)
	}
	if len(sink.got) != 1 || sink.got[0].RunnerName != "berth-mls_abc" {
		t.Fatalf("events = %+v", sink.got)
	}
}
