// Package templates is the embedded app catalog. A template is a compose file plus metadata;
// installing one generates its secrets server side, creates its database (when it has one)
// through internal/panel/databases and its services through the compose importer, and links
// them. Image tags are pinned; the catalog test imports every template.
package templates

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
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
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/ids"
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
	Generate    string  `yaml:"generate,omitempty" json:"generate,omitempty"` // password | secret | uuid | base64
	Default     *string `yaml:"default,omitempty" json:"default,omitempty"`
	Required    bool    `yaml:"required,omitempty" json:"required"`
}

// Database is the template's managed database. Its credentials are available to the compose
// file as ${DB_HOST}, ${DB_PORT}, ${DB_USER}, ${DB_PASSWORD}, ${DB_NAME} and ${DB_URL}.
type Database struct {
	Name     string   `yaml:"name" json:"name"`
	Kind     string   `yaml:"kind" json:"kind"`
	Replicas int      `yaml:"replicas,omitempty" json:"replicas,omitempty"`
	LinkTo   []string `yaml:"link_to" json:"link_to"`
}

// DuckDB gives one compose service an embedded DuckDB database (core.Service.DuckDB). R2
// names the template variables that hold the bucket settings: when the bucket variable is
// filled the database lives in R2, otherwise in the service's volume. The credential
// variables must also be passed to the service in the compose file (as
// DUCKDB_S3_ACCESS_KEY_ID and DUCKDB_S3_SECRET_ACCESS_KEY) so they are stored encrypted.
type DuckDB struct {
	Service   string    `yaml:"service" json:"service"`
	Handoff   string    `yaml:"handoff,omitempty" json:"handoff,omitempty"`
	MountPath string    `yaml:"mount_path,omitempty" json:"mount_path,omitempty"`
	R2        *DuckDBR2 `yaml:"r2,omitempty" json:"r2,omitempty"`
}

// DuckDBR2 maps the R2 settings to template variable keys.
type DuckDBR2 struct {
	Bucket          string `yaml:"bucket" json:"bucket"`
	Endpoint        string `yaml:"endpoint" json:"endpoint"`
	Region          string `yaml:"region,omitempty" json:"region,omitempty"`
	Prefix          string `yaml:"prefix" json:"prefix"`
	AccessKeyID     string `yaml:"access_key_id" json:"access_key_id"`
	SecretAccessKey string `yaml:"secret_access_key" json:"secret_access_key"`
}

func (r *DuckDBR2) keys() []string {
	return []string{r.Bucket, r.Endpoint, r.Region, r.Prefix, r.AccessKeyID, r.SecretAccessKey}
}

// Rollout supplies Berth settings that Compose cannot express. VolumeOverlap is an
// application contract: use it only when old and new processes can share the volumes.
type Rollout struct {
	Strategy      core.Strategy `yaml:"strategy" json:"strategy"`
	VolumeOverlap bool          `yaml:"volume_overlap,omitempty" json:"volume_overlap,omitempty"`
	HealthPath    string        `yaml:"health_path,omitempty" json:"health_path,omitempty"`
}

// Template is one catalog entry.
type Template struct {
	ID             string             `yaml:"id" json:"id"`
	Kind           string             `yaml:"kind,omitempty" json:"kind"`
	Repo           string             `yaml:"repo,omitempty" json:"repo,omitempty"`
	Branch         string             `yaml:"branch,omitempty" json:"branch,omitempty"`
	Subdir         string             `yaml:"subdir,omitempty" json:"subdir,omitempty"`
	WorkerDatabase string             `yaml:"worker_database,omitempty" json:"worker_database,omitempty"`
	Name           string             `yaml:"name" json:"name"`
	Description    Text               `yaml:"description" json:"description"`
	Icon           string             `yaml:"icon" json:"icon"`
	Website        string             `yaml:"website" json:"website,omitempty"`
	Database       *Database          `yaml:"database,omitempty" json:"database,omitempty"`
	DuckDB         *DuckDB            `yaml:"duckdb,omitempty" json:"duckdb,omitempty"`
	Rollouts       map[string]Rollout `yaml:"rollouts,omitempty" json:"rollouts,omitempty"`
	// ProjectVariables are lifted from Compose into production's project scope.
	ProjectVariables []string   `yaml:"project_variables,omitempty" json:"project_variables,omitempty"`
	Variables        []Variable `yaml:"variables" json:"variables"`
	Compose          string     `yaml:"compose" json:"-"`
	// Services are the compose service names (filled at load).
	Services []string `yaml:"-" json:"services"`
}

