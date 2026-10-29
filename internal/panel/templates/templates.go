// Package templates is the embedded app catalog. A template is a compose file plus metadata;
// installing one generates its secrets server side, creates its database (when it has one)
// through internal/panel/databases and its services through the compose importer, and links
// them. Image tags are pinned; the catalog test imports every template.
package templates

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/compose"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

//go:embed catalog/*.yaml
var catalogFS embed.FS

// Text is a localized string.
type Text struct {
	EN string `yaml:"en" json:"en"`
	ZH string `yaml:"zh" json:"zh"`
}

// Variable is a template input. Generated variables need no input.
type Variable struct {
	Key         string  `yaml:"key" json:"key"`
	Description Text    `yaml:"description" json:"description"`
	Generate    string  `yaml:"generate,omitempty" json:"generate,omitempty"` // password | secret | uuid
	Default     *string `yaml:"default,omitempty" json:"default,omitempty"`
	Required    bool    `yaml:"required,omitempty" json:"required"`
}

// Database is the template's managed database. Its credentials are available to the compose
// file as ${DB_HOST}, ${DB_PORT}, ${DB_USER}, ${DB_PASSWORD}, ${DB_NAME} and ${DB_URL}.
type Database struct {
	Name   string   `yaml:"name" json:"name"`
	Kind   string   `yaml:"kind" json:"kind"`
	LinkTo []string `yaml:"link_to" json:"link_to"`
}

// Template is one catalog entry.
type Template struct {
	ID             string     `yaml:"id" json:"id"`
	Kind           string     `yaml:"kind,omitempty" json:"kind"`
	Repo           string     `yaml:"repo,omitempty" json:"repo,omitempty"`
	Branch         string     `yaml:"branch,omitempty" json:"branch,omitempty"`
	Subdir         string     `yaml:"subdir,omitempty" json:"subdir,omitempty"`
	WorkerDatabase string     `yaml:"worker_database,omitempty" json:"worker_database,omitempty"`
	Name           string     `yaml:"name" json:"name"`
	Description    Text       `yaml:"description" json:"description"`
	Icon           string     `yaml:"icon" json:"icon"`
	Website        string     `yaml:"website" json:"website,omitempty"`
	Database       *Database  `yaml:"database,omitempty" json:"database,omitempty"`
	Variables      []Variable `yaml:"variables" json:"variables"`
	Compose        string     `yaml:"compose" json:"-"`
	// Services are the compose service names (filled at load).
	Services []string `yaml:"-" json:"services"`
}

var (
	loadOnce sync.Once
	catalog  []Template
	loadErr  error
	idRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)
	imageTag = regexp.MustCompile(`image:\s*["']?([^\s"']+)`)
)

// All returns the catalog sorted by id. It panics if the embedded catalog is broken (the
// package tests guarantee it is not).
func All() []Template {
	loadOnce.Do(func() { catalog, loadErr = load(catalogFS) })
	if loadErr != nil {
		panic(loadErr)
	}
	return catalog
}

// Get returns the template with id.
func Get(id string) (*Template, bool) {
	for i := range All() {
		if catalog[i].ID == id {
			t := catalog[i]
			return &t, true
		}
	}
	return nil, false
}

