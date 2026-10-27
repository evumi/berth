package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/github/githubtest"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/updates"
)

func TestUpdateCredentialsPlatformScopeAndRevocation(t *testing.T) {
	ctx := context.Background()
	gh := githubtest.New(t)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	platform, tenant := mkOrg(t, db, "platform"), mkOrg(t, db, "tenant")
	bind := func(org string, id int64, repoID int64) {
		t.Helper()
		gh.AddInstallation(id, "evumi", time.Now(), githubtest.Repo{ID: repoID, FullName: "evumi/berth"}, githubtest.Repo{ID: 99, FullName: "evumi/private-app"})
		if err := db.Org(org).AddInstallation(ctx, &core.GitHubInstallation{InstallationID: id, AccountLogin: "evumi"}); err != nil {
			t.Fatal(err)
		}
	}
	bind(tenant.ID, 200, 22)
	clk := &clock{t: time.Now()}
	app := newApp(t, gh, clk)
	p := github.NewUpdateCredentials(app, db, gh.URL)
	assertCode := func(err error, code string) {
		t.Helper()
		var ce *updates.CheckError
		if !errors.As(err, &ce) || ce.Code != code || strings.Contains(err.Error(), "ghs_") {
			t.Fatalf("error: %v, want %s", err, code)
		}
	}
	_, _, err = p.Resolve(ctx, "evumi/berth", 0, 0, false)
	assertCode(err, updates.CodeAppUnavailable)
	_, _, err = p.Resolve(ctx, "evumi/berth", 200, 22, false)
	assertCode(err, updates.CodeAppUnavailable)
	if len(gh.TokenRequests()) != 0 {
		t.Fatal("tenant installation was consulted")
	}
	bind(platform.ID, 100, 11)
	item, tok, err := p.Resolve(ctx, "EVUMI/berth", 0, 0, false)
	if err != nil || tok == "" || item.InstallationID != 100 || item.RepoID != 11 {
		t.Fatalf("auto: %+v %v", item, err)
	}
	for _, req := range gh.TokenRequests() {
		if req.InstallationID != 100 {
			t.Fatal("tenant token minted")
		}
		if req.Permissions["contents"] != "" && (!reflect.DeepEqual(req.RepositoryIDs, []int64{11}) || !reflect.DeepEqual(req.Permissions, map[string]string{"contents": "read"})) {
			t.Fatalf("scope: %+v", req)
		}
	}
	choices, err := p.List(ctx, "evumi/berth")
	if err != nil || choices.OrgID != platform.ID || len(choices.Items) != 1 {
		t.Fatalf("list: %+v %v", choices, err)
	}
	encoded, _ := json.Marshal(choices)
	if strings.Contains(string(encoded), tok) {
		t.Fatal("list leaked token")
	}
	_, _, err = p.Resolve(ctx, "evumi/berth", 100, 99, false)
	assertCode(err, updates.CodeAppUnavailable)
	_, _, err = p.Resolve(ctx, "evumi/berth-other", 0, 0, false)
	assertCode(err, updates.CodeAppUnavailable)
	_, refreshed, err := p.Resolve(ctx, "evumi/berth", 100, 11, true)
	if err != nil || refreshed == tok {
		t.Fatalf("refresh did not replace token: %v", err)
	}
	clk.Add(56 * time.Minute)
	_, expired, err := p.Resolve(ctx, "evumi/berth", 100, 11, false)
	if err != nil || expired == refreshed {
		t.Fatalf("near-expiry token reused: %v", err)
	}
	gh.SetSuspended(100, true)
	_, _, err = p.Resolve(ctx, "evumi/berth", 100, 11, false)
	assertCode(err, updates.CodeAppUnavailable)
	gh.SetSuspended(100, false)
	gh.SetContentsPermission(100, "")
	_, _, err = p.Resolve(ctx, "evumi/berth", 100, 11, false)
	assertCode(err, updates.CodeAppUnavailable)
	gh.SetContentsPermission(100, "write") // broader installation grant is narrowed when minted
	if _, _, err = p.Resolve(ctx, "evumi/berth", 100, 11, false); err != nil {
		t.Fatal(err)
	}
	if err := db.Org(platform.ID).DeleteInstallation(ctx, 100); err != nil {
		t.Fatal(err)
	}
	before := len(gh.TokenRequests())
	_, _, err = p.Resolve(ctx, "evumi/berth", 100, 11, false)
	assertCode(err, updates.CodeAppUnavailable)
	if len(gh.TokenRequests()) != before {
		t.Fatal("unbound installation was used")
	}
}

func TestUpdateCredentialsAmbiguousAndAPIHost(t *testing.T) {
	ctx := context.Background()
	gh := githubtest.New(t)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	org := mkOrg(t, db, "platform")
	for _, id := range []int64{100, 101} {
		gh.AddInstallation(id, "evumi", time.Now(), githubtest.Repo{ID: 11, FullName: "evumi/berth"})
		if err := db.Org(org.ID).AddInstallation(ctx, &core.GitHubInstallation{InstallationID: id, AccountLogin: "evumi"}); err != nil {
			t.Fatal(err)
		}
	}
	app := newApp(t, gh, &clock{t: time.Now()})
	p := github.NewUpdateCredentials(app, db, gh.URL)
	_, _, err = p.Resolve(ctx, "evumi/berth", 0, 0, false)
	var ce *updates.CheckError
	if !errors.As(err, &ce) || ce.Code != updates.CodeAppAmbiguous {
		t.Fatalf("want explicit choice: %v", err)
	}
	item, _, err := p.Resolve(ctx, "evumi/berth", 101, 11, false)
	if err != nil || item.InstallationID != 101 {
		t.Fatalf("explicit: %+v %v", item, err)
	}
	p = github.NewUpdateCredentials(app, db, "https://another-api.example")
	before := len(gh.TokenRequests())
	_, _, err = p.Resolve(ctx, "evumi/berth", 101, 11, false)
	if err == nil || len(gh.TokenRequests()) != before {
		t.Fatal("App credential accepted for a different API")
	}
	// An unreachable second candidate must not turn an ambiguous choice into an automatic one.
	p = github.NewUpdateCredentials(app, db, gh.URL)
	gh.FailNext("GET /app/installations/101", 10)
	_, _, err = p.Resolve(ctx, "evumi/berth", 0, 0, false)
	if !errors.As(err, &ce) || ce.Code != updates.CodeNetwork {
		t.Fatalf("uncertain candidate silently skipped: %v", err)
	}
}
