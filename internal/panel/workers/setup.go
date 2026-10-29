package workers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/workerbundle"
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

// AppDocument snapshots an editable app: a whole project (package.json, berth.json, src/, ...)
// kept in the panel and built from its berth.json. Dependencies live in its package.json.
func AppDocument(files []store.WorkerFile, database string) (*store.WorkerDocument, error) {
	if database == "" {
		database = "sqlite"
	}
	if database != "none" && database != "sqlite" && database != "libsql" {
		return nil, fmt.Errorf("database must be none, sqlite or libsql: %w", core.ErrInvalid)
	}
	set := make(map[string]string, len(files))
	for _, f := range files {
		if _, ok := set[f.Path]; ok {
			return nil, fmt.Errorf("duplicate file path %s: %w", f.Path, core.ErrInvalid)
		}
		set[f.Path] = f.Content
	}
	if err := workerbundle.ValidateApp(set); err != nil {
		return nil, fmt.Errorf("%w: %w", err, core.ErrInvalid)
	}
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b store.WorkerFile) int { return strings.Compare(a.Path, b.Path) })
	raw, err := json.Marshal(struct {
		Mode     string             `json:"mode"`
		Files    []store.WorkerFile `json:"files"`
		Database string             `json:"database"`
	}{store.WorkerModeApp, sorted, database})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return &store.WorkerDocument{Revision: hex.EncodeToString(sum[:]), Files: sorted, Dependencies: map[string]string{}, Database: database, Mode: store.WorkerModeApp}, nil
}

// ConfigureApp shapes an editable app's service like a Git app: on remote libSQL it keeps no
// local data, so it has no volume and may run predeploy commands.
func ConfigureApp(svc *core.Service, database string) {
	ConfigureService(svc, database, nil)
	if database == "libsql" {
		svc.Stateful, svc.Volumes = false, nil
	}
}

// CheckApp is what publishing an editable app needs before a build is worth queuing.
func CheckApp(d *store.WorkerDocument) error {
	var berth, pkg bool
	for _, f := range d.Files {
		switch f.Path {
		case "package.json":
			pkg = true
		case berthjson.FileName:
			berth = true
			cfg, err := berthjson.ParseBerth([]byte(f.Content))
			if err != nil {
				return fmt.Errorf("%s: %w: %w", berthjson.FileName, err, core.ErrInvalid)
			}
			if cfg.Worker == nil {
				return fmt.Errorf("%s has no \"worker\" section: %w", berthjson.FileName, core.ErrInvalid)
			}
		}
	}
	if !berth {
		return fmt.Errorf("add %s with a \"worker\" section: %w", berthjson.FileName, core.ErrInvalid)
	}
	if !pkg {
		return fmt.Errorf("add package.json: %w", core.ErrInvalid)
	}
	return nil
}
