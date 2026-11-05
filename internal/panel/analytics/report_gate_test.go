package analytics

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestReportGatePerUserWindow(t *testing.T) {
	now := testNow
	g := newReportGate(func() time.Time { return now })
	for i := range reportUserPerMinute {
		release, err := g.admit("org_1", "usr_1")
		if err != nil {
			t.Fatalf("admit %d: %v", i, err)
		}
		release()
	}
	if _, err := g.admit("org_1", "usr_1"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("over the user limit: err = %v, want ErrRateLimited", err)
	}
	if _, err := g.admit("org_1", "usr_2"); err != nil {
		t.Fatalf("other user blocked: %v", err)
	}
	now = now.Add(reportWindow)
	if _, err := g.admit("org_1", "usr_1"); err != nil {
		t.Fatalf("after the window: %v", err)
	}
}

func TestReportGatePerOrgConcurrency(t *testing.T) {
	g := newReportGate(func() time.Time { return testNow })
	var releases []func()
	for i := range reportOrgConcurrency {
		release, err := g.admit("org_1", fmt.Sprintf("usr_%d", i))
		if err != nil {
			t.Fatalf("admit %d: %v", i, err)
		}
		releases = append(releases, release)
	}
	if _, err := g.admit("org_1", "usr_new"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("over the org cap: err = %v, want ErrRateLimited", err)
	}
	if _, err := g.admit("org_2", "usr_new"); err != nil {
		t.Fatalf("other org blocked: %v", err)
	}
	releases[0]()
	releases[0]()
	release, err := g.admit("org_1", "usr_new")
	if err != nil {
		t.Fatalf("after a release: %v", err)
	}
	if _, err := g.admit("org_1", "usr_newer"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("double release freed two slots: err = %v", err)
	}
	release()
}

func TestReportRefusedWhenGateIsFull(t *testing.T) {
	e := newTestEnv(t)
	state := e.connect(t)
	if _, err := e.svc.Callback(context.Background(), CallbackRequest{UserID: "usr_1", State: state, Code: "code_ok", Iss: e.evu.srv.URL}); err != nil {
		t.Fatal(err)
	}
	for range reportUserPerMinute {
		release, err := e.svc.reports.admit("org_1", "usr_1")
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	_, err := e.svc.Report(context.Background(), ReportRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1", Card: "overview",
	})
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
	if len(e.evu.reportBodies) != 0 {
		t.Fatal("upstream called although the gate refused the call")
	}
}
