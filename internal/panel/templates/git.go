package templates

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/compose"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/workers"
)

// ErrUnavailable means the panel lacks a capability the template needs.
var ErrUnavailable = errors.New("unavailable")

// D2 is the project's libSQL capability. Attach enables it when needed and binds serviceID,
// so the service receives LIBSQL_URL and LIBSQL_AUTH_TOKEN in every environment. It returns
// the hidden database service so the deployment queue can prepare it before the Worker.
type D2 interface {
	Attach(ctx context.Context, st store.Store, orgID, projectID, serviceID, by string) (databaseServiceID string, err error)
}

var branchPattern = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)
var variablePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)

func validateKind(t *Template) error {
	if t.Kind == "" {
		t.Kind = "compose"
	}
	switch t.Kind {
	case "compose":
		if t.Repo != "" || t.Branch != "" || t.Subdir != "" || t.WorkerDatabase != "" || strings.TrimSpace(t.Compose) == "" {
			return &InputError{"kind", "compose templates require compose and cannot specify Git settings"}
		}
	case "git":
		u, err := url.Parse(t.Repo)
		if err != nil || len(t.Repo) > 2048 || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || strings.ContainsFunc(t.Repo, unicode.IsSpace) {
			return &InputError{"repo", "repo must be an https URL without credentials, query or fragment"}
		}
		if t.Branch == "" {
			t.Branch = "main"
		}
		if !branchPattern.MatchString(t.Branch) || strings.HasPrefix(t.Branch, "-") || strings.Contains(t.Branch, "..") || strings.Contains(t.Branch, "//") || strings.HasSuffix(t.Branch, "/") || strings.HasSuffix(t.Branch, ".") {
			return &InputError{"branch", "invalid Git branch"}
		}
		for part := range strings.SplitSeq(t.Branch, "/") {
			if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
				return &InputError{"branch", "invalid Git branch"}
			}
		}
		if t.Subdir != "" && (len(t.Subdir) > 512 || path.Clean(t.Subdir) != t.Subdir || t.Subdir == "." || t.Subdir == ".." || strings.HasPrefix(t.Subdir, "../") || strings.HasPrefix(t.Subdir, "/") || strings.HasPrefix(t.Subdir, "-") || strings.Contains(t.Subdir, "\\") || strings.ContainsFunc(t.Subdir, unicode.IsControl)) {
			return &InputError{"subdir", "subdir must be a clean repository-relative path"}
		}
		if t.WorkerDatabase == "" {
			t.WorkerDatabase = "none"
		}
		if t.WorkerDatabase != "none" && t.WorkerDatabase != "libsql" {
			return &InputError{"worker_database", "worker_database must be none or libsql"}
		}
		if t.Compose != "" {
			return &InputError{"compose", "Git templates cannot specify compose"}
		}
		if t.Database != nil && (t.WorkerDatabase != "libsql" || t.Database.Kind != "libsql" || !idRe.MatchString(t.Database.Name) || t.Database.Name == "worker" || len(t.Database.LinkTo) != 1 || t.Database.LinkTo[0] != "worker") {
			return &InputError{"database", "a Git template with a database uses D2: worker_database libsql, database kind libsql, link_to [worker]"}
		}
		seen := map[string]bool{}
		for _, v := range t.Variables {
			if !variablePattern.MatchString(v.Key) || strings.HasPrefix(strings.ToUpper(v.Key), "BERTH_") || seen[v.Key] || (t.Database != nil && (v.Key == "LIBSQL_URL" || v.Key == "LIBSQL_AUTH_TOKEN")) {
				return &InputError{"variables", "invalid, duplicate or reserved variable key (BERTH_*, and LIBSQL_* when the template uses D2)"}
			}
			seen[v.Key] = true
			if v.Generate != "" && v.Generate != "password" && v.Generate != "secret" && v.Generate != "uuid" {
				return &InputError{"variables", "unknown variable generator"}
			}
		}
		t.Services = []string{"worker"}
	default:
		return &InputError{"kind", "kind must be compose or git"}
	}
	return nil
}

