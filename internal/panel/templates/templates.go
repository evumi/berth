// Package templates is the app catalog: the embedded templates plus an optional remote catalog
// (remote.go). A template is a compose file plus metadata; installing one generates its secrets
// server side, creates its database (when it has one) through internal/panel/databases and its
// services through the compose importer, and links them. Image tags are pinned; the catalog
// test imports every template.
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
	"log/slog"
	"maps"
	"math/big"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing/fstest"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/sync/errgroup"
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
	Key         string `yaml:"key" json:"key"`
	Description Text   `yaml:"description" json:"description"`
	Generate    string `yaml:"generate,omitempty" json:"generate,omitempty"` // password | password_symbols | secret | uuid | base64 | bcrypt
	// From names the variable a derived generator (bcrypt) hashes. Only valid with a derived
	// generator; it must name another variable of the template that is not derived itself.
	From     string  `yaml:"from,omitempty" json:"from,omitempty"`
	Default  *string `yaml:"default,omitempty" json:"default,omitempty"`
	Required bool    `yaml:"required,omitempty" json:"required"`
}

// Categories is the closed list of template categories, defined once: the loader validates
// against it and the web picker mirrors it (web/src/lib/template-categories.ts).
var Categories = []string{
	"ai", "analytics", "automation", "cms", "communication", "database", "development", "files",
	"finance", "identity", "media", "monitoring", "productivity", "search", "security", "other",
}

// derivedGenerators compute their value from another variable (Variable.From).
var derivedGenerators = map[string]bool{"bcrypt": true}

// bcryptCost is the cost of a derived bcrypt hash.
const bcryptCost = 10

// Database is one of the template's managed databases. A "new" bind gets its credentials baked
// into the compose file at install time, exactly as before this field existed: ${DB_HOST},
// ${DB_PORT}, ${DB_USER}, ${DB_PASSWORD}, ${DB_NAME} and ${DB_URL} for the legacy singular
// `database` field (EnvPrefix defaults to DB there), or ${<EnvPrefix>_HOST} etc for a `databases`
// entry. An "existing" bind never bakes anything into compose: the application receives the
// same keys as ordinary ServiceLink variables instead (databases.LinkExisting), so they keep
// following the bound database (its host, and for redis its shared password) across
// redeployments. See docs/ARCHITECTURE.md "template databases".
type Database struct {
	Name     string   `yaml:"name" json:"name"`
	Kind     string   `yaml:"kind" json:"kind"`
	Replicas int      `yaml:"replicas,omitempty" json:"replicas,omitempty"`
	PoolMode string   `yaml:"pool_mode,omitempty" json:"pool_mode,omitempty"`
	LinkTo   []string `yaml:"link_to" json:"link_to"`
	// EnvPrefix is the compose/variable prefix (${PREFIX_HOST}, ...). Unique within the
	// template; must not clash with a declared variable or project_variable key. Required in
	// `databases`; defaults to DB for the legacy singular `database` field.
	EnvPrefix string `yaml:"env_prefix,omitempty" json:"env_prefix,omitempty"`
	// Bind is "new" (install always creates a fresh database), "existing" (install must bind
	// one of the project's existing databases of the same kind) or "either" (the caller chooses
	// at install time). Default "new". Only postgres, redis and libsql support "existing"/"either"
	// (databases.Bindable); any other kind is refused at catalog load/validation time.
	Bind string `yaml:"bind,omitempty" json:"bind,omitempty"`
	// Image runs this image in place of the kind's pinned one, exactly as the API's
	// database_custom_image: Kind and the (default) version still decide the data directory,
	// member script, probe, proxy and backups, so the image must be built on that version's
	// official one (for example pgvector/pgvector or postgis/postgis for postgres). It must be
	// a valid image reference pinned by digest (name@sha256:...), and not a Berth-built name.
	// There is no pull credential: a template's image is public. Ignored when the install
	// binds an existing database (Bind existing, or either with an existing choice).
	Image string `yaml:"image,omitempty" json:"image,omitempty"`
}

// bindModes are the valid Database.Bind values.
var bindModes = map[string]bool{"new": true, "existing": true, "either": true}

