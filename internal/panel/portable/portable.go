// Package portable is Berth's export file format (issue #95): projects, their services,
// production variables (names and metadata; values only inside a passphrase-sealed envelope)
// and custom domains, as one versioned JSON or YAML document. It never carries IDs: an import
// matches projects and services by slug in the target organization.
package portable

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
)

// Header values.
const (
	APIVersion = "berth.dev/v1"
	Kind       = "BerthExport"
)

// Limits of one document.
const (
	MaxBytes     = 4 << 20
	MaxProjects  = 20
	MaxServices  = 50 // per project
	MaxVariables = 2000
	MaxDomains   = 100 // per project
	// MaxAllDomains bounds the domains of a whole document: each is checked and inserted while
	// the import holds the panel's write lock.
	MaxAllDomains  = 200
	ProductionName = "production"
)

// Document is one export file.
type Document struct {
	APIVersion string    `json:"apiVersion"`
	Kind       string    `json:"kind"`
	Metadata   Metadata  `json:"metadata"`
	Projects   []Project `json:"projects"`
	// Secrets holds the variable values when the export included them, sealed with a
	// passphrase. Values never appear anywhere else in the document.
	Secrets *secrets.Envelope `json:"secrets,omitempty"`
}

// Metadata describes the export. It is informative; an import never trusts it.
type Metadata struct {
	ExportedAt time.Time `json:"exported_at"`
	// Scope is org, project or service.
	Scope string `json:"scope"`
	// Values is "excluded" or "encrypted".
	Values   string    `json:"values"`
	Warnings []Warning `json:"warnings,omitempty"`
}

// Warning is something the export left out.
type Warning struct {
	Project string `json:"project,omitempty"`
	Service string `json:"service,omitempty"`
	Message string `json:"message"`
}

// Project is a project and everything exported with it.
type Project struct {
	Name string `json:"name"`
	Slug string `json:"slug"`
	// Previews, Protection and Toolbar are pointers so a file that leaves one out keeps the
	// target's setting (or the defaults on create) instead of turning protection off.
	Previews     *Previews             `json:"previews,omitempty"`
	Protection   *core.Protection      `json:"protection,omitempty"`
	Toolbar      *core.ToolbarSettings `json:"toolbar,omitempty"`
	Services     []Service             `json:"services"`
	Environments []Environment         `json:"environments"`
}

// Previews are the project's preview settings.
type Previews struct {
	Enabled   bool     `json:"enabled"`
	IdleHours int      `json:"idle_hours"`
	CopyKeys  []string `json:"copy_keys"`
}

// Service is a service's build and deploy settings.
type Service struct {
	Name               string           `json:"name"`
	Slug               string           `json:"slug"`
	Source             Source           `json:"source"`
	Kind               core.ServiceKind `json:"kind,omitempty"` // exported always; absent (older files): http
	Port               int              `json:"port"`
	ExtraPorts         []int            `json:"extra_ports,omitempty"`
	Public             bool             `json:"public"`
	Replicas           int              `json:"replicas"`
	Strategy           core.Strategy    `json:"strategy"`
	CanaryPercent      int              `json:"canary_percent,omitempty"`
	Health             core.HealthCheck `json:"health"`
	Resources          Resources        `json:"resources"`
	DrainSeconds       int              `json:"drain_seconds"`
	StopGraceSeconds   int              `json:"stop_grace_seconds"`
	Command            []string         `json:"command,omitempty"`
	Entrypoint         []string         `json:"entrypoint,omitempty"`
	User               string           `json:"user,omitempty"`
	Volumes            []core.Volume    `json:"volumes,omitempty"`
	VolumeOverlap      bool             `json:"volume_overlap,omitempty"`
	DuckDB             *core.DuckDB     `json:"duckdb,omitempty"`
	InstanceAddressing bool             `json:"instance_addressing,omitempty"`
	DeploymentRegions  []string         `json:"deployment_regions,omitempty"`
	Build              core.Build        `json:"build"`
	ProductionDeploy   string            `json:"production_deploy"`
	OTel               *core.ServiceOTel `json:"otel,omitempty"`
	ScaleToZero        *core.ScaleToZero `json:"scale_to_zero,omitempty"`
}

// Source is where the service comes from. IDs (GitHub repository, registry credential) are
// not portable and never exported.
type Source struct {
	Type           core.SourceType `json:"type"`
	RepoURL        string          `json:"repo_url,omitempty"`
	Branch         string          `json:"branch,omitempty"`
	Subdir         string          `json:"subdir,omitempty"`
	DockerfilePath string          `json:"dockerfile_path,omitempty"`
	Image          string          `json:"image,omitempty"`
	ComposeFile    string          `json:"compose_file,omitempty"`
	ComposeService string          `json:"compose_service,omitempty"`
}

