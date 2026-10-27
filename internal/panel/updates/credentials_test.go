package updates

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

type fakeAppCredentials struct {
	calls  int
	id     int64
	repoID int64
	err    error
}

type blockingAppCredentials struct {
	fakeAppCredentials
	entered, release chan struct{}
}

func (a *blockingAppCredentials) Resolve(ctx context.Context, _ string, _, _ int64, _ bool) (AppInstallation, string, error) {
	close(a.entered)
	select {
	case <-a.release:
	case <-ctx.Done():
		return AppInstallation{}, "", ctx.Err()
	}
	return AppInstallation{InstallationID: 100, RepoID: 11, Account: "evumi"}, goodToken, nil
}

func TestAppCredentialDiscardedWhenExplicitTokenSavedDuringResolution(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f := newMgr(t, "v0.0.3")
	app := &blockingAppCredentials{entered: make(chan struct{}), release: make(chan struct{})}
	f.m.d.App = app
	done := make(chan error, 1)
	go func() {
		credential, err := f.m.requestCredential(ctx, false)
		if credential.Token != "" {
			t.Error("obsolete App token returned")
		}
		done <- err
	}()
	select {
	case <-app.entered:
	case <-ctx.Done():
		t.Fatal("resolution did not start")
	}
	if _, err := f.m.SetToken(ctx, goodToken, "admin"); err != nil {
		t.Fatal(err)
	}
	close(app.release)
	if err := <-done; err == nil {
		t.Fatal("superseded credential was usable")
	}
	s := f.m.Status(ctx)
	if s.Settings.TokenSource != "settings" || s.Settings.AppSelectedInstallationID != 0 {
		t.Fatalf("obsolete source visible: %+v", s.Settings)
	}
}

func (a *fakeAppCredentials) List(context.Context, string) (AppInstallations, error) {
	return AppInstallations{Configured: true, OrgID: "platform", Items: []AppInstallation{{InstallationID: 100, RepoID: 11, Account: "evumi"}}}, nil
}
func (a *fakeAppCredentials) Resolve(_ context.Context, _ string, id, repoID int64, _ bool) (AppInstallation, string, error) {
	a.calls++
	a.id, a.repoID = id, repoID
	return AppInstallation{InstallationID: 100, RepoID: 11, Account: "evumi"}, goodToken, a.err
}