// envPrefixPattern is every legal Database.EnvPrefix: an uppercase identifier, so it never
// collides with a lowercase/mixed-case compose environment key by accident and reads clearly
// next to the generated _HOST/_PORT/... suffixes.
var envPrefixPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,30}$`)

// DuckDB gives one compose service an embedded DuckDB database (core.Service.DuckDB). R2
// names the template variables that hold the bucket settings: when the bucket variable is
// filled the database lives in R2, otherwise in the service's volume. The credential
// variables must also be passed to the service in the compose file (as
// DUCKDB_S3_ACCESS_KEY_ID and DUCKDB_S3_SECRET_ACCESS_KEY) so they are stored encrypted.
type DuckDB struct {
	Service   string    `yaml:"service" json:"service"`
	Writer    string    `yaml:"writer,omitempty" json:"writer,omitempty"` // core.DuckDB.Writer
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

// Integration names the integration that manages one compose service. The installer marks the
// service (core.Service.Integration), and production then receives the integration's enrollment
// variable.
type Integration struct {
	Kind    string `yaml:"kind" json:"kind"`
	Service string `yaml:"service" json:"service"`
}

// Rollout supplies Berth settings that Compose cannot express. VolumeOverlap is an
// application contract: use it only when old and new processes can share the volumes.
// Strategy is optional: empty leaves the choice to core.Service.Defaults (bluegreen, or
// recreate for a service with volumes and no volume_overlap). StartTimeoutSeconds is optional
// too (0 keeps the default); the bounds match the compose importer's start_period mapping.
type Rollout struct {
	Strategy            core.Strategy `yaml:"strategy,omitempty" json:"strategy,omitempty"`
	VolumeOverlap       bool          `yaml:"volume_overlap,omitempty" json:"volume_overlap,omitempty"`
	HealthPath          string        `yaml:"health_path,omitempty" json:"health_path,omitempty"`
	StartTimeoutSeconds int           `yaml:"start_timeout_seconds,omitempty" json:"start_timeout_seconds,omitempty"`
}

const (
	minRolloutStartTimeout = 120
	maxRolloutStartTimeout = 3600
)

// Template is one catalog entry.
type Template struct {
	ID             string `yaml:"id" json:"id"`
	Kind           string `yaml:"kind,omitempty" json:"kind"`
	Repo           string `yaml:"repo,omitempty" json:"repo,omitempty"`
	Branch         string `yaml:"branch,omitempty" json:"branch,omitempty"`
	Subdir         string `yaml:"subdir,omitempty" json:"subdir,omitempty"`
	WorkerDatabase string `yaml:"worker_database,omitempty" json:"worker_database,omitempty"`
	Name           string `yaml:"name" json:"name"`
	Description    Text   `yaml:"description" json:"description"`
	Icon           string `yaml:"icon" json:"icon"`
	// Category is optional and one of Categories; the picker groups and falls back to an icon by it.
	Category string `yaml:"category,omitempty" json:"category,omitempty"`
	Website  string `yaml:"website" json:"website,omitempty"`
	// Database is the legacy single-database field (compose templates only, or a Git template's
	// D2 database); Databases is the current, possibly-multiple form. A template declares one or
	// the other, never both (load rejects it). After a template is loaded, a compose template's
	// Databases is always populated (the legacy field normalizes into a one-entry Databases with
	// EnvPrefix DB and Bind new); installers read only Databases. A Git template's D2 database
	// stays in Database alone (git.go's own, unchanged, single-libsql-database rule); Databases
	// is always empty there.
	Database  *Database  `yaml:"database,omitempty" json:"database,omitempty"`
	Databases []Database `yaml:"databases,omitempty" json:"databases,omitempty"`
	DuckDB    *DuckDB    `yaml:"duckdb,omitempty" json:"duckdb,omitempty"`
	// Integration marks one compose service as managed by an integration (core.Service.Integration).
	Integration *Integration       `yaml:"integration,omitempty" json:"integration,omitempty"`
	Rollouts    map[string]Rollout `yaml:"rollouts,omitempty" json:"rollouts,omitempty"`
	// ProjectVariables are lifted from Compose into production's project scope.
	ProjectVariables []string   `yaml:"project_variables,omitempty" json:"project_variables,omitempty"`
	Variables        []Variable `yaml:"variables" json:"variables"`
	Compose          string     `yaml:"compose" json:"-"`
	// Services are the compose service names (filled at load).
	Services []string `yaml:"-" json:"services"`
	// Images lets the installer UI match saved pull credentials without exposing Compose inputs.
	Images map[string]string `yaml:"-" json:"images,omitempty"`
	// Source is SourceBuiltin or SourceRemote; Commit is the remote catalog's source commit.
	// Neither can be set by a template file (KnownFields rejects them).
	Source string `yaml:"-" json:"source"`
	Commit string `yaml:"-" json:"commit,omitempty"`
}

var (
	loadOnce sync.Once
	catalog  []Template
	loadErr  error
	idRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)
	imageTag = regexp.MustCompile(`image:\s*["']?([^\s"']+)`)
)

// builtinTemplates returns the embedded catalog sorted by id. It panics if the embedded
// catalog is broken (the package tests guarantee it is not).
func builtinTemplates() []Template {
	loadOnce.Do(func() {
		catalog, loadErr = load(catalogFS)
		for i := range catalog {
			catalog[i].Source = SourceBuiltin
		}
	})
	if loadErr != nil {
		panic(loadErr)
	}
	return catalog
}

