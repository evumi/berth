package api

import (
	"errors"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/duckdb"
)

func itoa(n int) string { return strconv.Itoa(n) }

func isControl(r rune) bool { return unicode.IsControl(r) }

const (
	maxSlug       = 32
	maxExtraPorts = 4 // matches internal/agent/docker.MaxExtraPorts
)

var slugRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// slugify lowercases, maps every run of non [a-z0-9] to '-', trims, and caps at 32 chars.
func slugify(name string) string {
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
	return trimSlug(b.String(), maxSlug)
}

func trimSlug(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.Trim(s, "-")
}

var (
	branchRe     = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)
	volumeNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)
	shaRe        = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	labelRe      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// validImage is core.ValidImageRef.
func validImage(ref string) bool {
	return core.ValidImageRef(ref)
}

// validRepoURL accepts https URLs without credentials, query or fragment.
func validRepoURL(raw string) bool {
	if len(raw) > 2048 {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" &&
		u.Fragment == "" && !strings.ContainsAny(raw, " \t\r\n") && u.Opaque == ""
}

func validBranch(b string) bool {
	return branchRe.MatchString(b) && !strings.HasPrefix(b, "-") && !strings.Contains(b, "..") &&
		!strings.HasSuffix(b, "/") && !strings.HasSuffix(b, ".lock")
}

// validRelPath accepts a clean relative path inside the repo.
func validRelPath(p string) bool {
	if p == "" {
		return true
	}
	if len(p) > 512 || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "-") || strings.ContainsAny(p, "\\\x00") || strings.ContainsFunc(p, isControl) {
		return false
	}
	c := path.Clean(p)
	return c == p && c != "." && c != ".." && !strings.HasPrefix(c, "../")
}

func validMountPath(p string) bool { return core.ValidMountPath(p) == nil }

// validHostname checks a fully qualified lowercase DNS name with at least two labels.
func validHostname(h string) bool {
	if len(h) > 253 || h == "" {
		return false
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !labelRe.MatchString(l) {
			return false
		}
	}
	// The TLD must not be numeric so IPs are not accepted as hostnames.
	_, err := strconv.Atoi(labels[len(labels)-1])
	return err != nil
}

const varKeyErrMessage = core.VarKeyErrMessage + " and must not start with BERTH_"

// Lowercase keys are allowed: imported apps (e.g. Ghost's database__client) use them. The
// BERTH_ prefix is reserved in any case.
func validVarKey(k string) bool {
	return core.ValidVarKey(k) && !strings.HasPrefix(strings.ToUpper(k), "BERTH_")
}

// localImagePrefix is where Berth tags the images it builds without a registry (deploy's
// LocalImagePrefix); such an image is run straight from the node's Docker store.
const localImagePrefix = "berth/"

// reservedImage reports image names that point at images Berth built for some service: the
// local-build prefix and the panel registry (one credential for every org, so a typed
// <registry>/<other org>/... name would pull another org's image). Only the orchestrator
// produces those names.
func reservedImage(ref, registryAddr string) bool {
	low := strings.ToLower(ref)
	for _, p := range []string{localImagePrefix, "docker.io/" + localImagePrefix, "index.docker.io/" + localImagePrefix, "registry-1.docker.io/" + localImagePrefix} {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	if registryAddr == "" {
		return false
	}
	domain, _, ok := strings.Cut(low, "/")
	if !ok || !strings.ContainsAny(domain, ".:") && domain != "localhost" {
		return false // no registry part: Docker Hub
	}
	regHost := strings.ToLower(registryAddr)
	if h, _, err := net.SplitHostPort(regHost); err == nil {
		regHost = h
	}
	host := domain
	if h, _, err := net.SplitHostPort(domain); err == nil {
		host = h
	}
	return domain == strings.ToLower(registryAddr) || host == regHost
}

// normalize runs normalizeService plus the checks that need panel configuration.
// checkMembers applies databases.CheckMemberCount; cur is nil for a new service.
func checkMembers(cur, next *core.Service) error {
	if err := databases.CheckMemberCount(cur, next); err != nil {
		return invalid("replicas", strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error()))
	}
	return nil
}