func TestAppCredentialsAndExplicitTokenPriority(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.3")
	f.publish(t, "v0.0.5", true)
	app := &fakeAppCredentials{}
	f.m.d.App = app
	s := f.m.Check(ctx)
	if !s.Available || s.Settings.TokenSource != "app" || !s.Settings.TokenSet || s.Settings.TokenLast4 != "" || s.Settings.AppSelectedInstallationID != 100 {
		t.Fatalf("app status: %+v", s)
	}
	b, _ := json.Marshal(s)
	if bytes.Contains(b, []byte(goodToken)) {
		t.Fatal("app token leaked")
	}
	count := app.calls
	f.m.cfg.EnvToken = "bad-explicit-token"
	f.m.recheckSoon()
	s = f.m.Check(ctx)
	if s.ErrorCode != CodeTokenInvalid || s.Settings.TokenSource != "env" || app.calls != count {
		t.Fatal("explicit token silently fell back to App")
	}
	if _, err := f.m.SetToken(ctx, goodToken, "admin"); err != nil {
		t.Fatal(err)
	}
	s = f.m.Check(ctx)
	if !s.Available || s.Settings.TokenSource != "settings" || app.calls != count {
		t.Fatal("saved token did not take precedence")
	}
	f.m.d.Sealer = nil
	f.m.recheckSoon()
	s = f.m.Check(ctx)
	if s.ErrorCode != CodeTokenInvalid || s.Settings.TokenSource != "settings" || app.calls != count {
		t.Fatal("unreadable explicit token fell back")
	}
	f.m.d.Sealer = xorSealer{}
	f.m.cfg.EnvToken = ""
	if _, err := f.m.ClearToken(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	s = f.m.Check(ctx)
	if !s.Available || s.Settings.TokenSource != "app" || app.calls <= count {
		t.Fatal("clearing token did not restore App")
	}
	id := int64(100)
	if _, err := f.m.UpdateSettings(ctx, SettingsPatch{AppInstallationID: &id}, "admin"); err != nil {
		t.Fatal(err)
	}
	st, _ := f.store.UpdateSettings(ctx)
	if st.AppInstallationID != 100 || st.AppRepoID != 11 {
		t.Fatalf("selection not pinned to validated repo: %+v", st)
	}
	app.err = &CheckError{Code: CodeAppUnavailable, Msg: "installation unbound"}
	s = f.m.Check(ctx)
	if s.Available || s.ErrorCode != CodeAppUnavailable || s.Settings.TokenSet {
		t.Fatal("unbound App still usable")
	}
	id = 0
	if _, err := f.m.UpdateSettings(ctx, SettingsPatch{AppInstallationID: &id}, "admin"); err != nil {
		t.Fatal(err)
	}
	st, _ = f.store.UpdateSettings(ctx)
	if st.AppInstallationID != 0 || st.AppRepoID != 0 {
		t.Fatal("automatic mode retained pinned IDs")
	}
}

func TestAppClientRefreshesOnceAndDoesNotLeakAcrossHosts(t *testing.T) {
	ctx := context.Background()
	f := newFakeGitHub(t, goodToken)
	f.releases["v0.0.2"] = buildRelease(t, "v0.0.2", nil, []byte("panel"))
	c := testClient(f)
	var calls []bool
	c.Credential = func(_ context.Context, refresh bool) (Credential, error) {
		calls = append(calls, refresh)
		tok := "expired-app-token"
		if refresh {
			tok = goodToken
		}
		return Credential{Token: tok, Refreshable: true}, nil
	}
	r, err := c.Release(ctx, "", "v0.0.2")
	if err != nil || len(calls) != 2 || calls[0] || !calls[1] {
		t.Fatalf("refresh sequence: %v %v", calls, err)
	}
	var buf bytes.Buffer
	if err := c.Download(ctx, "", r.Assets[SumsAsset], &buf, 1<<20); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 4 || f.leaked {
		t.Fatal("asset reused stale token or forwarded authorization across hosts")
	}
	calls = nil
	c.Credential = func(_ context.Context, refresh bool) (Credential, error) {
		calls = append(calls, refresh)
		return Credential{Token: "revoked", Refreshable: true}, nil
	}
	_, err = c.Release(ctx, "", "v0.0.2")
	var ce *CheckError
	if !errors.As(err, &ce) || ce.Code != CodeTokenInvalid || len(calls) != 2 {
		t.Fatalf("unbounded retry: %v %v", calls, err)
	}
	calls = nil
	c.Credential = func(_ context.Context, refresh bool) (Credential, error) {
		calls = append(calls, refresh)
		return Credential{Token: "bad-explicit"}, nil
	}
	_, _ = c.Release(ctx, "", "v0.0.2")
	if len(calls) != 1 {
		t.Fatal("explicit token should not trigger App refresh")
	}
}

func TestAppDownloadsStillRequireValidSignature(t *testing.T) {
	ctx := context.Background()
	f := newFakeGitHub(t, goodToken)
	k := newTestKey(t)
	release := buildRelease(t, "v0.0.2", &k, []byte("panel v0.0.2"))
	f.releases["v0.0.2"] = release
	c := testClient(f)
	calls := 0
	c.Credential = func(context.Context, bool) (Credential, error) {
		calls++
		return Credential{Token: goodToken, Refreshable: true}, nil
	}
	r, err := c.Release(ctx, "", "v0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	options := stageOptions{Release: r, Arch: "amd64", DataDir: t.TempDir(), PublicKey: k.pub, Step: func(string) {}, Version: func(_ context.Context, path string) (string, error) {
		b, err := os.ReadFile(path)
		if string(b) != "panel v0.0.2" {
			t.Error("unexpected binary")
		}
		return "v0.0.2", err
	}}
	if _, err := stage(ctx, c, options); err != nil {
		t.Fatal(err)
	}
	if calls < 4 || f.leaked {
		t.Fatal("credential not obtained separately for assets or leaked")
	}
	release.assets[SigAsset] = newTestKey(t).sign(t, release.assets[SumsAsset])
	f.releases["v0.0.2"] = release
	options.DataDir = t.TempDir()
	if _, err := stage(ctx, c, options); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("App download bypassed signature: %v", err)
	}
}