// All returns the built-in templates plus the active remote catalog's, sorted by id.
func All() []Template {
	builtin := builtinTemplates()
	var remote []Template
	if r := active.Load(); r != nil {
		remote = r.Templates()
	}
	if len(remote) == 0 {
		return builtin
	}
	out := make([]Template, 0, len(builtin)+len(remote))
	out = append(append(out, builtin...), remote...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Get returns a copy of the template with id as the catalog has it now; an install keeps
// using that copy even if the remote catalog changes meanwhile.
func Get(id string) (*Template, bool) {
	for _, t := range All() {
		if t.ID == id {
			return &t, true
		}
	}
	return nil, false
}

func load(fsys fs.FS) ([]Template, error) { return loadWith(fsys, true) }

// loadWith is load with a choice of strictness: strict rejects fields this version does not
// know (the built-in catalog and custom installs); lenient ignores them (the remote catalog,
// see parseCatalog; it also drops an unknown category instead of failing). Every other rule is identical.
func loadWith(fsys fs.FS, strict bool) ([]Template, error) {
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
		dec.KnownFields(strict)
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
		if t.Website != "" {
			u, err := url.Parse(t.Website)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				return nil, fmt.Errorf("template %s: website must be an http(s) URL", t.ID)
			}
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
		if t.Category != "" && !slices.Contains(Categories, t.Category) {
			if !strict {
				// A category a newer catalog added is a display hint: drop it (the console treats
				// an unknown category as absent) instead of rejecting every template.
				slog.Warn("template catalog: unknown category dropped", "template", t.ID, "category", t.Category)
				t.Category = ""
			} else {
				return nil, fmt.Errorf("template %s: unknown category %q (use one of %s)", t.ID, t.Category, strings.Join(Categories, ", "))
			}
		}
		if len(t.Variables) > maxTemplateVariables {
			return nil, fmt.Errorf("template %s: at most %d variables are allowed", t.ID, maxTemplateVariables)
		}
		bcryptVars := 0
		for _, v := range t.Variables {
			switch v.Generate {
			case "", "password", "password_symbols", "secret", "uuid", "base64":
			case "bcrypt":
				bcryptVars++
			default:
				return nil, fmt.Errorf("template %s: variable %s: unknown generator %q", t.ID, v.Key, v.Generate)
			}
		}
		if bcryptVars > maxTemplateBcryptVariables {
			return nil, fmt.Errorf("template %s: at most %d bcrypt variables are allowed", t.ID, maxTemplateBcryptVariables)
		}
		if err := validateDerived(&t); err != nil {
			return nil, fmt.Errorf("template %s: %w", t.ID, err)
		}
		if err := normalizeDatabases(&t); err != nil {
			return nil, fmt.Errorf("template %s: %w", t.ID, err)
		}
		var doc struct {
			Services map[string]any `yaml:"services"`
		}
		if err := yaml.Unmarshal([]byte(t.Compose), &doc); err != nil {
			return nil, fmt.Errorf("template %s: compose: %w", t.ID, err)
		}
		for name, raw := range doc.Services {
			t.Services = append(t.Services, name)
			if service, ok := raw.(map[string]any); ok {
				if err := checkVolumeTargets(service); err != nil {
					return nil, fmt.Errorf("template %s: service %s: %w", t.ID, name, err)
				}
				if image, ok := service["image"].(string); ok && image != "" {
					if t.Images == nil {
						t.Images = map[string]string{}
					}
					t.Images[name] = image
				}
			}
		}
		sort.Strings(t.Services)
		for name, r := range t.Rollouts {
			if _, ok := doc.Services[name]; !ok {
				return nil, fmt.Errorf("template %s: rollout service %s is missing", t.ID, name)
			}
			if r.Strategy != "" && r.Strategy != core.StrategyBlueGreen && r.Strategy != core.StrategyRolling && r.Strategy != core.StrategyRecreate {
				return nil, fmt.Errorf("template %s: invalid rollout strategy %q for %s (use bluegreen, rolling or recreate, or omit it)", t.ID, r.Strategy, name)
			}
			if r.StartTimeoutSeconds != 0 && (r.StartTimeoutSeconds < minRolloutStartTimeout || r.StartTimeoutSeconds > maxRolloutStartTimeout) {
				return nil, fmt.Errorf("template %s: rollout start_timeout_seconds for %s must be between %d and %d", t.ID, name, minRolloutStartTimeout, maxRolloutStartTimeout)
			}
			if r.HealthPath != "" && !strings.HasPrefix(r.HealthPath, "/") {
				return nil, fmt.Errorf("template %s: rollout health path must start with /", t.ID)
			}
			if t.DuckDB != nil && t.DuckDB.Service == name && (t.DuckDB.Writer == "" && (r.VolumeOverlap || r.Strategy != core.StrategyRecreate)) {
				return nil, fmt.Errorf("template %s: DuckDB owner must set strategy recreate without volume overlap", t.ID)
			}
		}
		if err := validateDuckDB(&t); err != nil {
			return nil, fmt.Errorf("template %s: %w", t.ID, err)
		}
		if err := validateIntegration(&t); err != nil {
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

// normalizeDatabases folds the legacy singular Database into Databases (so every installer
// reads only Databases, for a compose template) and validates every entry: kind, replicas
// (unchanged from before Databases existed), a unique, non-clashing EnvPrefix, and a supported
// Bind. A Git template keeps its own single-Database (D2) path entirely unchanged (git.go);
// Databases must be empty there and this never touches t.Database.
func normalizeDatabases(t *Template) error {
	if t.Database != nil && len(t.Databases) > 0 {
		return fmt.Errorf("database and databases cannot both be set: %w", core.ErrInvalid)
	}
	if t.Kind == "git" {
		if len(t.Databases) > 0 {
			return fmt.Errorf("git templates use database (D2), not databases: %w", core.ErrInvalid)
		}
		return nil // git.go's validateKind already validated the single Database (D2) rule.
	}
	if t.Database != nil {
		d := *t.Database
		if d.EnvPrefix == "" {
			d.EnvPrefix = "DB"
		}
		if d.Bind == "" {
			d.Bind = "new"
		}
		t.Databases = []Database{d}
	}
	if len(t.Databases) == 0 {
		return nil
	}
	known := map[string]bool{}
	for _, v := range t.Variables {
		known[v.Key] = true
	}
	for _, k := range t.ProjectVariables {
		known[k] = true
	}
	seenName, seenPrefix := map[string]bool{}, map[string]bool{}
	for i := range t.Databases {
		d := &t.Databases[i]
		if d.Name == "" || seenName[d.Name] {
			return fmt.Errorf("database %d: missing or duplicate name: %w", i, core.ErrInvalid)
		}
		seenName[d.Name] = true
		if !databases.ValidKind(d.Kind) {
			return fmt.Errorf("database %s: unknown database kind %q", d.Name, d.Kind)
		}
		if err := databases.ValidatePoolMode(d.Kind, d.PoolMode); err != nil {
			return fmt.Errorf("database %s: %w", d.Name, err)
		}
		if d.Replicas < 0 || d.Replicas > databases.MaxMembers ||
			(d.Replicas > 1 && !databases.Clustered(d.Kind)) ||
			(d.Kind == "mongodb" && d.Replicas == 2) || (d.Kind == "redis" && d.Replicas > 1 && d.Replicas%2 == 0) {
			return fmt.Errorf("database %s: invalid replicas: %w", d.Name, core.ErrInvalid)
		}
		if d.Image != "" {
			if !core.ValidImageRef(d.Image) {
				return fmt.Errorf("database %s: image must be a valid image reference, e.g. postgis/postgis:17-3.5@sha256:...: %w", d.Name, core.ErrInvalid)
			}
			if !strings.Contains(d.Image, "@sha256:") {
				return fmt.Errorf("database %s: image must be pinned by digest (name@sha256:...): %w", d.Name, core.ErrInvalid)
			}
			if strings.HasPrefix(strings.ToLower(d.Image), "berth/") {
				return fmt.Errorf("database %s: names under berth/ are reserved for images Berth builds: %w", d.Name, core.ErrInvalid)
			}
		}
		if d.Bind == "" {
			d.Bind = "new"
		}
		if !bindModes[d.Bind] {
			return fmt.Errorf("database %s: bind must be new, existing or either: %w", d.Name, core.ErrInvalid)
		}
		if d.Bind != "new" && !databases.Bindable(d.Kind) {
			return fmt.Errorf("database %s: binding an existing %s database is not supported yet; only postgres, redis and libsql: %w", d.Name, d.Kind, core.ErrInvalid)
		}
		if d.EnvPrefix == "" || !envPrefixPattern.MatchString(d.EnvPrefix) {
			return fmt.Errorf("database %s: env_prefix must be an uppercase identifier: %w", d.Name, core.ErrInvalid)
		}
		if seenPrefix[d.EnvPrefix] {
			return fmt.Errorf("duplicate env_prefix %q: %w", d.EnvPrefix, core.ErrInvalid)
		}
		seenPrefix[d.EnvPrefix] = true
		if known[d.EnvPrefix] {
			return fmt.Errorf("env_prefix %q clashes with a declared variable: %w", d.EnvPrefix, core.ErrInvalid)
		}
		suffixes := []string{"_HOST", "_PORT", "_USER", "_PASSWORD", "_NAME", "_URL", "_DB"}
		for _, suffix := range suffixes {
			if known[d.EnvPrefix+suffix] {
				return fmt.Errorf("env_prefix %q clashes with declared variable %s: %w", d.EnvPrefix, d.EnvPrefix+suffix, core.ErrInvalid)
			}
		}
	}
	return nil
}

// validateDerived checks the `from` of derived variables: required for a derived generator,
// refused otherwise, and it must name another variable that is not itself derived (one level
// only, so there is no ordering or cycle to resolve).
func validateDerived(t *Template) error {
	byKey := map[string]Variable{}
	for _, v := range t.Variables {
		byKey[v.Key] = v
	}
	for _, v := range t.Variables {
		if !derivedGenerators[v.Generate] {
			if v.From != "" {
				return fmt.Errorf("variable %s: from is only valid with generate: bcrypt: %w", v.Key, core.ErrInvalid)
			}
			continue
		}
		src, ok := byKey[v.From]
		switch {
		case v.From == "":
			return fmt.Errorf("variable %s: generate: %s needs from: <another variable>: %w", v.Key, v.Generate, core.ErrInvalid)
		case v.From == v.Key || !ok:
			return fmt.Errorf("variable %s: from %q must name another variable of the template: %w", v.Key, v.From, core.ErrInvalid)
		case derivedGenerators[src.Generate]:
			return fmt.Errorf("variable %s: from %q is itself derived: %w", v.Key, v.From, core.ErrInvalid)
		}
	}
	return nil
}

// ParseCustom loads one template document that is not in a catalog, with exactly the
// built-in catalog's strict validation (unknown fields are errors). Its Source is
// SourceCustom. Errors are the loader's own messages.
func ParseCustom(doc []byte) (*Template, error) {
	all, err := load(fstest.MapFS{"catalog/custom.yaml": &fstest.MapFile{Data: doc}})
	if err != nil {
		return nil, err
	}
	t := all[0]
	t.Source = SourceCustom
	return &t, nil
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

func validateIntegration(t *Template) error {
	i := t.Integration
	if i == nil {
		return nil
	}
	if t.Kind == "git" {
		return fmt.Errorf("integration is for compose templates: %w", core.ErrInvalid)
	}
	if i.Kind != "evumi" {
		return fmt.Errorf("integration kind %q is not supported: %w", i.Kind, core.ErrInvalid)
	}
	if at := sort.SearchStrings(t.Services, i.Service); at == len(t.Services) || t.Services[at] != i.Service {
		return fmt.Errorf("integration service %q is not in the compose file: %w", i.Service, core.ErrInvalid)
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
		db := &core.DuckDB{MountPath: d.MountPath, Storage: core.DuckDBStorageLocal, Writer: d.Writer}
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
	for pass := 0; pass < 2; pass++ { // derived variables after the ones they read
		if err := t.resolvePass(given, known, out, pass == 1); err != nil {
			return nil, err
		}
	}
	for k := range given {
		if !known[k] {
			return nil, &InputError{"variables." + k, "template " + t.ID + " has no variable " + k}
		}
	}
	return out, nil
}

func (t *Template) resolvePass(given map[string]string, known map[string]bool, out map[string]string, derived bool) error {
	for _, v := range t.Variables {
		if derivedGenerators[v.Generate] != derived {
			continue
		}
		known[v.Key] = true
		val, ok := given[v.Key]
		switch {
		case ok && val != "":
		case derived:
			h, err := derive(v.Generate, out[v.From])
			if err != nil {
				return &InputError{"variables." + v.From, err.Error()}
			}
			val = h
			if val == "" && v.Default != nil {
				val = *v.Default
			}
			if val == "" && v.Required {
				return &InputError{"variables." + v.Key, v.Key + " is required"}
			}
		case v.Generate != "":
			val = generate(v.Generate)
		case v.Default != nil:
			val = *v.Default
		case v.Required:
			return &InputError{"variables." + v.Key, v.Key + " is required"}
		}
		if len(val) > 4096 {
			return &InputError{"variables." + v.Key, v.Key + " is longer than 4096 characters"}
		}
		out[v.Key] = val
	}
	return nil
}

// derive computes a derived variable's value from its source's. An empty source gives an
// empty value (the source was optional and left blank).
func derive(kind, from string) (string, error) {
	if from == "" {
		return "", nil
	}
	switch kind {
	case "bcrypt":
		h, err := bcrypt.GenerateFromPassword([]byte(from), bcryptCost)
		if err != nil { // bcrypt refuses more than 72 bytes
			return "", errors.New("the value cannot be hashed with bcrypt (at most 72 bytes)")
		}
		return string(h), nil
	}
	return "", fmt.Errorf("unknown derived generator %q", kind)
}

// generatedValues returns a fresh value for every generated variable (derived ones hash the
// fresh value of their source, or its default when the source is not generated), for
// environments other than the one the caller filled in.
func (t *Template) generatedValues() map[string]string {
	out := map[string]string{}
	src := map[string]string{}
	for _, v := range t.Variables {
		if v.Generate != "" && !derivedGenerators[v.Generate] {
			val := generate(v.Generate)
			out[v.Key] = val
			src[v.Key] = val
		} else if v.Generate == "" && v.Default != nil {
			src[v.Key] = *v.Default
		}
	}
	for _, v := range t.Variables {
		if derivedGenerators[v.Generate] {
			out[v.Key], _ = derive(v.Generate, src[v.From])
		}
	}
	return out
}

func generate(kind string) string {
	switch kind {
	case "password":
		return databases.Password(24)
	case "password_symbols":
		return passwordWithSymbols(24)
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

const (
	// PasswordSymbols are the symbols of generate: password_symbols. None of them is special in
	// a shell-free env value, YAML, Compose interpolation ($) or URL userinfo (@ : / ? # %).
	PasswordSymbols            = "-_.~!*+="
	alnumChars                 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	allPasswordChars           = alnumChars + PasswordSymbols
	maxTemplateVariables       = 256
	maxTemplateBcryptVariables = 16
)

var (
	alnumBound       = big.NewInt(int64(len(alnumChars)))
	allPasswordBound = big.NewInt(int64(len(allPasswordChars)))
)

// passwordWithSymbols draws n characters (clamped to at least 4 so every class can appear) that
// always include an upper-case letter, a lower-case letter, a digit and a symbol (apps with a
// password policy refuse plain alphanumerics). The first character is alphanumeric so the value
// never looks like a flag. A draw missing a class is repeated, which keeps the rest uniform.
func passwordWithSymbols(n int) string {
	if n < 4 {
		n = 4
	}
	pick := func(set string, bound *big.Int) byte {
		v, err := rand.Int(rand.Reader, bound)
		if err != nil {
			panic("templates: crypto/rand failed: " + err.Error())
		}
		return set[v.Int64()]
	}
	b := make([]byte, n)
	for {
		var upper, lower, digit, symbol bool
		for i := range b {
			if i == 0 {
				b[i] = pick(alnumChars, alnumBound)
			} else {
				b[i] = pick(allPasswordChars, allPasswordBound)
			}
			switch c := b[i]; {
			case c >= 'A' && c <= 'Z':
				upper = true
			case c >= 'a' && c <= 'z':
				lower = true
			case c >= '0' && c <= '9':
				digit = true
			default:
				symbol = true
			}
		}
		if upper && lower && digit && symbol {
			return string(b)
		}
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
	// RegistryCredentials overrides automatic same-registry matching per Compose service.
	// An explicit empty ID opts out and pulls anonymously.
	RegistryCredentials map[string]string
	// AuthorizeRegistryCredential applies the caller's permission before attaching credentials.
	AuthorizeRegistryCredential func() error
	// Queue runs after commit, database first. Errors become warnings.
	Queue func(context.Context, store.OrgStore, *core.Service, *core.Environment) (*core.Deployment, error)
	// ValidateDatabase normalizes the database service like the API does (may be nil).
	ValidateDatabase func(*core.Service) error
	// D2 provides libSQL to Git templates that declare a database (may be nil otherwise).
	D2 D2
	// Fetcher copies a Git template's source at install time (required for Git templates).
	Fetcher Fetcher
}

// DatabaseChoice is how the caller resolves one of a template's declared Databases whose Bind
// is not fixed to "new": Mode is "new" or "existing" (required when Bind is "existing"; for
// "either" it defaults to "new" when omitted, keeping a caller that does not know about binding
// working exactly like a fixed "new" database); ServiceID names the existing database service
// to bind when Mode is "existing". Keyed by Database.EnvPrefix.
type DatabaseChoice struct {
	Mode      string `json:"mode"`
	ServiceID string `json:"service_id,omitempty"`
}

// BoundDatabase is one of the template's databases the install bound to an existing service
// instead of creating (never deleted or deployed by this install).
type BoundDatabase struct {
	EnvPrefix string `json:"env_prefix"`
	ServiceID string `json:"service_id"`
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
	// PublicPorts are the public TCP/UDP ports the template's x-berth-public-ports created,
	// with their host ports.
	PublicPorts []compose.AllocatedPublicPort `json:"public_ports,omitempty"`
	// Database is the first newly created database, kept for callers that only know about a
	// single database; Databases lists every one a "new" bind created, in template order.
	Database  *core.Service  `json:"database,omitempty"`
	Databases []core.Service `json:"databases,omitempty"`
	// Bound lists the template's "existing" binds: never created, never deleted or deployed by
	// this install.
	Bound    []BoundDatabase   `json:"bound,omitempty"`
	D2       bool              `json:"d2,omitempty"`
	Warnings []compose.Warning `json:"warnings"`
}

// plannedDB is one of a template's Databases resolved to a concrete install action: service
// (and creds) set for a "new" bind, existing set for an "existing" bind, never both.
type plannedDB struct {
	spec     Database
	service  *core.Service
	creds    *databases.Credentials
	existing *core.Service
}

// resolveDatabases turns t.Databases into concrete actions, validating every choice the caller
// made for a database whose Bind is not fixed to "new": the chosen service is a database, in
// this org (os is already org-scoped) and project, and of the declared kind. It never trusts a
// client-supplied host, port or credential: only a service id, re-read from the store.
func (in *Installer) resolveDatabases(ctx context.Context, os store.OrgStore, t *Template, projectID string, choices map[string]DatabaseChoice) ([]plannedDB, error) {
	out := make([]plannedDB, 0, len(t.Databases))
	for _, d := range t.Databases {
		mode := d.Bind
		if d.Bind == "either" {
			mode = "new"
			if c, ok := choices[d.EnvPrefix]; ok && c.Mode != "" {
				mode = c.Mode
			}
		}
		switch mode {
		case "new":
			out = append(out, plannedDB{spec: d})
		case "existing":
			if !databases.Bindable(d.Kind) {
				// Unreachable: normalizeDatabases already refused this at catalog load time.
				return nil, &InputError{"databases." + d.EnvPrefix, "binding an existing " + d.Kind + " database is not supported"}
			}
			c, ok := choices[d.EnvPrefix]
			if !ok || c.ServiceID == "" {
				return nil, &InputError{"databases." + d.EnvPrefix, "database " + d.EnvPrefix + " must bind an existing " + d.Kind + " service (service_id)"}
			}
			svc, err := os.Service(ctx, c.ServiceID)
			if err != nil {
				return nil, err
			}
			if svc.ProjectID != projectID {
				return nil, &InputError{"databases." + d.EnvPrefix, "the selected service is not in this project"}
			}
			if !databases.IsDatabase(svc) {
				return nil, &InputError{"databases." + d.EnvPrefix, "the selected service is not a database"}
			}
			if svc.Source.DatabaseKind != d.Kind {
				return nil, &InputError{"databases." + d.EnvPrefix, "the selected service is not a " + d.Kind + " database"}
			}
			if d.PoolMode != "" && databases.PostgresPoolMode(svc) != d.PoolMode {
				return nil, &InputError{"databases." + d.EnvPrefix, "the selected PostgreSQL service must use " + d.PoolMode + " pooling; change its database settings and deploy it before binding"}
			}
			if svc.Platform == core.PlatformD2 {
				return nil, &InputError{"databases." + d.EnvPrefix, "a D2 database cannot be bound"}
			}
			out = append(out, plannedDB{spec: d, existing: svc})
		default:
			return nil, &InputError{"databases." + d.EnvPrefix, "mode must be new or existing"}
		}
	}
	return out, nil
}

// plan resolves variables, generates credentials for every "new" database, parses the compose
// file and returns one plannedDB per declared database. A "new" database's credentials are
// baked into compose (${<EnvPrefix>_...}), exactly as before this supported more than one
// database; an "existing" (bound) database contributes nothing to compose (its variables are
// never baked in: see databases.LinkExisting and ARCHITECTURE "template databases"), so any
// ${<EnvPrefix>_...} reference in the file resolves to an empty string with a warning until
// Install sets the real, live values afterward through the ordinary ServiceLink mechanism.
func (in *Installer) plan(ctx context.Context, os store.OrgStore, t *Template, projectID string, given map[string]string, choices map[string]DatabaseChoice) (*compose.Plan, []plannedDB, map[string]string, error) {
	vars, err := t.Resolve(given)
	if err != nil {
		return nil, nil, nil, err
	}
	env := map[string]string{}
	maps.Copy(env, vars)
	resolved, err := in.resolveDatabases(ctx, os, t, projectID, choices)
	if err != nil {
		return nil, nil, nil, err
	}
	var org *core.Org
	var prodHost func(serviceID string) (string, error)
	if len(resolved) > 0 {
		environments, err := os.Environments(ctx, projectID)
		if err != nil {
			return nil, nil, nil, err
		}
		prodEnvID := ""
		for _, environment := range environments {
			if environment.Kind == core.EnvProduction {
				prodEnvID = environment.ID
				break
			}
		}
		if prodEnvID == "" {
			return nil, nil, nil, fmt.Errorf("project has no production environment: %w", core.ErrNotFound)
		}
		prodHost = func(serviceID string) (string, error) {
			// The database is only planned here, so no persisted DNS identity or live alias
			// exists yet. Its legacy address remains registered after the first deployment too.
			return core.ServiceHostname(serviceID, prodEnvID), nil
		}
	}
	for i := range resolved {
		pd := &resolved[i]
		if pd.existing != nil {
			continue
		}
		if org == nil {
			o, err := os.Get(ctx)
			if err != nil {
				return nil, nil, nil, err
			}
			org = o
		}
		k, _ := databases.Lookup(pd.spec.Kind)
		db := &core.Service{ID: ids.NewService(org.Slug), Name: pd.spec.Name, Slug: compose.Slugify(pd.spec.Name), ProjectID: projectID,
			Source: core.Source{Type: core.SourceDatabase, DatabaseKind: k.Name, DatabasePoolMode: pd.spec.PoolMode}}
		if pd.spec.Image != "" {
			// As the API's database_custom_image: Normalize keeps the image, ValidateDatabase
			// (the API's own checks) refuses a reserved one.
			db.Source.DatabaseCustomImage, db.Source.Image = true, pd.spec.Image
		}
		db.Resources.MemoryMB = k.MemoryMB
		db.Replicas = pd.spec.Replicas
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
		host, err := prodHost(db.ID)
		if err != nil {
			return nil, nil, nil, err
		}
		p := pd.spec.EnvPrefix
		env[p+"_HOST"], env[p+"_PORT"], env[p+"_USER"], env[p+"_PASSWORD"], env[p+"_NAME"] = host, strconv.Itoa(k.Port), c.User, c.Password, c.Database
		env[p+"_URL"] = databases.URL(k.Name, host, c)
		pd.service, pd.creds = db, &c
	}
	plan, err := compose.Parse(ctx, []byte(t.Compose), compose.Options{Env: env})
	if err != nil {
		return nil, nil, nil, redactError(err, env)
	}
	t.keepDerivedSources(plan, vars)
	for _, p := range plan.Services {
		if t.Integration != nil && p.ComposeName == t.Integration.Service {
			p.Service.Integration = t.Integration.Kind
		}
	}
	for _, p := range plan.Services {
		if r, ok := t.Rollouts[p.ComposeName]; ok {
			p.Service.VolumeOverlap = r.VolumeOverlap
			// Parse already ran Defaults (recreate for a volume service); clear it so the
			// overlap flag is honoured when the template names no strategy.
			p.Service.Strategy = r.Strategy
			if r.HealthPath != "" {
				p.Service.Health.Path = r.HealthPath
			}
			if r.StartTimeoutSeconds > 0 {
				p.Service.Health.StartTimeoutSecs = r.StartTimeoutSeconds
			}
			p.Service.Defaults()
			if r.Strategy != "" && p.Service.Strategy != r.Strategy {
				return nil, nil, nil, fmt.Errorf("template %s: rollout for %s needs volume_overlap: %w", t.ID, p.ComposeName, core.ErrInvalid)
			}
		}
	}
	if err := t.applyDuckDB(plan, vars); err != nil {
		return nil, nil, nil, err
	}
	if err := in.applyRegistryCredentials(ctx, os, plan); err != nil {
		return nil, nil, nil, err
	}
	if err := in.Importer.Check(ctx, os, projectID, plan); err != nil {
		return nil, nil, nil, redactError(err, env)
	}
	var existingServices []core.Service
	for i := range resolved {
		db := resolved[i].service
		if db == nil {
			continue
		}
		for _, p := range plan.Services {
			if p.Service.Slug == db.Slug {
				return nil, nil, nil, fmt.Errorf("template %s: database name clashes with a service: %w", t.ID, core.ErrInvalid)
			}
		}
		if existingServices == nil {
			if existingServices, err = os.Services(ctx, projectID); err != nil {
				return nil, nil, nil, err
			}
		}
		for _, s := range existingServices {
			if s.Slug == db.Slug {
				return nil, nil, nil, &compose.Error{Problems: []compose.Problem{{Service: db.Name, Message: "a service named " + db.Slug + " already exists in the project"}}}
			}
		}
	}
	return plan, resolved, env, nil
}

// keepDerivedSources stores the source of a derived variable (the plaintext behind a bcrypt
// hash) on every service that receives the derived value, as a regular hidden variable, whether
// or not the compose references it: otherwise the generated plaintext is stored nowhere and
// nobody can sign in. A service that already has the key keeps its own value.
func (t *Template) keepDerivedSources(plan *compose.Plan, vars map[string]string) {
	for _, v := range t.Variables {
		derived, plain := vars[v.Key], vars[v.From]
		if !derivedGenerators[v.Generate] || derived == "" || plain == "" {
			continue
		}
		for _, p := range plan.Services {
			if receives(p, derived) {
				p.SetVariable(v.From, plain)
			}
		}
	}
}

// receives reports whether the planned service gets value in a variable, its command, its
// entrypoint, or an inline config file.
func receives(p *compose.Planned, value string) bool {
	for _, x := range p.Values() {
		if strings.Contains(x, value) {
			return true
		}
	}
	for _, a := range [][]string{p.Service.Command, p.Service.Entrypoint} {
		if strings.Contains(strings.Join(a, " "), value) {
			return true
		}
	}
	for _, f := range p.Files {
		if c, ok := p.FileContent(f.Path); ok && strings.Contains(c, value) {
			return true
		}
	}
	return false
}

// linkToPlanIndices returns, for each name in names, the plan.Services indices whose compose
// name or slug matches - the same predicate Install uses after Apply to match LinkTo against
// the created services, applied here before Apply against the plan itself. compose.Importer.Apply
// returns created services in plan order, so a given index means the same service either way;
// this lets Install resolve which plan entries a database bind will land on before the services
// it binds to actually exist, which PrepareLinkExistingPostgres needs (see Install).
func linkToPlanIndices(plan *compose.Plan, names []string) []int {
	var idx []int
	for _, name := range names {
		for i, p := range plan.Services {
			if p.Service.Source.ComposeService == name || p.Service.Slug == compose.Slugify(name) {
				idx = append(idx, i)
			}
		}
	}
	return idx
}

// pendingBind is one database-bind match (a plannedDB with Bind=existing, matched to one
// plan.Services entry by LinkTo) that Install resolves before its write transaction starts.
// prepared is set only for a postgres bind: Install provisions it (the slow, agent-calling
// half of databases.LinkExisting) before the transaction, and commits the fast, store-only half
// inside it once planIndex's service actually exists. A redis bind has no agent call, so it
// stays nil here and is committed through the ordinary databases.LinkExisting, inline.
type pendingBind struct {
	pd        *plannedDB
	planIndex int
	prepared  *databases.PreparedPostgresLink
}

// Install creates the template's services in the project. With dryRun it only returns the
// plan. Everything is created in one transaction, except provisioning a Postgres bind's
// isolated database/role (databases.PrepareLinkExistingPostgres): that is an agent round trip,
// up to ~45s per environment, and runs before the transaction so it never holds the single
// sqlite writer. If the transaction then fails anyway, the already-provisioned role is dropped
// again (databases.RollbackLinkExistingPostgres) rather than left orphaned. dbChoices resolves
// every declared database whose Bind is not fixed to "new" (nil is fine when every database is
// "new", which includes every template that predates this field).
func (in *Installer) Install(ctx context.Context, orgID, projectID, by string, t *Template, given map[string]string, dryRun bool, dbChoices map[string]DatabaseChoice) (*Result, error) {
	if t.Kind == "git" {
		if len(in.RegistryCredentials) > 0 {
			return nil, &InputError{"registry_credentials", "pull credentials are only supported for image template services"}
		}
		return in.installApp(ctx, orgID, projectID, by, t, given, dryRun)
	}
	os := in.Store.Org(orgID)
	plan, planned, env, err := in.plan(ctx, os, t, projectID, given, dbChoices)
	if err != nil {
		return nil, err
	}
	all := make([]*core.Service, 0, len(plan.Services)+len(planned))
	for _, p := range plan.Services {
		all = append(all, &p.Service)
	}
	for _, pd := range planned {
		if pd.service != nil {
			all = append(all, pd.service)
		}
	}
	if in.Quota != nil {
		if err := in.Quota(ctx, os, all...); err != nil {
			return nil, err
		}
	}
	res := &Result{Warnings: redactWarnings(plan.Warnings, env), Services: []core.Service{}}
	addPlanned := func(pd plannedDB) {
		if pd.service != nil {
			res.Databases = append(res.Databases, *pd.service)
			if res.Database == nil {
				res.Database = pd.service
			}
		} else {
			res.Bound = append(res.Bound, BoundDatabase{EnvPrefix: pd.spec.EnvPrefix, ServiceID: pd.existing.ID})
		}
	}
	if dryRun {
		res.Planned = redactPlanned(plan.Services, env)
		for _, pd := range planned {
			addPlanned(pd)
		}
		return res, nil
	}
	// Resolve every database bind before the write transaction starts, and provision a postgres
	// one's isolated database/role right here (databases.PrepareLinkExistingPostgres): the
	// service each bind lands on is only created once the transaction runs (Apply), but
	// provisioning only needs the existing database and the project's environments, both of
	// which already exist. If a later prepare fails, roll back every one that already
	// succeeded (they are never anything the transaction itself touches, so nothing else needs
	// undoing) and fail before ever opening the transaction.
	var pending []pendingBind
	pgBindIndices := make([]int, 0, len(planned))
	for i := range planned {
		pd := &planned[i]
		if pd.existing == nil {
			continue
		}
		for _, idx := range linkToPlanIndices(plan, pd.spec.LinkTo) {
			pending = append(pending, pendingBind{pd: pd, planIndex: idx})
			if pd.existing.Source.DatabaseKind == "postgres" {
				pgBindIndices = append(pgBindIndices, len(pending)-1)
			}
		}
	}
	if len(pgBindIndices) == 1 {
		k := pgBindIndices[0]
		p, perr := in.Databases.PrepareLinkExistingPostgres(ctx, in.Store, orgID, pending[k].pd.existing.ID, t.ID, pending[k].pd.spec.PoolMode)
		if perr != nil {
			return nil, perr
		}
		pending[k].prepared = p
	} else if len(pgBindIndices) > 1 {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(4)
		for _, k := range pgBindIndices {
			k := k
			g.Go(func() error {
				p, perr := in.Databases.PrepareLinkExistingPostgres(gctx, in.Store, orgID, pending[k].pd.existing.ID, t.ID, pending[k].pd.spec.PoolMode)
				if perr != nil {
					return perr
				}
				pending[k].prepared = p
				return nil
			})
		}
		if perr := g.Wait(); perr != nil {
			rbCtx := context.WithoutCancel(ctx)
			for _, prev := range pending {
				if prev.prepared != nil {
					in.Databases.RollbackLinkExistingPostgres(rbCtx, in.Store, orgID, prev.prepared, by)
				}
			}
			return nil, perr
		}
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
		res.PublicPorts = plan.AllocatedPublicPorts()
		// Commit every resolved bind now that its service actually exists (created is in plan
		// order, matching the planIndex each pending entry was resolved against above). Only
		// store writes happen here - a postgres bind's agent round trip already ran before this
		// transaction opened.
		for i := range pending {
			pb := &pending[i]
			svcID := created[pb.planIndex].ID
			if pb.prepared != nil {
				if err := in.Databases.CommitLinkExistingPostgres(ctx, tx, orgID, pb.prepared, svcID, pb.pd.spec.EnvPrefix, by); err != nil {
					return err
				}
				continue
			}
			if err := in.Databases.LinkExisting(ctx, tx, orgID, pb.pd.existing.ID, svcID, t.ID, pb.pd.spec.EnvPrefix, by); err != nil {
				return err
			}
		}
		for _, pd := range planned {
			if pd.service != nil {
				var link []string
				for _, name := range pd.spec.LinkTo {
					for _, c := range created {
						if c.Source.ComposeService == name || c.Slug == compose.Slugify(name) {
							link = append(link, c.ID)
						}
					}
				}
				if err := in.Databases.Create(ctx, tx, orgID, pd.service, databases.CreateOptions{LinkTo: link, Credentials: pd.creds, UpdatedBy: by}); err != nil {
					return err
				}
			}
			addPlanned(pd)
		}
		return nil
	})
	if err != nil {
		// The transaction rolled back, including every bind it just committed; a postgres
		// bind's isolated database/role was provisioned before the transaction, though, and is
		// now an orphan unless it is dropped again.
		for _, pb := range pending {
			if pb.prepared != nil {
				in.Databases.RollbackLinkExistingPostgres(ctx, in.Store, orgID, pb.prepared, by)
			}
		}
		return nil, err
	}
	if len(res.Databases) > 0 || len(res.Bound) > 0 {
		// A shared database linked to the template's services: the previews get its gateway.
		in.Databases.PushPreviews(ctx, orgID, projectID)
	}
	return res, nil
}

// checkVolumeTargets applies the API's mount path rule to a service's volumes at load time, so
// a bad catalog or custom template fails immediately instead of at install. Bind mounts are
// refused here too (matching the compose importer).
func checkVolumeTargets(service map[string]any) error {
	vols, _ := service["volumes"].([]any)
	for _, v := range vols {
		target := ""
		switch x := v.(type) {
		case string:
			parts := strings.Split(x, ":")
			switch {
			case len(parts) == 1:
				target = parts[0]
			case strings.HasPrefix(parts[0], "/") || strings.HasPrefix(parts[0], ".") || strings.HasPrefix(parts[0], "~"):
				return fmt.Errorf("bind mount %q is not allowed; use a named volume", x)
			default:
				target = parts[1]
			}
		case map[string]any:
			typ, _ := x["type"].(string)
			switch typ {
			case "", "volume":
				target, _ = x["target"].(string)
			case "tmpfs":
				continue
			default:
				return fmt.Errorf("volume type %q is not allowed; use a named volume", typ)
			}
		default:
			return fmt.Errorf("invalid volume entry %v", v)
		}
		if strings.Contains(target, "${") {
			// Interpolated mount paths are validated after substitution in compose.Parse.
			continue
		}
		if err := core.ValidMountPath(target); err != nil {
			return fmt.Errorf("volume at %q: %w", target, err)
		}
	}
	return nil
}
