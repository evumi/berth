// Package compose turns a Docker Compose file into Berth services. It parses with compose-go
// (never the docker compose CLI) and maps what Berth can run safely:
//
//   - image, or build when the caller also names a git repository (build-only services are
//     rejected otherwise); image wins when both are present
//   - the first container port of ports (else expose) becomes Service.Port; host ports are
//     never published and are reported; services with ports are public; further TCP ports and
//     expose entries become internal extra ports (UDP/SCTP are reported and dropped)
//   - x-berth-kind, x-berth-otel and x-berth-public-ports (public TCP/UDP ports, allocated by
//     the caller's Importer hooks); any other x-berth-* key is reported
//   - environment values become encrypted variables of the service in production
//   - command and entrypoint (an argv; the string form is split as compose-go parses it)
//   - configs with inline content: become config files written into the container before it
//     starts (file:, external: and environment: sources are refused)
//   - user (uid[:gid] or names; the container runs as it instead of the image's USER)
//   - healthcheck: a curl/wget URL on localhost becomes the HTTP path, anything else TCP
//   - depends_on orders creation only; Berth deploys services independently
//   - named volumes only (bind mounts and host paths are rejected per service); services with
//     volumes are stateful (recreate, one replica) until the user turns on volume_overlap
//   - deploy.replicas / scale and deploy.resources.limits
//
// Every other key is listed as a warning; nothing is dropped silently. Files referenced by the
// compose file (env_file, include, extends.file, secrets, configs) are never read.
package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/types"
	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/core"
)

// MaxFileSize bounds the compose document.
const MaxFileSize = 256 << 10

// MaxServices bounds one import.
const MaxServices = 50

// Warning is one thing the import could not honour. Service is empty for top-level keys.
type Warning struct {
	Service string `json:"service,omitempty"`
	Key     string `json:"key"`
	Message string `json:"message"`
}

// Planned is one service the import would create.
type Planned struct {
	Service core.Service `json:"service"`
	// Variables lists the keys stored for the service (values are never returned).
	Variables []string `json:"variables"`
	DependsOn []string `json:"depends_on,omitempty"`
	// Files lists the config files stored for the service (metadata and a digest, never content).
	Files []PlannedFile `json:"files,omitempty"`
	// ComposeName is the service's name in the file.
	ComposeName string `json:"compose_name"`
	// PublicPorts are the public TCP/UDP ports from x-berth-public-ports; Apply creates them
	// with host ports allocated like the public-ports API does.
	PublicPorts []PublicPortSpec `json:"public_ports,omitempty"`

	values map[string]string
	// allocated is filled by Apply.
	allocated []core.ServicePublicPort
}

// Values returns the variable values to store (callers encrypt them immediately).
func (p *Planned) Values() map[string]string { return p.values }

// SetVariable stores key=value for the service unless the service already has the key.
func (p *Planned) SetVariable(key, value string) {
	if _, ok := p.values[key]; ok {
		return
	}
	if p.values == nil {
		p.values = map[string]string{}
	}
	p.values[key] = value
	p.Variables = sortedKeys(p.values)
}

// Plan is the result of Parse: services in creation order (dependencies first) and warnings.
type Plan struct {
	Services []*Planned `json:"services"`
	Warnings []Warning  `json:"warnings"`
}

// Problem is a reason a service (or the file) cannot be imported.
type Problem struct {
	Service string `json:"service,omitempty"`
	Message string `json:"message"`
}

// Error lists every problem found; the import is all or nothing.
type Error struct{ Problems []Problem }

func (e *Error) Error() string {
	parts := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		if p.Service != "" {
			parts[i] = p.Service + ": " + p.Message
		} else {
			parts[i] = p.Message
		}
	}
	return strings.Join(parts, "; ")
}

func (e *Error) Unwrap() error { return core.ErrInvalid }

// Options tune Parse.
type Options struct {
	// RepoURL and Branch turn build-only services into git services.
	RepoURL string
	Branch  string
	// Env is the interpolation environment (${VAR}). Nothing is read from the process
	// environment. Missing variables become empty strings and a warning.
	Env map[string]string
}

var (
	// Lowercase names are accepted because some images need them (Ghost reads database__client).
	varKeyRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)
	volumeNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)
	healthURLRe  = regexp.MustCompile(`https?://(?:localhost|127\.0\.0\.1|0\.0\.0\.0|\[::1\])(?::([0-9]{1,5}))?(/[^\s'"|;&>)]*)?`)
)

