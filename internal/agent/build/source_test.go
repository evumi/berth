package build

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"

	"github.com/evumi/berth/internal/agentpb"
)

// Builds may run git in the context (COPY .git, git rev-parse), and nothing prunes the node's
// state directory, so sources are neither stripped of .git nor kept there.
func TestSourceKeepsGitDirAndLeavesNoState(t *testing.T) {
	url := initLocalGitRepo(t, map[string]string{"Dockerfile": "FROM scratch\n"})
	state := t.TempDir()
	b := &Builder{cfg: Config{AllowLocalGit: true, StateDir: state, TempDir: t.TempDir()}}
	co, cleanup, err := b.prepareSource(context.Background(), &agentpb.Build{OrgId: "org", RepoUrl: url}, false, newLineWriter(NewRedactor(nil), nil))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	repo, err := git.PlainOpen(co.Dir)
	if err != nil {
		t.Fatalf("build context is not a git repository: %v", err)
	}
	if head, err := repo.Head(); err != nil || head.Hash().String() != co.CommitSHA {
		t.Fatalf("HEAD = %v, %v; want %s", head, err, co.CommitSHA)
	}
	if left, _ := os.ReadDir(state); len(left) != 0 {
		t.Fatalf("clone left %v in the state directory", left)
	}
}

func TestQueuedBuildsHoldBoundedCheckouts(t *testing.T) {
	url := initLocalGitRepo(t, map[string]string{"Dockerfile": "FROM scratch\n"})
	tmp := t.TempDir()
	b, err := New(Config{AllowLocalGit: true, TempDir: tmp})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.slots <- struct{}{} // another build is running
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const builds = 5
	waiting := make(chan struct{}, builds)
	var wg sync.WaitGroup
	for range builds {
		wg.Go(func() {
			var once sync.Once
			_, err := b.Build(ctx, &agentpb.Build{OrgId: "org", ProjectId: "prj", ServiceId: "svc", Image: "berth/svc:x", RepoUrl: url}, func(p []byte) {
				if strings.Contains(string(p), "waiting for another build") || strings.Contains(string(p), "waiting for queued builds") {
					once.Do(func() { waiting <- struct{}{} })
				}
			})
			if err == nil {
				t.Error("a cancelled build succeeded")
			}
		})
	}
	for range builds {
		select {
		case <-waiting:
		case <-time.After(30 * time.Second):
			t.Fatal("a build neither queued nor failed")
		}
	}
	if held, _ := filepath.Glob(filepath.Join(tmp, "berth-src-*")); len(held) != cap(b.sources) {
		t.Errorf("queued builds hold %d checkouts, want %d", len(held), cap(b.sources))
	}
	cancel()
	wg.Wait()
	if len(b.sources) != 0 || len(b.slots) != 1 {
		t.Errorf("slots after cancel: source %d, build %d; want 0, 1", len(b.sources), len(b.slots))
	}
}
