package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/gitsrc"
	"github.com/evumi/berth/internal/workerbundle"
)

const KindWorker = "worker"

func workerSource(req *agentpb.Build) workerbundle.Source {
	return workerbundle.Source{Files: req.GetWorkerFiles(), Dependencies: req.GetWorkerDependencies(), Revision: req.GetWorkerRevision(), Database: req.GetWorkerDatabase(), Lockfile: req.GetWorkerLockfile()}
}

// editableApp is a full-stack Worker whose files come from the panel (an app copied from a
// template) instead of a repository: worker_app with files and no repository.
func editableApp(req *agentpb.Build) bool {
	return req.GetWorkerApp() && len(req.GetWorkerFiles()) > 0 && req.GetRepoUrl() == ""
}

func validateBuildSource(req *agentpb.Build, allowLocal bool) (bool, error) {
	inline := len(req.GetWorkerFiles()) > 0 || len(req.GetWorkerDependencies()) > 0 || req.GetWorkerRevision() != "" || req.GetWorkerLockfile() != ""
	if editableApp(req) {
		if req.GetRef() != "" || req.GetGitToken() != "" || req.GetSubdir() != "" || req.GetDockerfilePath() != "" || len(req.GetWorkerDependencies()) > 0 {
			return false, errors.New("worker: an editable app cannot carry git, Dockerfile or dependency settings")
		}
		if req.GetWorkerRevision() == "" || len(req.GetWorkerRevision()) > 128 {
			return false, errors.New("worker: an editable app needs its revision")
		}
		if !workerbundle.ValidDatabase(req.GetWorkerDatabase()) {
			return false, errors.New("worker: database must be none or libsql")
		}
		if len(req.GetWorkerLockfile()) > workerbundle.MaxLockBytes {
			return false, errors.New("worker: lockfile exceeds 1 MiB")
		}
		return false, workerbundle.ValidateApp(req.GetWorkerFiles())
	}
	if req.GetWorkerApp() {
		// A Git Worker is a git build whose Dockerfile Berth generates from berth.json.
		if inline || req.GetDockerfilePath() != "" {
			return false, errors.New("worker: a Git Worker cannot carry editor files or a Dockerfile path")
		}
		if !workerbundle.ValidDatabase(req.GetWorkerDatabase()) {
			return false, errors.New("worker: database must be none or libsql")
		}
		_, err := gitsrc.ValidateURL(req.GetRepoUrl(), allowLocal)
		return false, err
	}
	worker := inline || req.GetWorkerDatabase() != ""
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

// appSelection overlays the runner onto a Git Worker's checkout and selects the generated
// Dockerfile. berth.json's "worker" section is required: it names the entry module.
func appSelection(req *agentpb.Build, dir string, pf *platformFiles) (selection, error) {
	if !pf.haveBerth {
		return selection{}, errors.New("worker: add a berth.json with a \"worker\" section to the repository")
	}
	cfg, err := berthjson.ParseBerth(pf.berth)
	if err != nil {
		return selection{}, fmt.Errorf("%s: %w", berthjson.FileName, err)
	}
	if cfg.Worker == nil {
		return selection{}, errors.New("worker: berth.json has no \"worker\" section")
	}
	keys := make([]string, 0, len(req.GetBuildSecrets()))
	for k := range req.GetBuildSecrets() {
		keys = append(keys, k)
	}
	for k := range req.GetBuildEnv() {
		keys = append(keys, k)
	}
	dfDir, err := workerbundle.WriteApp(dir, workerbundle.App{Config: *cfg.Worker, Database: req.GetWorkerDatabase(), SecretKeys: keys, Editable: editableApp(req), Lockfile: req.GetWorkerLockfile()})
	if err != nil {
		return selection{}, err
	}
	return selection{Kind: KindWorker, DockerfileDir: dfDir, DockerfileName: "Dockerfile"}, nil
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
	if editableApp(req) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		dir, err := os.MkdirTemp(b.cfg.TempDir, "berth-app-")
		if err != nil {
			return nil, nil, err
		}
		if err := workerbundle.WriteAppFiles(dir, req.GetWorkerFiles()); err != nil {
			_ = os.RemoveAll(dir)
			return nil, nil, err
		}
		out.Line("==> preparing app source snapshot")
		return &gitsrc.Checkout{Root: dir, Dir: dir, CommitSHA: req.GetWorkerRevision(), CommitMessage: "App source snapshot"}, func() { _ = os.RemoveAll(dir) }, nil
	}
	var dial *netguard.Policy
	if b.cfg.DialDeny != nil {
		dial = &netguard.Policy{AllowPrivate: b.cfg.AllowPrivateGit, Deny: b.cfg.DialDeny}
	}
	var co *gitsrc.Checkout
	cacheDir := gitCacheDir(b.cfg.StateDir, req.GetOrgId(), req.GetPreview(), req.GetRepoUrl())
	err := runStageEvery(ctx, out, fmt.Sprintf("cloning %s (ref %q)", req.GetRepoUrl(), req.GetRef()), 30*time.Second, func() error {
		progress := newGitProgress(out)
		defer progress.Flush()
		var err error
		co, err = gitsrc.Clone(ctx, gitsrc.Options{Dial: dial, URL: req.GetRepoUrl(), Ref: req.GetRef(), Token: req.GetGitToken(), User: req.GetGitUser(), FetchRef: req.GetFetchRef(), AllowPrivateHost: req.GetAllowPrivateHost(), Subdir: req.GetSubdir(), AllowLocal: b.cfg.AllowLocalGit, AllowPrivate: b.cfg.AllowPrivateGit, MaxBytes: b.cfg.MaxRepoBytes, Timeout: b.cfg.CloneTimeout, StallTimeout: b.cfg.CloneStallTimeout, TempDir: b.cfg.TempDir, CacheDir: cacheDir, Progress: progress, Logf: func(format string, args ...any) { out.Line("git: " + fmt.Sprintf(format, args...)) }})
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return co, func() { _ = co.Close() }, nil
}

// gitCacheDir returns the strictly tenant- and scope-isolated bare git mirror path under
// StateDir (Rules 2 & 7: never shared across orgs or between preview and production).
func gitCacheDir(stateDir, orgID string, preview bool, repoURL string) string {
	if stateDir == "" || orgID == "" || repoURL == "" {
		return ""
	}
	scope := "prod"
	if preview {
		scope = "preview"
	}
	sum := sha256.Sum256([]byte(repoURL))
	return filepath.Join(stateDir, "git-cache", orgID, scope, hex.EncodeToString(sum[:])+".git")
}