// Slugify lowercases, maps every run of non [a-z0-9] to '-', trims and caps at 32 chars. It
// matches the API's service slugs.
func Slugify(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	s := b.String()
	if len(s) > 32 {
		s = s[:32]
	}
	return strings.Trim(s, "-")
}

// Parse reads a compose document and returns the plan. A *Error lists every service that
// cannot be imported.
func Parse(ctx context.Context, doc []byte, opt Options) (*Plan, error) {
	if len(doc) == 0 {
		return nil, &Error{[]Problem{{Message: "compose_yaml is empty"}}}
	}
	if len(doc) > MaxFileSize {
		return nil, &Error{[]Problem{{Message: fmt.Sprintf("the compose file is larger than %d KiB", MaxFileSize>>10)}}}
	}
	plan := &Plan{Warnings: []Warning{}}
	raw, err := rawModel(doc)
	if err != nil {
		return nil, err
	}
	plan.Warnings = append(plan.Warnings, scanKeys(raw)...)

	missing := map[string]bool{}
	env := types.Mapping{}
	maps.Copy(env, opt.Env)
	details := types.ConfigDetails{
		WorkingDir:  "/berth-compose-import", // never read: no paths are resolved
		ConfigFiles: []types.ConfigFile{{Filename: "compose.yaml", Content: doc}},
		Environment: env,
	}
	project, err := loader.LoadWithContext(ctx, details, func(o *loader.Options) {
		o.SetProjectName("import", true)
		o.SkipInclude = true
		o.SkipExtends = true
		o.SkipResolveEnvironment = true
		o.SkipResolveLabels = true
		o.ResolvePaths = false
		o.SkipConsistencyCheck = false
		o.Profiles = []string{"*"}
		o.ResourceLoaders = nil
		lookup := o.Interpolate.LookupValue
		o.Interpolate.LookupValue = func(k string) (string, bool) {
			v, ok := lookup(k)
			if !ok {
				missing[k] = true
			}
			return v, ok
		}
	})
	if err != nil {
		return nil, &Error{[]Problem{{Message: "the compose file is not valid: " + loaderMessage(err)}}}
	}
	for _, k := range sortedKeys(missing) {
		plan.Warnings = append(plan.Warnings, Warning{Key: "${" + k + "}", Message: "variable " + k + " is not set; it was replaced by an empty string"})
	}
	if len(project.Services) == 0 {
		return nil, &Error{[]Problem{{Message: "the compose file defines no services"}}}
	}
	if len(project.Services) > MaxServices {
		return nil, &Error{[]Problem{{Message: fmt.Sprintf("at most %d services can be imported at once", MaxServices)}}}
	}

	var problems []Problem
	slugs := map[string]string{}
	byName := map[string]*Planned{}
	for _, name := range sortedKeys(project.Services) {
		sc := project.Services[name]
		p, warns, probs := mapService(name, sc, project, opt)
		plan.Warnings = append(plan.Warnings, warns...)
		problems = append(problems, probs...)
		if p == nil {
			continue
		}
		if other, dup := slugs[p.Service.Slug]; dup {
			problems = append(problems, Problem{Service: name, Message: fmt.Sprintf("its name gives the same service name (%s) as %s", p.Service.Slug, other)})
			continue
		}
		slugs[p.Service.Slug] = name
		byName[name] = p
	}
	if len(problems) > 0 {
		return nil, &Error{problems}
	}
	order, err := topo(byName)
	if err != nil {
		return nil, err
	}
	plan.Services = order
	plan.Warnings = append(plan.Warnings, sharedVolumeWarnings(project)...)
	return plan, nil
}

// sharedVolumeWarnings flags a named volume used by several services: Berth creates one volume
// per service and may place them on different nodes, so nothing is shared. Anonymous volumes
// have no name to share.
func sharedVolumeWarnings(project *types.Project) []Warning {
	users := map[string][]string{}
	for _, name := range sortedKeys(project.Services) {
		seen := map[string]bool{}
		for _, v := range project.Services[name].Volumes {
			n := strings.ToLower(v.Source)
			if v.Type != types.VolumeTypeVolume || n == "" || seen[n] {
				continue
			}
			seen[n] = true
			users[n] = append(users[n], name)
		}
	}
	var out []Warning
	for _, n := range sortedKeys(users) {
		if len(users[n]) < 2 {
			continue
		}
		out = append(out, Warning{Service: users[n][0], Key: "volumes", Message: fmt.Sprintf("volume %s is used by %s; each service gets its own volume (possibly on a different node), so its data is not shared", n, strings.Join(users[n], ", "))})
	}
	return out
}

