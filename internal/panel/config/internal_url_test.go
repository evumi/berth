package config

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestInternalURL(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"", ""}, {" https://Panel.internal/ ", "https://panel.internal"},
		{"https://10.1.2.3:8443", "https://10.1.2.3:8443"},
		{"https://[fd7a:115c:a1e0::1]", "https://[fd7a:115c:a1e0::1]"},
	} {
		got, err := InternalURL(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("internal origin: got %q, %v; want %q", got, err, tc.want)
		}
	}
	for _, raw := range []string{"http://10.0.0.1:7000", "//panel.internal", "https:///missing", "https://user:private-secret@panel.internal", "https://panel.internal/?key=private-secret", "https://panel.internal/?", "https://panel.internal/#", "https://panel.internal/api", "https://panel.internal/%2f", "https://panel.internal:0", "https://panel.internal:65536", "https://panel.internal:", "https://panel.internal\\other", "https://[fe80::1%25eth0]", "https://169.254.169.254", "https://127.0.0.1:443", "https://[::ffff:127.0.0.1]", "https://[::]", "https://[ff02::1]", "https://localhost", "https://api.localhost."} {
		if got, err := InternalURL(raw); err == nil || got != "" || strings.Contains(err.Error(), "private-secret") {
			t.Fatalf("unsafe internal origin accepted or exposed: value empty=%v err=%v", got == "", err)
		}
	}
}

func TestAgentsPreferExplicitInternalFallbackForContainersAndJobs(t *testing.T) {
	f := setup(t)
	public := "https://public.example"
	a := Agents{Inner: f.send, Service: f.svc, PublicURL: "https://old.example", PublicURLFunc: func() string { return public }}
	for _, internal := range []string{"", "https://panel.internal"} {
		a.InternalURL = internal
		for _, job := range []bool{false, true} {
			run := &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.env": f.prod1.ID}}
			cmd := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: run}}
			if job {
				cmd.Cmd = &agentpb.PanelMessage_RunJob{RunJob: &agentpb.RunJob{Container: run}}
			}
			if _, err := a.Send(context.Background(), "node", cmd); err != nil {
				t.Fatal(err)
			}
			last := f.send.msgs["node"][len(f.send.msgs["node"])-1]
			got := last.GetRun()
			if job {
				got = last.GetRunJob().GetContainer()
			}
			want := public
			if internal != "" {
				want = internal
			}
			if got.GetEnv()[EnvURL] != want || !got.GetConfigGateway() || got.GetEnv()[EnvToken] == "" {
				t.Fatal("fallback precedence changed or local gateway/token was not retained")
			}
			if run.GetEnv()[EnvURL] != "" || run.GetEnv()[EnvToken] != "" {
				t.Fatal("caller request mutated")
			}
			public = "https://changed-public.example"
		}
	}
	wrongOrg := &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org2", "berth.env": f.prod1.ID}}
	if got := a.prepare(context.Background(), "node", wrongOrg); got != nil {
		t.Fatal("internal fallback injected another organization's token")
	}
}

func TestInternalConfigRequestsRemainTokenScoped(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for _, tc := range []struct{ org, env, doc string }{
		{"org1", f.prod1.ID, `{"tenant":"one"}`}, {"org2", f.prod2.ID, `{"tenant":"two"}`},
	} {
		if _, _, err := f.svc.Put(ctx, tc.org, tc.env, []byte(tc.doc), 0, "u"); err != nil {
			t.Fatal(err)
		}
		token, err := f.svc.Token(ctx, tc.org, tc.env)
		if err != nil {
			t.Fatal(err)
		}
		for _, remote := range []string{"10.0.0.2:1000", "100.64.0.2:1000", "[fd00::2]:1000", "203.0.113.2:1000"} {
			r := httptest.NewRequest("GET", "https://panel.internal/v1/config", nil)
			r.RemoteAddr = remote
			r.Header.Set("X-Forwarded-For", "10.0.0.1")
			r.Header.Set("Origin", "https://unrelated.example")
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			f.svc.PublicHandler().ServeHTTP(w, r)
			if w.Code != 200 || strings.TrimSpace(w.Body.String()) != tc.doc {
				t.Fatalf("internal request crossed token scope: status=%d body=%s", w.Code, w.Body.String())
			}
			r.Header.Del("Authorization")
			w = httptest.NewRecorder()
			f.svc.PublicHandler().ServeHTTP(w, r)
			if w.Code != 401 {
				t.Fatalf("private source or forwarded header bypassed authentication: %d", w.Code)
			}
		}
	}
}
