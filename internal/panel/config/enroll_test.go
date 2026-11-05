package config

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestAgentsEnrollURL(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	st := f.st.Org("org1")
	for _, sv := range []*core.Service{
		{ID: "svc_app", ProjectID: "prj1", Slug: "app", Integration: "evumi"},
		{ID: "svc_web", ProjectID: "prj1", Slug: "web"},
	} {
		if err := st.CreateService(ctx, sv); err != nil {
			t.Fatal(err)
		}
	}
	const want = "https://panel.example.com/api/v1/integrations/evumi/enroll"
	for _, tc := range []struct {
		name, svc, env, public string
		publicFunc             func() string
		want                   string
	}{
		{"production integration service", "svc_app", f.prod1.ID, "https://panel.example.com", nil, want},
		{"public URL func wins, trailing slash trimmed", "svc_app", f.prod1.ID, "https://old.example", func() string { return "https://panel.example.com/" }, want},
		{"preview of integration service", "svc_app", f.prev1.ID, "https://panel.example.com", nil, ""},
		{"production service without integration", "svc_web", f.prod1.ID, "https://panel.example.com", nil, ""},
		{"no public URL", "svc_app", f.prod1.ID, "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ag := Agents{Inner: f.send, Service: f.svc, PublicURL: tc.public, PublicURLFunc: tc.publicFunc}
			run := &agentpb.RunContainer{InstanceId: "i1", Network: "berth-env_prj1",
				Labels: map[string]string{"berth.org": "org1", "berth.env": tc.env, "berth.service": tc.svc}}
			if _, err := ag.Send(ctx, "nA", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: run}}); err != nil {
				t.Fatal(err)
			}
			f.send.mu.Lock()
			env := f.send.msgs["nA"][len(f.send.msgs["nA"])-1].GetRun().GetEnv()
			f.send.mu.Unlock()
			if got, ok := env[EnvEnrollURL]; got != tc.want || ok != (tc.want != "") {
				t.Fatalf("%s = %q (set %v), want %q", EnvEnrollURL, got, ok, tc.want)
			}
			if env[EnvToken] == "" {
				t.Fatal("config token missing")
			}
		})
	}
}