func loaderMessage(err error) string {
	// compose-go messages name keys and services, not values, except for type errors that
	// can quote a scalar; keep the first line, capped.
	msg := err.Error()
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return msg
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// topo orders services so dependencies come first; ties by name.
func topo(byName map[string]*Planned) ([]*Planned, error) {
	var out []*Planned
	state := map[string]int{} // 1 visiting, 2 done
	var visit func(n string, path []string) error
	visit = func(n string, path []string) error {
		switch state[n] {
		case 1:
			return &Error{[]Problem{{Message: "depends_on has a cycle: " + strings.Join(append(path, n), " -> ")}}}
		case 2:
			return nil
		}
		state[n] = 1
		p := byName[n]
		for _, d := range p.DependsOn {
			if _, ok := byName[d]; !ok {
				continue
			}
			if err := visit(d, append(path, n)); err != nil {
				return err
			}
		}
		state[n] = 2
		out = append(out, p)
		return nil
	}
	for _, n := range sortedKeys(byName) {
		if err := visit(n, nil); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func secs(d *types.Duration) int {
	if d == nil {
		return 0
	}
	return int(math.Ceil(time.Duration(*d).Seconds()))
}

func mapService(name string, sc types.ServiceConfig, project *types.Project, opt Options) (*Planned, []Warning, []Problem) {
	var warns []Warning
	var probs []Problem
	warn := func(key, msg string) { warns = append(warns, Warning{Service: name, Key: key, Message: msg}) }
	fail := func(msg string) { probs = append(probs, Problem{Service: name, Message: msg}) }

	svc := core.Service{Name: name, Slug: Slugify(name)}
	if svc.Slug == "" {
		fail("the service name must contain letters or digits")
		return nil, warns, probs
	}
	if svc.Slug != name {
		warn("name", fmt.Sprintf("the service is reachable as %q on the environment network, not %q; update references to it", svc.Slug, name))
	}

	switch {
	case sc.Image != "":
		svc.Source = core.Source{Type: core.SourceImage, Image: sc.Image, ComposeService: name}
		if sc.Build != nil {
			warn("build", "both image and build are set; the image is deployed and build is ignored")
		}
	case sc.Build != nil:
		if opt.RepoURL == "" {
			fail("it only has build (no image); give repo_url so it can be built from git, or set an image")
			return nil, warns, probs
		}
		src := core.Source{Type: core.SourceGit, RepoURL: opt.RepoURL, Branch: opt.Branch, ComposeService: name}
		ctxDir := strings.TrimPrefix(strings.TrimSpace(sc.Build.Context), "./")
		switch {
		case ctxDir == "" || ctxDir == ".":
		case strings.Contains(ctxDir, "://") || strings.HasPrefix(ctxDir, "git@"):
			fail("build.context must be a directory of repo_url, not a remote URL")
			return nil, warns, probs
		default:
			src.Subdir = strings.TrimSuffix(ctxDir, "/")
		}
		src.DockerfilePath = strings.TrimPrefix(sc.Build.Dockerfile, "./")
		if src.DockerfilePath == "Dockerfile" {
			src.DockerfilePath = ""
		}
		if sc.Build.DockerfileInline != "" {
			fail("build.dockerfile_inline is not supported; commit the Dockerfile to the repository")
			return nil, warns, probs
		}
		if len(sc.Build.Args) > 0 {
			warn("build.args", "build args are not passed; set them as variables marked build_time (they are mounted as build secrets)")
		}
		svc.Source = src
	default:
		fail("it has neither image nor build")
		return nil, warns, probs
	}

	var pubPorts []PublicPortSpec
	// Ports. The first TCP container port is the service port (public through the ingress);
	// further ones, and every expose entry, become extra ports: internal, forwarded across
	// nodes by the service-name VIP, TCP only.
	const maxExtraPorts = 4
	seenExtra := map[int]bool{}
	var extra []int
	overflow := false
	addExtra := func(n int) {
		if n == svc.Port || seenExtra[n] {
			return
		}
		seenExtra[n] = true
		if len(extra) >= maxExtraPorts {
			overflow = true
			return
		}
		extra = append(extra, n)
	}
	for _, p := range sc.Ports {
		if p.Published != "" || p.HostIP != "" {
			warn("ports", fmt.Sprintf("host port %s is ignored: Berth never publishes host ports; traffic reaches the container port %d through the ingress", hostPort(p), p.Target))
		}
		if proto := strings.ToLower(p.Protocol); proto != "" && proto != "tcp" {
			warn("ports", fmt.Sprintf("%s port %d is not supported and was dropped: only TCP is routed between services and through the ingress; for a public UDP port declare it in x-berth-public-ports", strings.ToUpper(proto), p.Target))
			continue
		}
		if svc.Port == 0 {
			svc.Port = int(p.Target)
			svc.Public = true
		} else if int(p.Target) != svc.Port {
			addExtra(int(p.Target))
			warn("ports", fmt.Sprintf("only the first container port (%d) is routed through the ingress; port %d became an internal extra port, reachable by the other services of the environment like an expose entry", svc.Port, p.Target))
		}
	}
	for _, raw := range sc.Expose {
		portStr, proto, hasProto := strings.Cut(strings.TrimSpace(raw), "/")
		if hasProto {
			if proto = strings.ToLower(strings.TrimSpace(proto)); proto != "" && proto != "tcp" {
				warn("expose", fmt.Sprintf("%s port %s is not supported and was dropped: ports between services are forwarded over TCP only; for a public UDP port declare it in x-berth-public-ports", strings.ToUpper(proto), strings.TrimSpace(raw)))
				continue
			}
		}
		n, err := strconv.Atoi(strings.TrimSpace(portStr))
		if err != nil || n < 1 || n > 65535 {
			continue
		}
		if svc.Port == 0 {
			svc.Port = n
			continue
		}
		addExtra(n)
	}
	if overflow {
		warn("expose", fmt.Sprintf("at most %d additional internal ports are published; extra ports beyond the first %d were ignored", maxExtraPorts, maxExtraPorts))
	}
	if len(extra) > 0 {
		sort.Ints(extra)
		svc.ExtraPorts = extra
	}

	// Environment: every value is stored as an encrypted variable.
	values := map[string]string{}
	for _, k := range sortedKeys(sc.Environment) {
		v := sc.Environment[k]
		switch {
		case strings.HasPrefix(strings.ToUpper(k), "BERTH_"):
			warn("environment", "variable "+k+" is ignored: the BERTH_ prefix is reserved")
		case !varKeyRe.MatchString(k):
			warn("environment", "variable "+strconv.Quote(k)+" is ignored: names must match ^[A-Za-z_][A-Za-z0-9_.-]*$")
		case v == nil:
			warn("environment", "variable "+k+" has no value in the file; set it in the service's variables")
		case len(*v) > 64<<10:
			fail("variable " + k + " is longer than 64 KiB")
		default:
			if k == "PORT" && svc.Port > 0 && *v != strconv.Itoa(svc.Port) {
				warn("environment", "PORT is kept as written in the file (Berth sets it only when the file does not); traffic still goes to the container port "+strconv.Itoa(svc.Port)+", so the app must listen there: make them match")
			}
			values[k] = *v
		}
	}
	if len(sc.EnvFiles) > 0 {
		warn("env_file", "env files are not read; set those variables in the service's variables")
	}

	// Command and entrypoint.
	if len(sc.Command) > 0 {
		svc.Command = append([]string(nil), sc.Command...)
	}
	switch {
	case len(sc.Entrypoint) > 0:
		svc.Entrypoint = append([]string(nil), sc.Entrypoint...)
	case sc.Entrypoint != nil:
		warn("entrypoint", "an empty entrypoint (to clear the image's) is not supported; the image's entrypoint runs")
	}

	// User: uid[:gid] or names the image defines; empty keeps the image's USER.
	if sc.User != "" {
		if !core.ValidRunUser(sc.User) {
			fail("user " + strconv.Quote(sc.User) + " must be uid[:gid] or user[:group] (letters, digits, '_', '.', '-')")
		}
		svc.User = sc.User
	}

	// Health check.
	mapHealth(&svc, sc.HealthCheck, warn)

	// Volumes: named only.
	anon := 0
	for _, v := range sc.Volumes {
		switch v.Type {
		case types.VolumeTypeVolume:
			src := v.Source
			if src == "" {
				anon++
				src = fmt.Sprintf("anon-%d", anon)
				warn("volumes", fmt.Sprintf("the anonymous volume at %s became the named volume %s", v.Target, src))
			} else if tv, ok := project.Volumes[src]; ok {
				if tv.External {
					warn("volumes", "external volume "+src+" is not shared; the service gets its own volume of that name")
				}
				if tv.Driver != "" && tv.Driver != "local" || len(tv.DriverOpts) > 0 {
					warn("volumes", "the driver settings of volume "+src+" are ignored; Berth uses local named volumes")
				}
			}
			n := strings.ToLower(src)
			if !volumeNameRe.MatchString(n) {
				fail("volume name " + strconv.Quote(src) + " is invalid (lowercase letters, digits, '.', '_', '-')")
				continue
			}
			if v.ReadOnly {
				warn("volumes", "volume "+n+" is mounted read-write (read_only is not supported)")
			}
			if err := core.ValidMountPath(v.Target); err != nil {
				fail(fmt.Sprintf("volume %s at %s: %v", n, strconv.Quote(v.Target), err))
				continue
			}
			svc.Volumes = append(svc.Volumes, core.Volume{Name: n, MountPath: v.Target})
		case types.VolumeTypeBind:
			fail(fmt.Sprintf("bind mount of a host path to %s is not allowed; use a named volume", v.Target))
		case types.VolumeTypeTmpfs:
			warn("volumes", "tmpfs at "+v.Target+" is not supported and was ignored")
		default:
			fail(fmt.Sprintf("volume type %s at %s is not allowed; use a named volume", v.Type, v.Target))
		}
	}

	// Replicas and resources.
	if sc.Scale != nil || (sc.Deploy != nil && sc.Deploy.Replicas != nil) {
		svc.Replicas = sc.GetScale()
	}
	if sc.Deploy != nil {
		if l := sc.Deploy.Resources.Limits; l != nil {
			if l.NanoCPUs > 0 {
				svc.Resources.CPUMilli = int(math.Ceil(float64(l.NanoCPUs) * 1000))
			}
			if l.MemoryBytes > 0 {
				svc.Resources.MemoryMB = int(math.Ceil(float64(l.MemoryBytes) / (1 << 20)))
			}
		}
		if sc.Deploy.Resources.Reservations != nil {
			warn("deploy.resources.reservations", "reservations are ignored; only limits apply")
		}
	}
	if sc.CPUS > 0 && svc.Resources.CPUMilli == 0 {
		svc.Resources.CPUMilli = int(math.Ceil(float64(sc.CPUS) * 1000))
	}
	if sc.MemLimit > 0 && svc.Resources.MemoryMB == 0 {
		svc.Resources.MemoryMB = int(math.Ceil(float64(sc.MemLimit) / (1 << 20)))
	}
	if g := secs(sc.StopGracePeriod); g > 0 {
		svc.StopGrace = g
	}
	if len(svc.Volumes) > 0 {
		svc.Stateful = true
		if svc.Replicas > 1 {
			warn("deploy.replicas", fmt.Sprintf("the service has volumes, so it runs as one stateful replica instead of %d; if two copies may share its volumes, turn on volume_overlap in its settings to run more", svc.Replicas))
		}
		svc.Replicas = 1
	}

	var deps []string
	for _, d := range sortedKeys(sc.DependsOn) {
		deps = append(deps, d)
		if c := sc.DependsOn[d].Condition; c == types.ServiceConditionHealthy || c == types.ServiceConditionCompletedSuccessfully {
			warn("depends_on", fmt.Sprintf("condition %s on %s only orders creation; Berth deploys services independently", c, d))
		}
	}
	if rawOTel, ok := sc.Extensions["x-berth-otel"]; ok && rawOTel != nil {
		otelCfg, err := parseComposeOTel(rawOTel)
		if err != nil {
			fail("x-berth-otel: " + err.Error())
		} else {
			svc.OTel = otelCfg
		}
	}
	if raw, ok := sc.Extensions["x-berth-kind"]; ok && raw != nil {
		switch kind, _ := raw.(string); kind {
		case "grpc":
			svc.Kind = core.ServiceGRPC
			if svc.Health.Path != "" {
				// grpc services are checked with grpc.health.v1, never a path.
				warn("healthcheck", "x-berth-kind: grpc services are checked with grpc.health.v1; the HTTP health path is dropped")
				svc.Health.Path = ""
			}
		case "http":
			svc.Kind = core.ServiceHTTP
		default:
			fail("x-berth-kind must be grpc or http")
		}
	}
	if raw, ok := sc.Extensions["x-berth-public-ports"]; ok && raw != nil {
		specs, err := parsePublicPorts(raw)
		if err != nil {
			fail("x-berth-public-ports: " + err.Error())
		} else {
			pubPorts = specs
		}
	}
	for _, k := range sortedKeys(sc.Extensions) {
		if strings.HasPrefix(k, "x-berth-") && !knownServiceExtensions[k] {
			warn(k, fmt.Sprintf("%s is not a known Berth extension and was ignored; known extensions: %s", k, strings.Join(sortedKeys(knownServiceExtensions), ", ")))
		}
	}
	if len(pubPorts) > 0 {
		switch {
		case svc.Kind == core.ServiceGRPC:
			fail("x-berth-public-ports cannot be combined with x-berth-kind: grpc (gRPC is routed through the ingress)")
		case svc.Replicas > 1:
			fail("x-berth-public-ports publishes direct host ports, which need a single replica: remove deploy.replicas")
		}
		for _, pp := range pubPorts {
			if pp.Protocol == core.PublicPortTCP && pp.ContainerPort != svc.Port && seenExtra[pp.ContainerPort] {
				fail(fmt.Sprintf("x-berth-public-ports: container port %d is also an internal port (expose or a second ports entry); a public port cannot also be an internal extra port: remove it from expose/ports and keep it in x-berth-public-ports", pp.ContainerPort))
			}
		}
	}
	files := mapConfigs(sc, project, &svc, fail)
	svc.Defaults()
	p := &Planned{Service: svc, DependsOn: deps, ComposeName: name, values: values, Files: files, PublicPorts: pubPorts}
	p.Variables = sortedKeys(values)
	if p.Variables == nil {
		p.Variables = []string{}
	}
	return p, warns, probs
}

func hostPort(p types.ServicePortConfig) string {
	if p.HostIP != "" {
		return p.HostIP + ":" + p.Published
	}
	return p.Published
}

// mapHealth turns a compose health check into Berth's: an HTTP path when the test fetches a
// localhost URL with curl or wget on the service port, else TCP.
func mapHealth(svc *core.Service, hc *types.HealthCheckConfig, warn func(key, msg string)) {
	if hc == nil {
		return
	}
	if hc.Disable || (len(hc.Test) > 0 && hc.Test[0] == "NONE") {
		warn("healthcheck", "the health check is disabled in the file; Berth still checks that the port accepts connections")
		return
	}
	if iv := secs(hc.Interval); iv > 0 {
		svc.Health.IntervalSeconds = min(iv, 300)
	}
	if to := secs(hc.Timeout); to > 0 {
		svc.Health.TimeoutSeconds = min(to, 300)
	}
	if sp := secs(hc.StartPeriod); sp > 0 {
		svc.Health.StartTimeoutSecs = min(max(120, sp+60), 3600)
	}
	if len(hc.Test) < 2 {
		return
	}
	var cmd string
	switch hc.Test[0] {
	case "CMD-SHELL":
		cmd = strings.Join(hc.Test[1:], " ")
	case "CMD":
		cmd = strings.Join(hc.Test[1:], " ")
	default:
		cmd = strings.Join(hc.Test, " ")
	}
	tool := strings.Fields(cmd)
	isFetch := len(tool) > 0 && (strings.HasSuffix(tool[0], "curl") || strings.HasSuffix(tool[0], "wget"))
	m := healthURLRe.FindStringSubmatch(cmd)
	if !isFetch || m == nil {
		warn("healthcheck", "the health check command cannot run from outside the container; Berth checks that the port accepts connections (TCP) instead")
		return
	}
	if svc.Port == 0 {
		warn("healthcheck", "the service exposes no port, so the HTTP health check cannot be used")
		return
	}
	port := 80
	if strings.HasPrefix(m[0], "https") {
		port = 443
	}
	if m[1] != "" {
		port, _ = strconv.Atoi(m[1])
	}
	if port != svc.Port {
		warn("healthcheck", fmt.Sprintf("the health check uses port %d but the service port is %d; Berth uses a TCP check instead", port, svc.Port))
		return
	}
	path := m[2]
	if path == "" {
		path = "/"
	}
	if u, err := url.Parse(path); err == nil && u.Path != "" {
		path = u.RequestURI()
	}
	svc.Health.Path = path
}

// ---- raw key scan ----

func rawModel(doc []byte) (map[string]any, error) {
	var raw map[string]any
	if err := yaml.Unmarshal(doc, &raw); err != nil {
		return nil, &Error{[]Problem{{Message: "the compose file is not valid YAML"}}}
	}
	if raw == nil {
		return nil, &Error{[]Problem{{Message: "the compose file is empty"}}}
	}
	return raw, nil
}

// Supported keys are mapped by mapService; ignoredOK keys carry no behaviour Berth needs.
var (
	supportedService = map[string]bool{
		"image": true, "build": true, "ports": true, "expose": true, "environment": true, "env_file": true,
		"command": true, "entrypoint": true, "configs": true, "healthcheck": true, "depends_on": true, "volumes": true,
		"deploy": true, "scale": true, "cpus": true, "mem_limit": true, "stop_grace_period": true, "user": true,
	}
	supportedDeploy = map[string]bool{"replicas": true, "resources": true}
	// Keys that weaken isolation get an explicit explanation.
	securityKeys = map[string]string{
		"privileged":          "privileged mode is never allowed",
		"cap_add":             "extra Linux capabilities are not granted",
		"cap_drop":            "capability settings are managed by Berth",
		"devices":             "host devices are not available to containers",
		"device_cgroup_rules": "host devices are not available to containers",
		"network_mode":        "services always join their environment's network",
		"networks":            "services always join their environment's network and reach each other by service name",
		"pid":                 "the host PID namespace is never shared",
		"ipc":                 "the host IPC namespace is never shared",
		"uts":                 "the host UTS namespace is never shared",
		"userns_mode":         "user namespace settings are managed by Berth",
		"extra_hosts":         "custom /etc/hosts entries are not supported",
		"dns":                 "custom DNS servers are not supported",
		"dns_search":          "custom DNS search domains are not supported",
		"dns_opt":             "custom DNS options are not supported",
		"secrets":             "secret files are not mounted; store secrets as variables",
		"security_opt":        "security options are managed by Berth",
		"sysctls":             "sysctls are not supported",
		"ulimits":             "ulimits are not supported",
		"cgroup_parent":       "cgroup settings are managed by Berth",
		"cgroup":              "cgroup settings are managed by Berth",
		"runtime":             "the container runtime is chosen by Berth (gVisor when available)",
		"gpus":                "GPUs are not supported",
		"volumes_from":        "volumes cannot be shared between services",
		"links":               "links are not needed: services reach each other by service name",
		"external_links":      "links to outside containers are not supported",
		"container_name":      "container names are assigned by Berth",
		"hostname":            "hostnames are assigned by Berth (the service name)",
		"restart":             "Berth manages restarts",
		"working_dir":         "the working directory comes from the image",
		"labels":              "container labels are assigned by Berth",
		"logging":             "logs are collected by Berth",
		"profiles":            "profiles are ignored; every service is imported",
		"extends":             "extends is not followed; inline the settings",
		"read_only":           "read-only root filesystems are not supported",
		"tmpfs":               "tmpfs mounts are not supported",
		"shm_size":            "shared memory size is not configurable",
		"stop_signal":         "containers are stopped with SIGTERM",
		"platform":            "the node's platform is used",
		"pull_policy":         "images are pulled on every deployment",
		"init":                "init is not configurable",
		"tty":                 "TTYs are not attached",
		"stdin_open":          "stdin is not attached",
		"oom_kill_disable":    "the OOM killer cannot be disabled",
		"storage_opt":         "storage options are not supported",
		"post_start":          "lifecycle hooks are not supported",
		"pre_stop":            "lifecycle hooks are not supported",
		"pre_start":           "lifecycle hooks are not supported",
		"develop":             "compose watch is not supported",
		"provider":            "service providers are not supported",
		"models":              "models are not supported",
	}
	topLevel = map[string]string{
		"networks": "custom networks are ignored; each environment has one network",
		"secrets":  "secret files are not read; store secrets as variables",
		"include":  "included files are not read; paste their services into this file",
		"models":   "models are not supported",
	}
)

// scanKeys reports every key Berth does not map, from the raw document (so a key compose-go
// silently accepts is still reported).
func scanKeys(raw map[string]any) []Warning {
	var out []Warning
	for _, k := range sortedKeys(raw) {
		switch {
		case k == "services" || k == "volumes" || k == "configs" || k == "name" || k == "version" || strings.HasPrefix(k, "x-"):
		case topLevel[k] != "":
			out = append(out, Warning{Key: k, Message: topLevel[k]})
		default:
			out = append(out, Warning{Key: k, Message: "top-level key " + k + " is not supported and was ignored"})
		}
	}
	services, _ := raw["services"].(map[string]any)
	for _, name := range sortedKeys(services) {
		def, _ := services[name].(map[string]any)
		for _, k := range sortedKeys(def) {
			switch {
			case strings.HasPrefix(k, "x-"):
			case supportedService[k]:
				if k == "deploy" {
					d, _ := def[k].(map[string]any)
					for _, dk := range sortedKeys(d) {
						if !supportedDeploy[dk] && !strings.HasPrefix(dk, "x-") {
							out = append(out, Warning{Service: name, Key: "deploy." + dk, Message: "deploy." + dk + " is not supported and was ignored"})
						}
					}
				}
			case securityKeys[k] != "":
				out = append(out, Warning{Service: name, Key: k, Message: k + " is ignored: " + securityKeys[k]})
			default:
				out = append(out, Warning{Service: name, Key: k, Message: k + " is not supported and was ignored"})
			}
		}
	}
	return out
}

// parseComposeOTel decodes a service's x-berth-otel extension into core.ServiceOTel.
// Unknown keys and moejs hook scripts are rejected (matching berth.json security rules).
func parseComposeOTel(raw any) (*core.ServiceOTel, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, errors.New("must be a valid mapping")
	}
	var o core.ServiceOTel
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&o); err != nil {
		return nil, err
	}
	if o.SamplingScript != "" || o.AlertScript != "" || o.ErrorGroupScript != "" {
		return nil, errors.New("hook scripts must be configured in Berth settings, not compose files")
	}
	return core.NormalizeServiceOTel(&o)
}

// IsError reports whether err is a compose import error (a user problem, not a failure).
func IsError(err error) bool {
	var e *Error
	return errors.As(err, &e)
}

// knownServiceExtensions are the x-berth-* service keys mapService reads.
var knownServiceExtensions = map[string]bool{"x-berth-otel": true, "x-berth-kind": true, "x-berth-public-ports": true}

// PublicPortSpec names one public port by its container port.
type PublicPortSpec struct {
	ContainerPort int                     `json:"container_port"`
	Protocol      core.PublicPortProtocol `json:"protocol"`
}

// parsePublicPorts decodes x-berth-public-ports: a list of "2222", 2222, "2222/tcp" or
// "53/udp" naming container ports.
func parsePublicPorts(raw any) ([]PublicPortSpec, error) {
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("must be a list such as [\"2222/tcp\", \"53/udp\"]")
	}
	if len(list) > core.MaxPublicPortsPerService {
		return nil, fmt.Errorf("at most %d public ports per service", core.MaxPublicPortsPerService)
	}
	seen := map[PublicPortSpec]bool{}
	var out []PublicPortSpec
	for _, it := range list {
		var str string
		switch v := it.(type) {
		case string:
			str = strings.TrimSpace(v)
		case int:
			str = strconv.Itoa(v)
		case int64:
			str = strconv.FormatInt(v, 10)
		case float64:
			str = strconv.FormatFloat(v, 'f', -1, 64)
		default:
			return nil, fmt.Errorf("entries must be strings such as \"2222/tcp\"")
		}
		portStr, proto, _ := strings.Cut(str, "/")
		n, err := strconv.Atoi(strings.TrimSpace(portStr))
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("%q is not a container port between 1 and 65535", str)
		}
		spec := PublicPortSpec{ContainerPort: n, Protocol: core.PublicPortTCP}
		switch strings.ToLower(strings.TrimSpace(proto)) {
		case "", "tcp":
		case "udp":
			spec.Protocol = core.PublicPortUDP
		default:
			return nil, fmt.Errorf("%q: the protocol must be tcp or udp", str)
		}
		if seen[spec] {
			return nil, fmt.Errorf("%s/%d is listed twice", spec.Protocol, n)
		}
		seen[spec] = true
		out = append(out, spec)
	}
	return out, nil
}

// AllocatedPublicPort is a public port Apply created.
type AllocatedPublicPort struct {
	Service       string                  `json:"service"`
	ContainerPort int                     `json:"container_port"`
	Protocol      core.PublicPortProtocol `json:"protocol"`
	HostPort      int                     `json:"host_port"`
	Mode          core.PublicPortMode     `json:"mode"`
}

// AllocatedPublicPorts lists the public ports Apply created, by service slug. The host port is
// final unless it is taken on the node the service is placed on at first deploy, in which case
// the next free one is used; read the public-ports API for the live value.
func (pl *Plan) AllocatedPublicPorts() []AllocatedPublicPort {
	var out []AllocatedPublicPort
	for _, p := range pl.Services {
		for _, a := range p.allocated {
			out = append(out, AllocatedPublicPort{Service: p.Service.Slug, ContainerPort: a.ContainerPort, Protocol: a.Protocol, HostPort: a.HostPort, Mode: a.Mode})
		}
	}
	return out
}
