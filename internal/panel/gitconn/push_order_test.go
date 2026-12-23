package gitconn

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitprovider"
)

// askClock notes when the instance was asked for a branch head.
type askClock struct {
	gitprovider.Client
	asked *time.Time
}

func (c askClock) BranchHead(ctx context.Context, repo *gitprovider.Repo, branch string) (string, error) {
	*c.asked = time.Now()
	time.Sleep(5 * time.Millisecond) // the answer takes a while
	return c.Client.BranchHead(ctx, repo, branch)
}

// Pushes are ordered by PushedAt. A head is only known to be current as of when the instance
// was asked: a later stamp would let a slow answer about an older commit outrank a newer push.
func TestPushIsStampedBeforeTheHeadIsAsked(t *testing.T) {
	var asked time.Time
	f := newFx(t, func(c *Config) {
		inner := c.NewClient
		c.NewClient = func(p core.GitProvider, baseURL, token string, hc *http.Client) (gitprovider.Client, error) {
			cl, err := inner(p, baseURL, token, hc)
			return askClock{cl, &asked}, err
		}
	})
	f.glRepo(55, "acme/web")
	conn := f.glConn()
	const sha = "1111111111111111111111111111111111111111"
	f.gl.SetBranch(55, "main", sha)
	ev := &gitprovider.PushEvent{ConnectionID: conn.ID, RepoID: 55, Branch: "main", SHA: sha}
	current, err := f.m.pushIsHead(context.Background(), conn, ev)
	if err != nil || !current {
		t.Fatalf("current %v, err %v", current, err)
	}
	if ev.PushedAt.IsZero() || ev.PushedAt.After(asked) {
		t.Fatalf("stamped %s after asking", ev.PushedAt.Sub(asked))
	}
}
