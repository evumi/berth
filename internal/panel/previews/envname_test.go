package previews

import (
	"testing"

	"github.com/evumi/berth/internal/panel/gitprovider"
)

func TestFallbackEnvNameSeparatesConnections(t *testing.T) {
	gh := fallbackEnvName(gitprovider.PullRequestEvent{Number: 3, RepoID: 42})
	a := fallbackEnvName(gitprovider.PullRequestEvent{Number: 3, RepoID: 42, ConnectionID: "gcn_aaaaaaaaaaaaaaaaaaaa"})
	b := fallbackEnvName(gitprovider.PullRequestEvent{Number: 3, RepoID: 42, ConnectionID: "gcn_bbbbbbbbbbbbbbbbbbbb"})
	if gh != "pr-3-r42" {
		t.Fatalf("GitHub name changed: %s", gh)
	}
	if a == gh || b == gh || a == b {
		t.Fatalf("names collide: %s %s %s", gh, a, b)
	}
	if a != "pr-3-r42-aaaaaaaa" {
		t.Fatalf("got %s", a)
	}
}
