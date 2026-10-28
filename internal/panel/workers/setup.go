package workers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// GitDocument records a Git app's fixed settings. It has no files: the code is the
// repository, and deployments name its commits instead of editor revisions.
func GitDocument(database string) (*store.WorkerDocument, error) {
	if database == "" {
		database = "sqlite"
	}
	if database != "none" && database != "sqlite" && database != "libsql" {
		return nil, fmt.Errorf("database must be none, sqlite or libsql: %w", core.ErrInvalid)
	}
	sum := sha256.Sum256([]byte("git\x00" + database))
	return &store.WorkerDocument{Revision: hex.EncodeToString(sum[:]), Files: []store.WorkerFile{}, Dependencies: map[string]string{}, Database: database, Mode: store.WorkerModeGit}, nil
}

// ConfigureService fixes a Worker's shape. A Git app (src set) on remote libSQL keeps no local data,
// so it has no volume: it builds on any node and may run predeploy commands.
func ConfigureService(svc *core.Service, database string, src *core.Source) {
	svc.Source = core.Source{Type: core.SourceWorker}
	if src != nil {
		svc.Source.RepoURL, svc.Source.Branch, svc.Source.Subdir, svc.Source.GitHubRepoID = src.RepoURL, src.Branch, src.Subdir, src.GitHubRepoID
	}
	svc.Port = 3000
	svc.Public = true
	svc.Replicas = 1
	svc.Command = nil
	svc.VolumeOverlap = false
	svc.Strategy = core.StrategyRecreate
	svc.Stateful = true
	// A stable named volume is reserved even for remote mode, so versions cannot accidentally
	// inherit another environment's data and later changes never remove an existing volume.
	svc.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	if database == "none" || src != nil && database == "libsql" {
		svc.Stateful, svc.Volumes = false, nil
	}
	svc.Health.Path = "/__berth/health"
}