// Resources are the container limits.
type Resources struct {
	CPUMilli        int `json:"cpu_milli"`
	CPURequestMilli int `json:"cpu_request_milli,omitempty"`
	MemoryMB        int `json:"memory_mb"`
	MemoryRequestMB int `json:"memory_request_mb,omitempty"`
	// MemoryPriority is low, normal or high; empty: automatic.
	MemoryPriority core.MemoryPriority `json:"memory_priority,omitempty"`
}

// Environment holds what an environment adds to its project: variables and domains. Only the
// production environment is exported; previews are created from pull requests.
type Environment struct {
	Name      string     `json:"name"`
	Variables []Variable `json:"variables"`
	Domains   []Domain   `json:"domains"`
	// ConfigFiles lists the services' config files without their content, like variables
	// without values: an import reports them as missing and the user adds them again.
	ConfigFiles []ConfigFile `json:"config_files,omitempty"`
}

// ConfigFile is the metadata of a service's config file. Its content (and any digest of it)
// is never exported.
type ConfigFile struct {
	Service string `json:"service"`
	Path    string `json:"path"`
	Mode    int    `json:"mode"`
	UID     int    `json:"uid"`
	GID     int    `json:"gid"`
	Size    int    `json:"size"`
}

// Variable is a variable's name and metadata. Value is always null: a file never carries a
// plaintext value. Encrypted marks a value held in the document's secrets envelope.
type Variable struct {
	Key string `json:"key"`
	// Service is the slug of the service the variable belongs to; "" for every service.
	Service   string  `json:"service,omitempty"`
	BuildTime bool    `json:"build_time,omitempty"`
	Value     *string `json:"value"`
	Encrypted bool    `json:"encrypted,omitempty"`
}

// Domain is a custom hostname of a service.
type Domain struct {
	Hostname string `json:"hostname"`
	Service  string `json:"service"`
}

// Ref names a variable's value inside the secrets envelope.
func Ref(project, env, service, key string) string {
	if service == "" {
		service = "*"
	}
	return project + "/" + env + "/" + service + "/" + key
}

var (
	slugRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
)

// ValidSlug reports whether s is a project or service slug.
func ValidSlug(s string) bool { return slugRE.MatchString(s) }

// ValidVarKey is the variable API's key rule.
func ValidVarKey(k string) bool {
	return core.ValidVarKey(k) && !strings.HasPrefix(strings.ToUpper(k), "BERTH_")
}

// Error is a problem with the document itself, safe to show.
type Error struct{ Problems []string }

func (e *Error) Error() string { return strings.Join(e.Problems, "; ") }
func (e *Error) Unwrap() error { return core.ErrInvalid }

// Parse reads a JSON or YAML document and checks its header, shape and limits. Unknown fields
// are errors, so a typo never silently drops a setting.
func Parse(raw []byte) (*Document, error) {
	if len(raw) > MaxBytes {
		return nil, &Error{[]string{fmt.Sprintf("the document is larger than %d MiB", MaxBytes>>20)}}
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, &Error{[]string{"the document is empty"}}
	}
	if raw[0] != '{' {
		var node yaml.Node
		if err := yaml.Unmarshal(raw, &node); err != nil {
			return nil, &Error{[]string{"the document is neither JSON nor YAML"}}
		}
		nodes := 0
		if err := CheckYAMLNode(&node, 0, &nodes); err != nil {
			return nil, &Error{[]string{err.Error()}}
		}
		var v any
		if err := node.Decode(&v); err != nil {
			return nil, &Error{[]string{"the document is neither JSON nor YAML"}}
		}
		norm, err := normalizeYAML(v, 0)
		if err != nil {
			return nil, &Error{[]string{err.Error()}}
		}
		j, err := json.Marshal(norm)
		if err != nil {
			return nil, &Error{[]string{"the YAML document cannot be represented as JSON"}}
		}
		raw = j
	}
	var d Document
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return nil, &Error{[]string{"malformed document: " + jsonMessage(err)}}
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, &Error{[]string{"unexpected data after the document"}}
	}
	if err := d.Validate(); err != nil {
		return nil, err
	}
	return &d, nil
}

func jsonMessage(err error) string {
	var se *json.SyntaxError
	var te *json.UnmarshalTypeError
	switch {
	case errors.As(err, &se):
		return fmt.Sprintf("syntax error at byte %d", se.Offset)
	case errors.As(err, &te):
		return fmt.Sprintf("%s must be %s", te.Field, te.Type)
	}
	if m := err.Error(); strings.HasPrefix(m, "json: unknown field ") {
		return "unknown field " + strings.TrimPrefix(m, "json: unknown field ")
	}
	return "invalid structure"
}

