package config

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSandboxStartupAndUpdate(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.Path+" "+string(raw))
		if r.URL.Path == "/api/v1/orgs/org_1/projects/prj_1/sandboxes/sbx_1/processes" {
			io.WriteString(w, `{"items":[{"id":"startup","status":"backoff","restart_count":3,"next_restart_at":"2027-01-01T00:00:05Z"}]}`)
			return
		}
		io.WriteString(w, `{"id":"sbx_1","startup":{"argv":["serve"],"cwd":"/home/user","env":[{"key":"K","last4":"1234"}],"restart":"always","status":{"state":"exited","exit_code":0,"restart_count":2}}}`)
	}))
	defer srv.Close()

	ctx := context.Background()
	c := NewSandboxClient(srv.URL, "org_1", "tok", WithSandboxProject("prj_1"))
	sbx, err := c.Create(ctx, SandboxCreateOptions{Startup: &SandboxStartupInput{Argv: []string{"serve"}, Env: map[string]string{"K": "v"}}})
	if err != nil {
		t.Fatal(err)
	}
	st := sbx.Startup
	if st == nil || st.Status == nil || st.Status.ExitCode == nil || *st.Status.ExitCode != 0 || st.Status.RestartCount != 2 || st.Env[0].Last4 != "1234" {
		t.Fatalf("startup = %+v", st)
	}
	image, cred := "ghcr.io/acme/app:2", ""
	if _, err := c.Update(ctx, "sbx_1", SandboxUpdateOptions{Image: &image, RegistryCredentialID: &cred}); err != nil {
		t.Fatal(err)
	}
	procs, err := c.ListProcesses(ctx, "sbx_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(procs) != 1 || procs[0].RestartCount != 3 || procs[0].NextRestartAt.IsZero() {
		t.Fatalf("processes = %+v", procs)
	}
	base := "/api/v1/orgs/org_1/projects/prj_1/sandboxes"
	want := []string{
		"POST " + base + ` {"startup":{"argv":["serve"],"env":{"K":"v"}}}`,
		"PATCH " + base + `/sbx_1 {"image":"ghcr.io/acme/app:2","registry_credential_id":""}`,
	}
	for i, w := range want {
		if seen[i] != w {
			t.Errorf("request %d = %q, want %q", i, seen[i], w)
		}
	}
	if _, err := c.Update(ctx, " ", SandboxUpdateOptions{}); err == nil {
		t.Error("Update with an empty ID succeeded")
	}
}