func load(fsys fs.FS) ([]Template, error) {
	names, err := fs.Glob(fsys, "catalog/*.yaml")
	if err != nil {
		return nil, err
	}
	var out []Template
	seen := map[string]bool{}
	for _, n := range names {
		b, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, err
		}
		var t Template
		dec := yaml.NewDecoder(strings.NewReader(string(b)))
		dec.KnownFields(true)
		if err := dec.Decode(&t); err != nil {
			return nil, fmt.Errorf("template %s: %w", n, err)
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			return nil, fmt.Errorf("template %s: expected exactly one YAML document", n)
		}
		if !idRe.MatchString(t.ID) || seen[t.ID] {
			return nil, fmt.Errorf("template %s: bad or duplicate id %q", n, t.ID)
		}
		seen[t.ID] = true
		if err := validateKind(&t); err != nil {
			return nil, fmt.Errorf("template %s: %w", t.ID, err)
		}
		for _, m := range imageTag.FindAllStringSubmatch(t.Compose, -1) {
			ref := m[1]
			if !strings.Contains(ref[strings.LastIndex(ref, "/")+1:], ":") || strings.HasSuffix(ref, ":latest") {
				return nil, fmt.Errorf("template %s: image %s must have a pinned tag", t.ID, ref)
			}
		}
		for _, v := range t.Variables {
			switch v.Generate {
			case "", "password", "secret", "uuid":
			default:
				return nil, fmt.Errorf("template %s: variable %s: unknown generator %q", t.ID, v.Key, v.Generate)
			}
		}
		if t.Database != nil && !databases.ValidKind(t.Database.Kind) {
			return nil, fmt.Errorf("template %s: unknown database kind %q", t.ID, t.Database.Kind)
		}
		var doc struct {
			Services map[string]any `yaml:"services"`
		}
		if err := yaml.Unmarshal([]byte(t.Compose), &doc); err != nil {
			return nil, fmt.Errorf("template %s: compose: %w", t.ID, err)
		}
		for s := range doc.Services {
			t.Services = append(t.Services, s)
		}
		sort.Strings(t.Services)
		if t.Variables == nil {
			t.Variables = []Variable{}
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// InputError is a problem with the caller's variables; its message is safe to show.
type InputError struct{ Field, Msg string }

func (e *InputError) Error() string { return e.Msg }
func (e *InputError) Unwrap() error { return core.ErrInvalid }

// Resolve fills a template's variables: given values, defaults, and generated secrets.
// Unknown keys are rejected so typos do not pass silently.
func (t *Template) Resolve(given map[string]string) (map[string]string, error) {
	known := map[string]bool{}
	out := map[string]string{}
	for _, v := range t.Variables {
		known[v.Key] = true
		val, ok := given[v.Key]
		switch {
		case ok && val != "":
		case v.Generate != "":
			val = generate(v.Generate)
		case v.Default != nil:
			val = *v.Default
		case v.Required:
			return nil, &InputError{"variables." + v.Key, v.Key + " is required"}
		}
		if len(val) > 4096 {
			return nil, &InputError{"variables." + v.Key, v.Key + " is longer than 4096 characters"}
		}
		out[v.Key] = val
	}
	for k := range given {
		if !known[k] {
			return nil, &InputError{"variables." + k, "template " + t.ID + " has no variable " + k}
		}
	}
	return out, nil
}

func generate(kind string) string {
	switch kind {
	case "password":
		return databases.Password(24)
	case "uuid":
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		b[6] = b[6]&0x0f | 0x40
		b[8] = b[8]&0x3f | 0x80
		h := hex.EncodeToString(b)
		return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
	default: // secret
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		return hex.EncodeToString(b)
	}
}

// Installer installs templates into a project.
type Installer struct {
	Store     store.Store
	Importer  *compose.Importer
	Databases *databases.Manager
	// Quota checks every new service (apps and database) before anything is written.
	Quota        func(ctx context.Context, os store.OrgStore, svcs ...*core.Service) error
	PreviewQuota func(context.Context, store.OrgStore) error
	// VariableEnvironment scopes a Git template's inputs to production (default) or preview.
	VariableEnvironment string
	// Queue runs after commit, database first. Errors become warnings.
	Queue func(context.Context, store.OrgStore, *core.Service, *core.Environment) (*core.Deployment, error)
	// ValidateDatabase normalizes the database service like the API does (may be nil).
	ValidateDatabase func(*core.Service) error
	// D2 provides libSQL to Git templates that declare a database (may be nil otherwise).
	D2 D2
	// Fetcher copies a Git template's source at install time (required for Git templates).
	Fetcher Fetcher
}

// Result is what an install creates (or would create, in a dry run). A Git template with D2
// reports D2 instead of a Database service.
type Result struct {
	Services []core.Service    `json:"services"`
	Preview  *core.Environment `json:"preview,omitempty"`
	// Environment is where a Git template's app deploys first; Commit is the template commit
	// its source was copied from.
	Environment *core.Environment  `json:"environment,omitempty"`
	Commit      string             `json:"commit,omitempty"`
	Deployment  *core.Deployment   `json:"deployment,omitempty"`
	Planned     []*compose.Planned `json:"planned,omitempty"`
	Database    *core.Service      `json:"database,omitempty"`
	D2          bool               `json:"d2,omitempty"`
	Warnings    []compose.Warning  `json:"warnings"`
}

// Plan resolves variables, generates database credentials and parses the compose file. It
// returns the plan, the database service (not yet stored) and its production credentials.
func (in *Installer) plan(ctx context.Context, os store.OrgStore, t *Template, projectID string, given map[string]string) (*compose.Plan, *core.Service, *databases.Credentials, error) {
	vars, err := t.Resolve(given)
	if err != nil {
		return nil, nil, nil, err
	}
	env := map[string]string{}
	for k, v := range vars {
		env[k] = v
	}
	var db *core.Service
	var creds *databases.Credentials
	if t.Database != nil {
		k, _ := databases.Lookup(t.Database.Kind)
		db = &core.Service{Name: t.Database.Name, Slug: compose.Slugify(t.Database.Name), ProjectID: projectID,
			Source: core.Source{Type: core.SourceDatabase, DatabaseKind: k.Name}}
		db.Resources.MemoryMB = k.MemoryMB
		db.Defaults()
		if err := databases.Normalize(db); err != nil {
			return nil, nil, nil, err
		}
		if in.ValidateDatabase != nil {
			if err := in.ValidateDatabase(db); err != nil {
				return nil, nil, nil, err
			}
		}
		c := databases.Generate(k.Name)
		creds = &c
		env["DB_HOST"], env["DB_PORT"], env["DB_USER"], env["DB_PASSWORD"], env["DB_NAME"] = db.Slug, strconv.Itoa(k.Port), c.User, c.Password, c.Database
		env["DB_URL"] = databases.URL(k.Name, db.Slug, c)
	}
	plan, err := compose.Parse(ctx, []byte(t.Compose), compose.Options{Env: env})
	if err != nil {
		return nil, nil, nil, err
	}
	if err := in.Importer.Check(ctx, os, projectID, plan); err != nil {
		return nil, nil, nil, err
	}
	if db != nil {
		for _, p := range plan.Services {
			if p.Service.Slug == db.Slug {
				return nil, nil, nil, fmt.Errorf("template %s: database name clashes with a service: %w", t.ID, core.ErrInvalid)
			}
		}
		existing, err := os.Services(ctx, projectID)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, s := range existing {
			if s.Slug == db.Slug {
				return nil, nil, nil, &compose.Error{Problems: []compose.Problem{{Service: db.Name, Message: "a service named " + db.Slug + " already exists in the project"}}}
			}
		}
	}
	return plan, db, creds, nil
}

// Install creates the template's services in the project. With dryRun it only returns the
// plan. Everything is created in one transaction.
func (in *Installer) Install(ctx context.Context, orgID, projectID, by string, t *Template, given map[string]string, dryRun bool) (*Result, error) {
	if t.Kind == "git" {
		return in.installApp(ctx, orgID, projectID, by, t, given, dryRun)
	}
	os := in.Store.Org(orgID)
	plan, db, creds, err := in.plan(ctx, os, t, projectID, given)
	if err != nil {
		return nil, err
	}
	all := make([]*core.Service, 0, len(plan.Services)+1)
	for _, p := range plan.Services {
		all = append(all, &p.Service)
	}
	if db != nil {
		all = append(all, db)
	}
	if in.Quota != nil {
		if err := in.Quota(ctx, os, all...); err != nil {
			return nil, err
		}
	}
	res := &Result{Warnings: plan.Warnings, Services: []core.Service{}}
	if dryRun {
		res.Planned = plan.Services
		if db != nil {
			res.Database = db
		}
		return res, nil
	}
	err = in.Store.Tx(ctx, func(tx store.Store) error {
		created, err := in.Importer.Apply(ctx, tx, orgID, projectID, by, plan)
		if err != nil {
			return err
		}
		res.Services = created
		if db == nil {
			return nil
		}
		var link []string
		for _, name := range t.Database.LinkTo {
			for _, c := range created {
				if c.Source.ComposeService == name || c.Slug == compose.Slugify(name) {
					link = append(link, c.ID)
				}
			}
		}
		if err := in.Databases.Create(ctx, tx, orgID, db, databases.CreateOptions{LinkTo: link, Credentials: creds, UpdatedBy: by}); err != nil {
			return err
		}
		res.Database = db
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
