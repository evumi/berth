package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/gitsrc"
	"github.com/evumi/berth/internal/workerbundle"
)

const KindWorker = "worker"

func workerSource(req *agentpb.Build) workerbundle.Source {
	return workerbundle.Source{Files: req.GetWorkerFiles(), Dependencies: req.GetWorkerDependencies(), Revision: req.GetWorkerRevision(), Database: req.GetWorkerDatabase(), Lockfile: req.GetWorkerLockfile()}
}

func validateBuildSource(req *agentpb.Build, allowLocal bool) (bool, error) {
	worker := len(req.GetWorkerFiles()) > 0 || len(req.GetWorkerDependencies()) > 0 || req.GetWorkerRevision() != "" || req.GetWorkerDatabase() != "" || req.GetWorkerLockfile() != ""
	if worker {
		if req.GetRepoUrl() != "" || req.GetRef() != "" || req.GetGitToken() != "" || req.GetSubdir() != "" || req.GetDockerfilePath() != "" {
			return false, errors.New("worker: cannot combine inline source with git or Dockerfile configuration")
		}
		_, err := workerbundle.Validate(workerSource(req))
		return true, err
	}
	// Validate before logging: rejected URLs may contain credentials or query tokens.
	_, err := gitsrc.ValidateURL(req.GetRepoUrl(), allowLocal)
	return false, err
}

func (b *Builder) prepareSource(ctx context.Context, req *agentpb.Build, worker bool, out *lineWriter) (*gitsrc.Checkout, func(), error) {
	if worker {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		dir, err := workerbundle.Write(b.cfg.TempDir, workerSource(req))
		if err != nil {
			return nil, nil, err
		}
		out.Line("==> preparing Worker source snapshot")
		return &gitsrc.Checkout{Root: dir, Dir: dir, CommitSHA: req.GetWorkerRevision(), CommitMessage: "Worker source snapshot"}, func() { _ = os.RemoveAll(dir) }, nil
	}
	var dial *netguard.Policy
	if b.cfg.DialDeny != nil {
		dial = &netguard.Policy{AllowPrivate: b.cfg.AllowPrivateGit, Deny: b.cfg.DialDeny}
	}
	var co *gitsrc.Checkout
	err := runStageEvery(ctx, out, fmt.Sprintf("cloning %s (ref %q)", req.GetRepoUrl(), req.GetRef()), 30*time.Second, func() error {
		progress := newGitProgress(out)
		defer progress.Flush()
		var err error
		co, err = gitsrc.Clone(ctx, gitsrc.Options{Dial: dial, URL: req.GetRepoUrl(), Ref: req.GetRef(), Token: req.GetGitToken(), Subdir: req.GetSubdir(), AllowLocal: b.cfg.AllowLocalGit, AllowPrivate: b.cfg.AllowPrivateGit, MaxBytes: b.cfg.MaxRepoBytes, Timeout: b.cfg.CloneTimeout, StallTimeout: b.cfg.CloneStallTimeout, TempDir: b.cfg.TempDir, Progress: progress, Logf: func(format string, args ...any) { out.Line("git: " + fmt.Sprintf(format, args...)) }})
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return co, func() { _ = co.Close() }, nil
}
