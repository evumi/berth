package deploy

import (
	"context"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// mintingSource mints per-build credentials (a GitLab deploy token) and records releases.
type mintingSource struct {
	cloneSource
	mu       sync.Mutex
	minted   []string
	released []string
}

func (m *mintingSource) GitBuildCredentials(_ context.Context, _ *core.Service, depID string) (string, string, string, func(), bool, error) {
	m.mu.Lock()
	m.minted = append(m.minted, depID)
	m.mu.Unlock()
	return "https://gitlab.example/acme/web.git", "gitlab+deploy-token-7", "gldt-per-build", func() {
		m.mu.Lock()
		m.released = append(m.released, depID)
		m.mu.Unlock()
	}, true, nil
}

// A build with per-build credentials sends them (user included) instead of the clone source's
// long-lived token, redacts them, and releases them once the build is over.
func TestBuildUsesPerBuildCredentials(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	src := &mintingSource{}
	e.tokens = src
	e.start()
	e.service("svc_gl", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://attacker.example/x.git", Branch: "main", GitConnectionID: "gcn_1", GitRepoID: 55}
	})
	d := e.queue("svc_gl", nil)
	e.wait(d.ID, core.DeployLive)
	b := e.agents.cmds("build")[0].msg.GetBuild()
	if b.RepoUrl != "https://gitlab.example/acme/web.git" || b.GitToken != "gldt-per-build" || b.GitUser != "gitlab+deploy-token-7" {
		t.Fatalf("build repo %q user %q token %q", b.RepoUrl, b.GitUser, b.GitToken)
	}
	redacted := false
	for _, v := range b.Redact {
		redacted = redacted || v == "gldt-per-build"
	}
	if !redacted {
		t.Fatal("the per-build token is not in the redaction list")
	}
	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.minted) != 1 || src.minted[0] != d.ID || len(src.released) != 1 || src.released[0] != d.ID {
		t.Fatalf("minted %v released %v", src.minted, src.released)
	}
}