// installApp copies a Git template into the project as an editable app: the source is fetched
// once, here, and from then on is edited and published in the panel. It deploys to production
// (database first, so berth.json's predeploy migrates it); variable_environment "preview" keeps
// the older preview-environment install for API callers.
func (in *Installer) installApp(ctx context.Context, orgID, projectID, by string, original *Template, given map[string]string, dry bool) (*Result, error) {
	t := *original
	if err := validateKind(&t); err != nil {
		return nil, err
	}
	needsD2 := t.Database != nil
	if needsD2 && in.D2 == nil {
		return nil, fmt.Errorf("template %s needs D2 (libSQL), which this panel does not provide: %w", t.ID, ErrUnavailable)
	}
	scope := in.VariableEnvironment
	if scope == "" {
		scope = "production"
	}
	if scope != "preview" && scope != "production" {
		return nil, &InputError{"variable_environment", "variable_environment must be production or preview"}
	}
	values, err := t.Resolve(given)
	if err != nil {
		return nil, err
	}
	// Caller-supplied generated secrets are scoped too; other environments generate anew.
	os := in.Store.Org(orgID)
	if _, err = os.Project(ctx, projectID); err != nil {
		return nil, err
	}
	if _, err = os.WorkerDocument(ctx, projectID); err == nil {
		return nil, core.ErrConflict
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	svc := core.Service{ProjectID: projectID, Name: "Worker", Slug: "worker", Resources: core.Resources{CPUMilli: 500, MemoryMB: 512}}
	workers.ConfigureApp(&svc)
	svc.Defaults()
	planned := &compose.Planned{Service: svc, ComposeName: "worker", Variables: []string{}}
	for _, v := range t.Variables {
		planned.Variables = append(planned.Variables, v.Key)
	}
	if err = in.Importer.Check(ctx, os, projectID, &compose.Plan{Services: []*compose.Planned{planned}}); err != nil {
		return nil, err
	}
	svc = planned.Service
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var target, preview *core.Environment
	used := map[string]bool{}
	for i := range envs {
		e := &envs[i]
		used[e.Name] = true
		if e.Kind == core.EnvProduction && e.Status != core.EnvDeleted && target == nil {
			target = e
		}
		if e.Name == "preview" && e.Kind == core.EnvPreview && e.Status == core.EnvActive && e.PRNumber == 0 && e.PRRepoID == 0 {
			preview = e
		}
	}
	createPreview := false
	if scope == "preview" {
		if createPreview = preview == nil; createPreview {
			if in.PreviewQuota != nil {
				if err = in.PreviewQuota(ctx, os); err != nil {
					return nil, err
				}
			}
			name := "preview"
			for n := 2; used[name]; n++ {
				name = fmt.Sprintf("preview-%d", n)
			}
			preview = &core.Environment{ProjectID: projectID, Kind: core.EnvPreview, Name: name, Status: core.EnvActive, LastActive: time.Now().UTC()}
		}
		target = preview
	} else if target == nil {
		return nil, fmt.Errorf("project %s has no production environment: %w", projectID, core.ErrNotFound)
	}
	if in.Quota != nil {
		if err = in.Quota(ctx, os, &svc); err != nil {
			return nil, err
		}
	}
	res := &Result{Services: []core.Service{}, Warnings: []compose.Warning{}, Environment: target, D2: needsD2}
	if scope == "preview" {
		res.Preview = preview
	}
	if dry {
		res.Planned = []*compose.Planned{planned}
		return res, nil
	}
	// Fetched outside the transaction; a failure leaves nothing behind.
	if in.Fetcher == nil {
		return nil, fmt.Errorf("template %s: no template source fetcher: %w", t.ID, ErrUnavailable)
	}
	snap, err := in.Fetcher.Fetch(ctx, orgID, t.Repo, t.Branch, t.Subdir)
	if err != nil {
		return nil, err
	}
	files := make([]store.WorkerFile, 0, len(snap.Files))
	for name, content := range snap.Files {
		files = append(files, store.WorkerFile{Path: name, Content: content})
	}
	doc, err := workers.AppDocument(files, t.WorkerDatabase)
	if err == nil {
		err = workers.CheckApp(doc)
	}
	if err != nil {
		return nil, &FetchError{"template source cannot be published: " + strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error())}
	}
	doc.ProjectID = projectID
	res.Commit = snap.Commit
	var d2ServiceID string
	err = in.Store.Tx(ctx, func(st store.Store) error {
		tx := st.Org(orgID)
		if err := tx.CreateService(ctx, &svc); err != nil {
			return err
		}
		doc.ServiceID = svc.ID
		if err := tx.PutWorkerDocument(ctx, doc, ""); err != nil {
			return err
		}
		if createPreview {
			if err := tx.CreateEnvironment(ctx, preview); err != nil {
				return err
			}
			envs = append(envs, *preview)
		}
		for _, env := range envs {
			if env.Status == core.EnvDeleted {
				continue
			}
			selected := env.ID == target.ID
			var fresh map[string]string
			if !selected {
				fresh = t.generatedValues()
			}
			for _, v := range t.Variables {
				value := values[v.Key]
				if !selected {
					if v.Generate != "" {
						value = fresh[v.Key]
					} else if v.Default != nil {
						value = *v.Default
					} else {
						continue
					}
				}
				vr := &core.Variable{ID: ids.New(ids.Variable), OrgID: orgID, ProjectID: projectID, EnvironmentID: env.ID, ServiceID: svc.ID, Key: v.Key, UpdatedBy: by, UpdatedAt: time.Now().UTC()}
				if err := in.Importer.Secrets.EncryptVariable(ctx, vr, []byte(value)); err != nil {
					return err
				}
				if err := tx.SetVariable(ctx, vr); err != nil {
					return err
				}
			}
		}
		if needsD2 {
			id, err := in.D2.Attach(ctx, st, orgID, projectID, svc.ID, by)
			if err != nil {
				return err
			}
			d2ServiceID = id
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.Services = []core.Service{svc}
	if in.Queue == nil {
		res.Warnings = append(res.Warnings, compose.Warning{Key: "deployment", Message: "Installed successfully; the first deployment must be started manually"})
		return res, nil
	}
	// The database is queued first so the Worker never starts before its libSQL is ready.
	if d2ServiceID != "" {
		db, qErr := os.Service(ctx, d2ServiceID)
		// A database created by Attach was already queued for every environment.
		if qErr == nil && db.OwnerServiceID != svc.ID {
			_, qErr = in.Queue(ctx, os, db, target)
		}
		if qErr != nil {
			res.Warnings = append(res.Warnings, compose.Warning{Key: "deployment", Message: "Installed successfully; the database deployment could not be queued, so the app deployment was not queued"})
			return res, nil
		}
	}
	res.Deployment, err = in.Queue(ctx, os, &svc, target)
	if err != nil {
		res.Warnings = append(res.Warnings, compose.Warning{Key: "deployment", Message: "Installed successfully; the app deployment could not be queued"})
	}
	return res, nil
}