const (
	maxYAMLDepth = 64
	maxYAMLNodes = 50000
)

// CheckYAMLNode rejects deeply nested YAML, excessive node counts, and alias bombs before decoding.
func CheckYAMLNode(n *yaml.Node, depth int, count *int) error {
	if n == nil {
		return nil
	}
	if depth > maxYAMLDepth {
		return fmt.Errorf("YAML document exceeds maximum nesting depth (%d)", maxYAMLDepth)
	}
	*count++
	if *count > maxYAMLNodes {
		return fmt.Errorf("YAML document exceeds maximum node count (%d)", maxYAMLNodes)
	}
	if n.Kind == yaml.AliasNode {
		return fmt.Errorf("YAML aliases are not allowed in import documents")
	}
	for _, c := range n.Content {
		if err := CheckYAMLNode(c, depth+1, count); err != nil {
			return err
		}
	}
	return nil
}

// normalizeYAML turns yaml.v3's map[string]any trees into JSON-encodable values.
func normalizeYAML(v any, depth int) (any, error) {
	if depth > maxYAMLDepth {
		return nil, fmt.Errorf("YAML document exceeds maximum nesting depth (%d)", maxYAMLDepth)
	}
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			nx, err := normalizeYAML(x, depth+1)
			if err != nil {
				return nil, err
			}
			t[k] = nx
		}
		return t, nil
	case map[any]any:
		m := make(map[string]any, len(t))
		for k, x := range t {
			nx, err := normalizeYAML(x, depth+1)
			if err != nil {
				return nil, err
			}
			m[fmt.Sprint(k)] = nx
		}
		return m, nil
	case []any:
		for i := range t {
			nx, err := normalizeYAML(t[i], depth+1)
			if err != nil {
				return nil, err
			}
			t[i] = nx
		}
	}
	return v, nil
}