var (
	loadOnce             sync.Once
	catalog              []Template
	loadErr              error
	idRe                 = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)
	imageTag             = regexp.MustCompile(`image:\s*["']?([^\s"']+)`)
	handoffCompatibility = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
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
		for _, key := range t.ProjectVariables {
			found := false
			for _, v := range t.Variables {
				found = found || v.Key == key
			}
			if !found || key == "REDIS_URL" {
				return nil, fmt.Errorf("template %s: project variable %s must be a declared input, not a database link", t.ID, key)
			}
		}
		for _, v := range t.Variables {
			switch v.Generate {
			case "", "password", "secret", "uuid", "base64":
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
		if t.Database != nil && (t.Database.Replicas < 0 || t.Database.Replicas > databases.MaxMembers ||
			(t.Database.Replicas > 1 && !databases.Clustered(t.Database.Kind)) ||
			(t.Database.Kind == "mongodb" && t.Database.Replicas == 2)) {
			return nil, fmt.Errorf("template %s: invalid database replicas", t.ID)
		}
		for name, r := range t.Rollouts {
			if _, ok := doc.Services[name]; !ok {
				return nil, fmt.Errorf("template %s: rollout service %s is missing", t.ID, name)
			}
			if r.Strategy != core.StrategyBlueGreen && r.Strategy != core.StrategyRolling && r.Strategy != core.StrategyRecreate {
				return nil, fmt.Errorf("template %s: invalid rollout strategy for %s", t.ID, name)
			}
			if r.HealthPath != "" && !strings.HasPrefix(r.HealthPath, "/") {
				return nil, fmt.Errorf("template %s: rollout health path must start with /", t.ID)
			}
			if t.DuckDB != nil && t.DuckDB.Service == name && (t.DuckDB.Handoff == "" && (r.VolumeOverlap || r.Strategy != core.StrategyRecreate)) {
				return nil, fmt.Errorf("template %s: DuckDB owner must use recreate without volume overlap", t.ID)
			}
		}
		if err := validateDuckDB(&t); err != nil {
			return nil, fmt.Errorf("template %s: %w", t.ID, err)
		}
		if t.Variables == nil {
			t.Variables = []Variable{}
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func validateDuckDB(t *Template) error {
	d := t.DuckDB
	if d == nil {
		return nil
	}
	if t.Kind == "git" {
		return fmt.Errorf("duckdb is for compose templates")
	}
	if i := sort.SearchStrings(t.Services, d.Service); i == len(t.Services) || t.Services[i] != d.Service {
		return fmt.Errorf("duckdb service %q is not in the compose file", d.Service)
	}
	if d.R2 == nil {
		return nil
	}
	vars := map[string]bool{}
	for _, v := range t.Variables {
		vars[v.Key] = true
	}
	for i, k := range d.R2.keys() {
		if k == "" && i == 2 { // region is optional
			continue
		}
		if !vars[k] {
			return fmt.Errorf("duckdb r2 refers to unknown variable %q", k)
		}
	}
	return nil
}

// applyDuckDB sets the DuckDB database on its planned service: r2 when the bucket variable is
// filled (then every other R2 input is required, so production can deploy), else local.
func (t *Template) applyDuckDB(plan *compose.Plan, vars map[string]string) error {
	d := t.DuckDB
	if d == nil {
		return nil
	}
	for _, p := range plan.Services {
		if p.ComposeName != d.Service {
			continue
		}
		db := &core.DuckDB{MountPath: d.MountPath, Storage: core.DuckDBStorageLocal, Handoff: d.Handoff}
		if r := d.R2; r != nil && vars[r.Bucket] != "" {
			for i, k := range r.keys() {
				if i != 2 && vars[k] == "" {
					return &InputError{"variables." + k, k + " is required when " + r.Bucket + " is set"}
				}
			}
			db.Storage = core.DuckDBStorageR2
			db.R2 = &core.DuckDBR2{Bucket: vars[r.Bucket], Endpoint: vars[r.Endpoint], Prefix: vars[r.Prefix]}
			if r.Region != "" {
				db.R2.Region = vars[r.Region]
			}
		}
		p.Service.DuckDB = db
		if err := duckdb.Normalize(&p.Service); err != nil {
			var ie *duckdb.InvalidError
			if errors.As(err, &ie) && d.R2 != nil {
				return &InputError{"variables", ie.Message}
			}
			return err
		}
		if err := duckdb.ValidateHandoff(&p.Service, p.Service.Source.Image, p.Values()); err != nil {
			return err
		}
		return nil
	}
	return fmt.Errorf("template %s: duckdb service %s is not planned: %w", t.ID, d.Service, core.ErrInvalid)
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
	case "base64": // a 32-byte key, standard encoding
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		return base64.StdEncoding.EncodeToString(b)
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
		org, err := os.Get(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		k, _ := databases.Lookup(t.Database.Kind)
		db = &core.Service{ID: ids.NewService(org.Slug), Name: t.Database.Name, Slug: compose.Slugify(t.Database.Name), ProjectID: projectID,
			Source: core.Source{Type: core.SourceDatabase, DatabaseKind: k.Name}}
		db.Resources.MemoryMB = k.MemoryMB
		db.Replicas = t.Database.Replicas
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
		environments, err := os.Environments(ctx, projectID)
		if err != nil {
			return nil, nil, nil, err
		}
		host := ""
		for _, environment := range environments {
			if environment.Kind == core.EnvProduction {
				// The database is only planned here, so no persisted DNS identity or live alias exists.
				// Its legacy address remains registered after the first deployment too.
				host = core.ServiceHostname(db.ID, environment.ID)
				break
			}
		}
		if host == "" {
			return nil, nil, nil, fmt.Errorf("project has no production environment: %w", core.ErrNotFound)
		}
		env["DB_HOST"], env["DB_PORT"], env["DB_USER"], env["DB_PASSWORD"], env["DB_NAME"] = host, strconv.Itoa(k.Port), c.User, c.Password, c.Database
		env["DB_URL"] = databases.URL(k.Name, host, c)
	}
	plan, err := compose.Parse(ctx, []byte(t.Compose), compose.Options{Env: env})
	if err != nil {
		return nil, nil, nil, err
	}
	for _, p := range plan.Services {
		if r, ok := t.Rollouts[p.ComposeName]; ok {
			if t.ID == "evumi" && r.VolumeOverlap {
				values := p.Values()
				if vars["EVUMI_VERSION"] != "0.2.10" || values["EVUMI_HANDOFF"] != "1" || !handoffCompatibility.MatchString(values["EVUMI_HANDOFF_COMPATIBILITY"]) ||
					(values["EVUMI_HANDOFF_BOOTSTRAP"] != "0" && values["EVUMI_HANDOFF_BOOTSTRAP"] != "1") || len(values["INTERNAL_API_SECRET"]) < 32 {
					return nil, nil, nil, &InputError{"variables", "Evumi overlap requires reviewed release 0.2.10, handoff enabled, a compatibility identifier, bootstrap 0 or 1, and an internal secret of at least 32 characters"}
				}
			}
			p.Service.VolumeOverlap = r.VolumeOverlap
			p.Service.Strategy = r.Strategy
			if r.HealthPath != "" {
				p.Service.Health.Path = r.HealthPath
			}
			p.Service.Defaults()
			if p.Service.Strategy != r.Strategy {
				return nil, nil, nil, fmt.Errorf("template %s: rollout for %s needs volume_overlap: %w", t.ID, p.ComposeName, core.ErrInvalid)
			}
		}
	}
	if err := t.applyDuckDB(plan, vars); err != nil {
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
		os := tx.Org(orgID)
		if len(t.ProjectVariables) > 0 {
			envs, err := os.Environments(ctx, projectID)
			if err != nil {
				return err
			}
			prodID := ""
			for _, e := range envs {
				if e.Kind == core.EnvProduction {
					prodID = e.ID
				}
			}
			if prodID == "" {
				return core.ErrNotFound
			}
			existing, err := os.Variables(ctx, prodID)
			if err != nil {
				return err
			}
			for _, key := range t.ProjectVariables {
				var value string
				found := false
				for _, p := range plan.Services {
					if val, ok := p.Values()[key]; ok {
						if found && val != value {
							return fmt.Errorf("project variable %s differs across services: %w", key, core.ErrInvalid)
						}
						value, found = val, true
					}
					keys := p.Variables[:0]
					for _, k := range p.Variables {
						if k != key {
							keys = append(keys, k)
						}
					}
					p.Variables = keys
				}
				if !found {
					return fmt.Errorf("project variable %s is absent from Compose: %w", key, core.ErrInvalid)
				}
				// Installing into a populated project must not rotate its shared secrets.
				for _, v := range existing {
					if v.ServiceID == "" && v.Key == key {
						return fmt.Errorf("project variable %s already exists: %w", key, core.ErrInvalid)
					}
				}
				v := &core.Variable{ID: ids.New(ids.Variable), OrgID: orgID, ProjectID: projectID, EnvironmentID: prodID, Key: key, UpdatedBy: by}
				if err := in.Importer.Secrets.EncryptVariable(ctx, v, []byte(value)); err != nil {
					return err
				}
				if err := os.SetVariable(ctx, v); err != nil {
					return err
				}
			}
		}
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
	if res.Database != nil {
		// A shared database linked to the template's services: the previews get its gateway.
		in.Databases.PushPreviews(ctx, orgID, projectID)
	}
	return res, nil
}