func (s *server) normalize(svc *core.Service) error {
	if err := normalizeService(svc); err != nil {
		return err
	}
	if svc.Kind == core.ServiceKindStatic && svc.Static != nil && svc.Static.ExpiresAt != nil {
		now := s.now()
		if svc.StaticExpired(now) || svc.Static.ExpiresAt.After(now.Add(core.MaxStaticTTL)) {
			return invalid("static.expires_at", "expiry must be in the future and within 365 days")
		}
		utc := svc.Static.ExpiresAt.UTC()
		svc.Static.ExpiresAt = &utc
	}
	if svc.Source.Type == core.SourceImage || svc.Source.Type == core.SourceDatabase && svc.Source.DatabaseCustomImage {
		addr := ""
		if s.d.RegistryAddr != nil {
			addr = s.d.RegistryAddr()
		}
		if reservedImage(svc.Source.Image, addr) {
			return invalid("source.image", "images in the panel registry or under "+localImagePrefix+" are reserved for images Berth builds; deploy from git, or roll back to a previous deployment")
		}
	}
	return nil
}

// normalizeService sanitizes and validates a service in place (after Defaults). It keeps only
// the source fields for the source type.
func normalizeService(s *core.Service) error {
	var err error
	if s.Name, err = validName("name", s.Name, 64); err != nil {
		return err
	}
	if !slugRe.MatchString(s.Slug) {
		return invalid("name", "name must contain letters or digits (the service slug is derived from it)")
	}
	if s.VolumeOverlap && s.Source.Type == core.SourceDatabase {
		return invalid("volume_overlap", "a database's data directory must never be mounted by two copies at once, so volume_overlap is not allowed for database services")
	}
	src := s.Source
	if s.Kind == core.ServiceKindStatic && src.Type == "" {
		src.Type = core.SourceGit
		s.Source.Type = core.SourceGit
	}
	if s.IsUploadStatic() {
		src.Type = core.SourceStatic
	}
	switch src.Type {
	case core.SourceStatic:
		if s.Kind != core.ServiceKindStatic || src.RepoURL != "" || src.Image != "" {
			return invalid("source.type", "a direct upload requires a static site without a repository or image")
		}
		s.Source = core.Source{Type: core.SourceStatic}
	case core.SourceGit:
		if !validRepoURL(src.RepoURL) {
			return invalid("source.repo_url", "repo_url must be an https URL without credentials")
		}
		if src.Branch != "" && !validBranch(src.Branch) {
			return invalid("source.branch", "invalid branch name")
		}
		if !validRelPath(src.Subdir) {
			return invalid("source.subdir", "subdir must be a relative path inside the repository")
		}
		if !validRelPath(src.DockerfilePath) {
			return invalid("source.dockerfile_path", "dockerfile_path must be a relative path inside the repository")
		}
		s.Source = core.Source{Type: src.Type, RepoURL: src.RepoURL, Branch: src.Branch, Subdir: src.Subdir,
			DockerfilePath: src.DockerfilePath, GitHubRepoID: src.GitHubRepoID, GitConnectionID: src.GitConnectionID, GitRepoID: src.GitRepoID}
	case core.SourceImage:
		if s.Kind == core.ServiceKindStatic {
			return invalid("source.type", "static sites cannot use a Docker image; connect a Git repository or deploy with berth deploy --dir")
		}
		if !validImage(src.Image) {
			return invalid("source.image", "image must be a valid image reference, e.g. nginx:1.27 or ghcr.io/org/app@sha256:…")
		}
		s.Source = core.Source{Type: src.Type, Image: src.Image, RegistryCredentialID: src.RegistryCredentialID}
	case core.SourceDatabase:
		// The database kind fixes image, port, volume and privacy (internal/panel/databases).
		if err := databases.Normalize(s); err != nil {
			if fe, ok := errors.AsType[*databases.FieldError](err); ok {
				return invalid(fe.Field, fe.Message)
			}
			return invalid("source.database_kind", err.Error())
		}
		if s.Source.DatabaseCustomImage && !validImage(s.Source.Image) {
			return invalid("source.image", "image must be a valid image reference, e.g. ghcr.io/acme/postgres:17 or postgis/postgis@sha256:…")
		}
	case core.SourceCompose:
		return invalid("source.type", "compose services are created through POST /projects/{project}/compose")
	case core.SourceWorker:
		// Workers keep no local data. A Worker created before they ran volume-free still carries a
		// /data volume until it drops it (services.go); a volume cannot be shared, so until then it
		// runs one replica and stops the old version first.
		legacyVolume := len(s.Volumes) == 1 && s.Volumes[0].Name == "data" && s.Volumes[0].MountPath == "/data" && s.Stateful
		stateless := len(s.Volumes) == 0 && !s.Stateful
		if s.Port != 3000 || len(s.Command) != 0 || !(legacyVolume || stateless) {
			return invalid("source", "Workers run the Bun runtime on port 3000 without volumes")
		}
		if legacyVolume && (s.Replicas != 1 || s.VolumeOverlap || s.Strategy != core.StrategyRecreate) {
			return invalid("replicas", "remove this Worker's unused /data volume to run several replicas")
		}
		if !src.WorkerApp() {
			s.Source = core.Source{Type: core.SourceWorker}
			break
		}
		if !validRepoURL(src.RepoURL) {
			return invalid("source.repo_url", "repo_url must be an https URL without credentials")
		}
		if src.Branch != "" && !validBranch(src.Branch) {
			return invalid("source.branch", "invalid branch name")
		}
		if !validRelPath(src.Subdir) {
			return invalid("source.subdir", "subdir must be a relative path inside the repository")
		}
		s.Source = core.Source{Type: core.SourceWorker, RepoURL: src.RepoURL, Branch: src.Branch, Subdir: src.Subdir, GitHubRepoID: src.GitHubRepoID,
			GitConnectionID: src.GitConnectionID, GitRepoID: src.GitRepoID}
	default:
		return invalid("source.type", "source.type must be git or image")
	}
	if s.Source.Type != core.SourceDatabase && slices.ContainsFunc(s.Volumes, func(v core.Volume) bool { return v.SizeGB != 0 }) {
		return invalid("volumes", "a volume size threshold is only available for database volumes")
	}
	if err := duckdb.Normalize(s); err != nil {
		if ie, ok := errors.AsType[*duckdb.InvalidError](err); ok {
			return invalid(ie.Field, ie.Message)
		}
		return err
	}
	if err := normalizeKind(s); err != nil {
		return err
	}
	if s.InstanceAddressing && s.Source.Type == core.SourceDatabase {
		// Members have their own addresses; an app alias would shadow them.
		return invalid("instance_addressing", "database services address their members themselves")
	}
	if s.Port < 0 || s.Port > 65535 {
		return invalid("port", "port must be between 1 and 65535, or 0 for no port")
	}
	if len(s.ExtraPorts) > 0 {
		if s.Port == 0 {
			return invalid("extra_ports", "services without a port cannot declare extra_ports")
		}
		if s.Source.Type == core.SourceDatabase || s.Platform != "" {
			return invalid("extra_ports", "databases and platform services do not support extra_ports")
		}
		if len(s.ExtraPorts) > maxExtraPorts {
			return invalid("extra_ports", "at most "+itoa(maxExtraPorts)+" extra ports are allowed")
		}
		seen := map[int]bool{s.Port: true}
		ports := slices.Clone(s.ExtraPorts)
		for _, p := range ports {
			if p < 1 || p > 65535 {
				return invalid("extra_ports", "extra ports must be between 1 and 65535")
			}
			if seen[p] {
				return invalid("extra_ports", "extra ports must be unique and different from port")
			}
			seen[p] = true
		}
		slices.Sort(ports)
		s.ExtraPorts = ports
	} else {
		s.ExtraPorts = nil
	}
	if s.OTel != nil {
		norm, err := core.NormalizeServiceOTel(s.OTel)
		if err != nil {
			return invalid("otel", strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error()))
		}
		if norm.Mode != core.OTelModeOff && (s.Source.Type == core.SourceDatabase || s.Platform != "") {
			return invalid("otel", "databases and platform services do not support OpenTelemetry injection")
		}
		s.OTel = norm
	}
	if s.Replicas < 1 || s.Replicas > 20 {
		return invalid("replicas", "replicas must be between 1 and 20")
	}
	if s.Stateful && s.Replicas != 1 && !databases.Replicated(s) {
		return invalid("replicas", "stateful services run exactly one replica (a service with volumes is stateful unless volume_overlap is on)")
	}
	if err := validateAutoscale(s); err != nil {
		return err
	}
	if s.ScaleToZero != nil {
		norm, err := core.NormalizeScaleToZero(s.ScaleToZero)
		if err != nil {
			return invalid("scale_to_zero", strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error()))
		}
		s.ScaleToZero = norm
		if err := core.ValidateServiceScaleToZero(s); err != nil {
			return invalid("scale_to_zero", strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error()))
		}
	}
	switch s.Strategy {
	case core.StrategyBlueGreen, core.StrategyRecreate, core.StrategyRolling:
		s.Canary = 0
	case core.StrategyCanary:
		if s.Canary < 1 || s.Canary > 99 {
			return invalid("canary_percent", "canary_percent must be between 1 and 99")
		}
	default:
		return invalid("strategy", "strategy must be bluegreen, rolling, canary or recreate")
	}
	h := s.Health
	if h.Path != "" && (!strings.HasPrefix(h.Path, "/") || len(h.Path) > 512 || strings.ContainsFunc(h.Path, func(r rune) bool { return r <= ' ' || r == 0x7f })) {
		return invalid("health.path", "health.path must start with / and contain no spaces")
	}
	for _, c := range []struct {
		field     string
		v, lo, hi int
	}{
		{"health.interval_seconds", h.IntervalSeconds, 1, 300},
		{"health.timeout_seconds", h.TimeoutSeconds, 1, 300},
		{"health.healthy_threshold", h.HealthyThreshold, 1, 20},
		{"health.start_timeout_seconds", h.StartTimeoutSecs, 1, 3600},
		{"resources.cpu_milli", s.Resources.CPUMilli, 10, 64000},
		{"resources.cpu_request_milli", s.Resources.CPURequestMilli, 0, s.Resources.CPUMilli},
		{"resources.memory_mb", s.Resources.MemoryMB, 16, 262144},
		{"resources.memory_request_mb", s.Resources.MemoryRequestMB, 0, s.Resources.MemoryMB},
		{"drain_seconds", s.DrainSecs, 0, 3600},
		{"stop_grace_seconds", s.StopGrace, 0, 600},
	} {
		if c.v < c.lo || c.v > c.hi {
			return invalid(c.field, c.field+" must be between "+itoa(c.lo)+" and "+itoa(c.hi))
		}
	}
	if lo := core.MinMemoryRequest(s.Resources.MemoryMB); s.Resources.MemoryRequestMB > 0 && s.Resources.MemoryRequestMB < lo {
		return invalid("resources.memory_request_mb", "resources.memory_request_mb must be 0 (the whole limit) or at least a quarter of resources.memory_mb ("+itoa(lo)+")")
	}
	if !s.Resources.MemoryPriority.Valid() {
		return invalid("resources.memory_priority", "resources.memory_priority must be low, normal or high, or empty for automatic")
	}
	if len(s.Command) > 64 {
		return invalid("command", "command has too many arguments")
	}
	for _, a := range s.Command {
		if len(a) > 4096 || strings.ContainsRune(a, 0) {
			return invalid("command", "command arguments must be under 4 KiB and contain no NUL")
		}
	}
	if !core.ValidRunUser(s.User) {
		return invalid("user", "user must be a uid[:gid] or a user[:group] name (letters, digits, '_', '.', '-'), or empty for the image's user")
	}
	if len(s.Entrypoint) > 64 {
		return invalid("entrypoint", "entrypoint has too many arguments")
	}
	for i, a := range s.Entrypoint {
		if len(a) > 4096 || strings.ContainsRune(a, 0) || i == 0 && a == "" {
			return invalid("entrypoint", "entrypoint arguments must be under 4 KiB and contain no NUL, and the program must not be empty")
		}
	}
	if len(s.Volumes) > 16 {
		return invalid("volumes", "at most 16 volumes")
	}
	names, mounts := map[string]bool{}, map[string]bool{}
	for _, v := range s.Volumes {
		// Volumes are named Docker volumes; anything that looks like a host path is refused.
		if !volumeNameRe.MatchString(v.Name) {
			return invalid("volumes", "volume names are lowercase letters, digits, '.', '_' or '-' (host paths are not allowed)")
		}
		if !validMountPath(v.MountPath) {
			return invalid("volumes", core.MountPathProblem)
		}
		// The owner is looked up in the project before saving (checkVolumeShares); its engine
		// volume name is built from server-side ids only, never from this field's text.
		if v.FromService != "" && !core.ValidVolumeOwnerID(v.FromService) {
			return invalid("volumes", "from_service must be the id of another service of this project")
		}
		if names[v.Name] || mounts[v.MountPath] {
			return invalid("volumes", "volume names and mount paths must be unique")
		}
		names[v.Name], mounts[v.MountPath] = true, true
	}
	if len(s.Volumes) == 0 {
		s.VolumeOverlap = false // nothing to share
	}
	return normalizeBuild(s)
}