// Validate checks the header, references between sections and limits. Settings of each
// service are validated by the importer exactly like the service API does.
func (d *Document) Validate() error {
	var probs []string
	add := func(format string, a ...any) {
		if len(probs) < 50 {
			probs = append(probs, fmt.Sprintf(format, a...))
		}
	}
	if d.APIVersion != APIVersion {
		add("apiVersion must be %s", APIVersion)
	}
	if d.Kind != Kind {
		add("kind must be %s", Kind)
	}
	if len(d.Projects) == 0 || len(d.Projects) > MaxProjects {
		add("projects must hold 1 to %d projects", MaxProjects)
	}
	vars, encrypted, domains := 0, 0, 0
	projects := map[string]bool{}
	for pi, p := range d.Projects {
		pf := fmt.Sprintf("projects[%d]", pi)
		if !ValidSlug(p.Slug) {
			add("%s.slug must be a slug (lowercase letters, digits and dashes)", pf)
		} else if projects[p.Slug] {
			add("%s.slug %s appears twice", pf, p.Slug)
		}
		projects[p.Slug] = true
		if strings.TrimSpace(p.Name) == "" || len(p.Name) > 256 {
			add("%s.name is required", pf)
		}
		if len(p.Services) > MaxServices {
			add("%s.services holds more than %d services", pf, MaxServices)
		}
		services := map[string]bool{}
		for si, s := range p.Services {
			sf := fmt.Sprintf("%s.services[%d]", pf, si)
			if !ValidSlug(s.Slug) {
				add("%s.slug must be a slug", sf)
			} else if services[s.Slug] {
				add("%s.slug %s appears twice", sf, s.Slug)
			}
			services[s.Slug] = true
			if strings.TrimSpace(s.Name) == "" || len(s.Name) > 256 {
				add("%s.name is required", sf)
			}
			if len(s.ExtraPorts) > 4 {
				add("%s.extra_ports holds more than 4 ports", sf)
			}
			seenExtra := map[int]bool{}
			if s.Port > 0 {
				seenExtra[s.Port] = true
			}
			for epi, ep := range s.ExtraPorts {
				if ep < 1 || ep > 65535 {
					add("%s.extra_ports[%d] must be 1 to 65535", sf, epi)
				} else if seenExtra[ep] {
					add("%s.extra_ports[%d] port %d is duplicated or matches port", sf, epi, ep)
				} else {
					seenExtra[ep] = true
				}
			}
			if s.OTel != nil {
				if _, err := core.NormalizeServiceOTel(s.OTel); err != nil {
					add("%s.otel: %s", sf, err.Error())
				}
			}
			if s.ScaleToZero != nil {
				if _, err := core.NormalizeScaleToZero(s.ScaleToZero); err != nil {
					add("%s.scale_to_zero: %s", sf, err.Error())
				}
			}
		}
		envs := map[string]bool{}
		for ei, e := range p.Environments {
			ef := fmt.Sprintf("%s.environments[%d]", pf, ei)
			if envs[e.Name] {
				add("%s.name %s appears twice", ef, e.Name)
			}
			envs[e.Name] = true
			domains += len(e.Domains)
			if len(e.Domains) > MaxDomains {
				add("%s.domains holds more than %d domains", ef, MaxDomains)
			}
			seen := map[[2]string]bool{}
			for vi, v := range e.Variables {
				vf := fmt.Sprintf("%s.variables[%d]", ef, vi)
				vars++
				switch {
				case !ValidVarKey(v.Key):
					add("%s.key: %s and must not start with BERTH_", vf, core.VarKeyErrMessage)
				case v.Value != nil:
					add("%s.value must be null: plaintext values are never accepted, export with an encryption passphrase instead", vf)
				case v.Service != "" && !services[v.Service]:
					add("%s.service %s is not a service of the project", vf, v.Service)
				case seen[[2]string{v.Service, v.Key}]:
					add("%s.key %s appears twice", vf, v.Key)
				}
				seen[[2]string{v.Service, v.Key}] = true
				if v.Encrypted {
					encrypted++
				}
			}
			perService := map[string][]core.ServiceFile{}
			for ci, cf := range e.ConfigFiles {
				cff := fmt.Sprintf("%s.config_files[%d]", ef, ci)
				if err := core.ValidateServiceFile(cf.Path, cf.Mode, cf.UID, cf.GID, cf.Size); err != nil {
					add("%s: %s", cff, err.Error())
					continue
				}
				if !services[cf.Service] {
					add("%s.service %s is not a service of the project", cff, cf.Service)
					continue
				}
				perService[cf.Service] = append(perService[cf.Service], core.ServiceFile{Path: cf.Path, Size: cf.Size})
			}
			for _, slug := range slices.Sorted(maps.Keys(perService)) {
				if err := core.ValidateServiceFileSet(perService[slug]); err != nil {
					add("%s.config_files of %s: %s", ef, slug, err.Error())
				}
			}
			hosts := map[string]bool{}
			for di, dm := range e.Domains {
				df := fmt.Sprintf("%s.domains[%d]", ef, di)
				h := strings.ToLower(dm.Hostname)
				if h == "" || hosts[h] {
					add("%s.hostname is missing or appears twice", df)
				}
				hosts[h] = true
				if !services[dm.Service] {
					add("%s.service %s is not a service of the project", df, dm.Service)
				}
			}
		}
	}
	if domains > MaxAllDomains {
		add("the document holds more than %d domains", MaxAllDomains)
	}
	if vars > MaxVariables {
		add("the document holds more than %d variables", MaxVariables)
	}
	if encrypted > 0 && d.Secrets == nil {
		add("variables are marked encrypted but the document has no secrets block")
	}
	if len(probs) > 0 {
		return &Error{probs}
	}
	return nil
}

// Digest is the SHA-256 of the document's settings: everything but metadata and the secrets
// envelope, in a canonical encoding (sorted keys). The envelope seals it with the values, so
// values are only ever attached to the settings they were exported with.
// An encoding failure is an error, never an empty digest that could match another one.
func (d *Document) Digest() (string, error) {
	c := *d
	c.Metadata, c.Secrets = Metadata{}, nil
	j, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("digest: %w", err)
	}
	var v any
	if err := json.Unmarshal(j, &v); err != nil {
		return "", fmt.Errorf("digest: %w", err)
	}
	canon, err := json.Marshal(v) // maps marshal with sorted keys
	if err != nil {
		return "", fmt.Errorf("digest: %w", err)
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

// Marshal encodes d as indented JSON or as YAML.
func Marshal(d *Document, format string) ([]byte, error) {
	if format == "yaml" {
		// Round trip through JSON so the YAML has the JSON field names and base64 bytes.
		j, err := json.Marshal(d)
		if err != nil {
			return nil, err
		}
		var v any
		if err := json.Unmarshal(j, &v); err != nil {
			return nil, err
		}
		var b bytes.Buffer
		enc := yaml.NewEncoder(&b)
		enc.SetIndent(2)
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
		return b.Bytes(), enc.Close()
	}
	return json.MarshalIndent(d, "", "  ")
}
