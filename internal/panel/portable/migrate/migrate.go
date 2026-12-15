// Package migrate converts external platform exports (Coolify, Dokploy, CapRover, Vercel,
// and Docker Compose) into validated Berth portable.Document bundles.
//
// Security invariants:
//   - Plaintext environment variable values from external files are never preserved in
//     Variable.Value (always nil) and never echoed in warnings or errors (AGENTS.md rule 3).
//   - Host bind mounts, container engine sockets, and privileged flags are dropped with an
//     explicit warning rather than imported (AGENTS.md rule 6).
//   - Shell command strings are tokenized into argv slices, never wrapped in sh -c (rule 1).
package migrate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/portable"
)

// Supported source formats.
const (
	FormatAuto     = "auto"
	FormatBerth    = "berth"
	FormatCoolify  = "coolify"
	FormatDokploy  = "dokploy"
	FormatCapRover = "caprover"
	FormatVercel   = "vercel"
	FormatCompose  = "compose"
	FormatRailway  = "railway"
	FormatRender   = "render"
	FormatFly      = "fly"
	FormatHeroku   = "heroku"
)

// Options controls migration conversion.
type Options struct {
	Format      string // auto (default) | berth | coolify | dokploy | caprover | vercel | compose | railway | render | fly | heroku
	ProjectName string // fallback project display name / slug when absent in source
	Now         time.Time
}

// Result is a converted portable document alongside the detected source format and migration warnings.
type Result struct {
	Format   string
	Document *portable.Document
	Warnings []portable.Warning
}

// ValidFormat reports whether f is an accepted source_format value.
func ValidFormat(f string) bool {
	switch strings.ToLower(strings.TrimSpace(f)) {
	case "", FormatAuto, FormatBerth, FormatCoolify, FormatDokploy, FormatCapRover, FormatVercel, FormatCompose, FormatRailway, FormatRender, FormatFly, FormatHeroku:
		return true
	}
	return false
}

// Convert parses raw JSON or YAML from an external platform and produces a validated Berth
// portable.Document plus conversion warnings.
func Convert(raw []byte, opts Options) (*Result, error) {
	if len(raw) > portable.MaxBytes {
		return nil, &portable.Error{Problems: []string{fmt.Sprintf("the document is larger than %d MiB", portable.MaxBytes>>20)}}
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, &portable.Error{Problems: []string{"the document is empty"}}
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now().UTC()
	}

	format := strings.ToLower(strings.TrimSpace(opts.Format))
	if format == "" {
		format = FormatAuto
	}
	if !ValidFormat(format) {
		return nil, &portable.Error{Problems: []string{fmt.Sprintf("unsupported source_format %q (use berth, auto, coolify, dokploy, caprover, vercel, compose, railway, render, fly, or heroku)", format)}}
	}

	if format == FormatBerth {
		doc, err := portable.Parse(raw)
		if err != nil {
			return nil, err
		}
		return &Result{Format: FormatBerth, Document: doc}, nil
	}

	// Decode generically (JSON or YAML) for detection and conversion.
	tree, err := decodeTree(raw)
	if err != nil {
		return nil, err
	}

	if format == FormatAuto {
		format = DetectFormat(tree)
		if format == FormatBerth {
			doc, err := portable.Parse(raw)
			if err != nil {
				return nil, err
			}
			return &Result{Format: FormatBerth, Document: doc}, nil
		}
		if format == "" {
			return nil, &portable.Error{Problems: []string{"could not auto-detect source format; specify source_format explicitly (coolify, dokploy, caprover, vercel, compose, railway, render, fly, heroku, or berth)"}}
		}
	}

	var doc *portable.Document
	var warnings []portable.Warning
	switch format {
	case FormatCoolify:
		doc, warnings, err = convertCoolify(tree, opts)
	case FormatDokploy:
		doc, warnings, err = convertDokploy(tree, opts)
	case FormatCapRover:
		doc, warnings, err = convertCapRover(tree, opts)
	case FormatVercel:
		doc, warnings, err = convertVercel(tree, opts)
	case FormatCompose:
		doc, warnings, err = convertCompose(tree, opts)
	case FormatRailway:
		doc, warnings, err = convertRailway(tree, opts)
	case FormatRender:
		doc, warnings, err = convertRender(tree, opts)
	case FormatFly:
		doc, warnings, err = convertFly(tree, opts)
	case FormatHeroku:
		doc, warnings, err = convertHeroku(tree, opts)
	default:
		return nil, &portable.Error{Problems: []string{fmt.Sprintf("unsupported source_format %q", format)}}
	}
	if err != nil {
		return nil, err
	}
	detectManagedDatabaseSuggestions(doc, &warnings)
	doc.APIVersion = portable.APIVersion
	doc.Kind = portable.Kind
	doc.Metadata = portable.Metadata{
		ExportedAt: opts.Now.UTC(),
		Scope:      "project",
		Values:     "excluded",
		Warnings:   warnings,
	}
	if err := doc.Validate(); err != nil {
		return nil, err
	}
	return &Result{Format: format, Document: doc, Warnings: warnings}, nil
}

func decodeTree(raw []byte) (map[string]any, error) {
	var v any
	if raw[0] == '{' {
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, &portable.Error{Problems: []string{"malformed JSON document"}}
		}
	} else {
		// Detect TOML documents (fly.toml, railway.toml) before YAML since YAML treats `key = "val"` as a scalar string.
		if looksLikeTOML(raw) {
			var tm map[string]any
			if err := toml.Unmarshal(raw, &tm); err == nil && len(tm) > 0 {
				return normalizeAny(tm).(map[string]any), nil
			}
		}
		if err := yaml.Unmarshal(raw, &v); err != nil {
			// Fallback to TOML if YAML failed.
			var tm map[string]any
			if terr := toml.Unmarshal(raw, &tm); terr == nil && len(tm) > 0 {
				return normalizeAny(tm).(map[string]any), nil
			}
			return nil, &portable.Error{Problems: []string{"document is neither valid JSON, YAML, nor TOML"}}
		}
		v = normalizeAny(v)
	}
	m, ok := v.(map[string]any)
	if !ok {
		if arr, ok := v.([]any); ok {
			return map[string]any{"_items": arr}, nil
		}
		return nil, &portable.Error{Problems: []string{"top-level document must be an object or array"}}
	}
	// Detect Heroku Procfile (flat map of process names -> shell command strings, e.g. `web: npm start`).
	if isProcfileMap(m) {
		return map[string]any{"_procfile": m}, nil
	}
	return m, nil
}

func looksLikeTOML(raw []byte) bool {
	for _, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			return true
		}
		if eq := strings.IndexByte(s, '='); eq > 0 {
			key := strings.TrimSpace(s[:eq])
			if key != "" && !strings.ContainsAny(key, ": \t") {
				return true
			}
		}
		return false
	}
	return false
}

func isProcfileMap(m map[string]any) bool {
	if len(m) == 0 || len(m) > 8 {
		return false
	}
	hasProc := false
	for k, v := range m {
		if _, ok := v.(string); !ok {
			return false
		}
		switch strings.ToLower(k) {
		case "web", "worker", "release", "clock", "scheduler":
			hasProc = true
		default:
			if strings.ContainsAny(k, " /.") {
				return false
			}
		}
	}
	return hasProc
}

func normalizeAny(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = normalizeAny(x)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[fmt.Sprint(k)] = normalizeAny(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = normalizeAny(t[i])
		}
		return out
	}
	return v
}

// DetectFormat heuristically identifies the platform format of a parsed JSON/YAML object.
func DetectFormat(m map[string]any) string {
	if strField(m, "apiVersion") == portable.APIVersion || strField(m, "kind") == portable.Kind {
		return FormatBerth
	}
	if _, ok := m["captainVersion"]; ok {
		return FormatCapRover
	}
	if _, ok := m["caproverOneClickApp"]; ok {
		return FormatCapRover
	}
	if _, ok := m["schemaVersion"]; ok {
		if hasAny(m, "dockerfilePath", "dockerfileLines", "imageName") {
			return FormatCapRover
		}
	}
	if hasAny(m, "containerHttpPort", "notExposeAsWebApp", "captainDefinitionRelativeFilePath") {
		return FormatCapRover
	}
	if hasAny(m, "git_repository", "build_pack", "ports_exposes", "docker_compose_raw", "limits_cpus", "fqdn") {
		return FormatCoolify
	}
	if items, ok := m["_items"].([]any); ok && len(items) > 0 {
		if first, ok := items[0].(map[string]any); ok {
			if hasAny(first, "git_repository", "build_pack", "ports_exposes", "fqdn") {
				return FormatCoolify
			}
			if hasAny(first, "appName", "sourceType", "dockerImage", "buildType") {
				return FormatDokploy
			}
		}
	}
	if hasAny(m, "sourceType", "buildType", "dockerImage", "customGitUrl", "appName") {
		return FormatDokploy
	}
	if apps, ok := m["applications"].([]any); ok && len(apps) > 0 {
		if first, ok := apps[0].(map[string]any); ok {
			if hasAny(first, "sourceType", "appName", "buildType", "dockerImage") {
				return FormatDokploy
			}
			if hasAny(first, "git_repository", "build_pack", "ports_exposes", "fqdn") {
				return FormatCoolify
			}
		}
	}
	if _, ok := m["_procfile"]; ok {
		return FormatHeroku
	}
	if hasAny(m, "http_service", "primary_region", "kill_signal") && hasKey(m, "app") {
		return FormatFly
	}
	if _, ok := m["services"].([]any); ok {
		return FormatRender
	}
	if _, ok := m["databases"].([]any); ok && !hasKey(m, "projects") {
		return FormatRender
	}
	if bm, ok := m["build"].(map[string]any); ok {
		if hasAny(bm, "builder", "dockerfilePath", "nixpacksPlan") {
			return FormatRailway
		}
	}
	if dm, ok := m["deploy"].(map[string]any); ok {
		if hasAny(dm, "startCommand", "healthcheckPath", "sleepApplication", "restartPolicyType") {
			return FormatRailway
		}
	}
	if hasAny(m, "addons", "formation", "buildpacks") && !hasKey(m, "services") {
		return FormatHeroku
	}
	if hasAny(m, "buildCommand", "outputDirectory", "installCommand", "rewrites", "redirects", "crons", "framework") && !hasKey(m, "services") {
		return FormatVercel
	}
	if _, ok := m["services"].(map[string]any); ok {
		return FormatCompose
	}
	return ""
}

// ---- Shared builder helpers ----

var nonSlugRE = regexp.MustCompile(`[^a-z0-9-]+`)

func toSlug(raw, fallback string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "_", "-")
	s = strings.ReplaceAll(s, ".", "-")
	s = nonSlugRE.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	if len(s) > 32 {
		s = strings.TrimRight(s[:32], "-")
	}
	if !portable.ValidSlug(s) {
		s = fallback
	}
	return s
}

func uniqueSlug(base string, used map[string]bool) string {
	s := toSlug(base, "app")
	if !used[s] {
		used[s] = true
		return s
	}
	for i := 2; i < 1000; i++ {
		suffix := fmt.Sprintf("-%d", i)
		prefix := s
		if len(prefix)+len(suffix) > 32 {
			prefix = strings.TrimRight(prefix[:32-len(suffix)], "-")
		}
		cand := prefix + suffix
		if portable.ValidSlug(cand) && !used[cand] {
			used[cand] = true
			return cand
		}
	}
	return s
}

func defaultService(name, slug string) portable.Service {
	if strings.TrimSpace(name) == "" {
		name = slug
	}
	return portable.Service{
		Name:             truncateStr(strings.TrimSpace(name), 120),
		Slug:             slug,
		Kind:             core.ServiceHTTP,
		Port:             8080,
		Public:           true,
		Replicas:         1,
		Strategy:         core.StrategyBlueGreen,
		Health:           core.HealthCheck{IntervalSeconds: 10, TimeoutSeconds: 5, HealthyThreshold: 2, StartTimeoutSecs: 120},
		Resources:        portable.Resources{CPUMilli: 500, MemoryMB: 512},
		DrainSeconds:     15,
		StopGraceSeconds: 30,
		ProductionDeploy: core.ProductionDeployAuto,
	}
}

func addEnvKeys(env *portable.Environment, svcSlug string, keys []envEntry, projectSlug string, warnings *[]portable.Warning) {
	seen := map[[2]string]bool{}
	for _, v := range env.Variables {
		seen[[2]string{v.Service, v.Key}] = true
	}
	strippedValues := 0
	for _, e := range keys {
		k := strings.TrimSpace(e.key)
		if k == "" {
			continue
		}
		if e.hadValue {
			strippedValues++
		}
		if !portable.ValidVarKey(k) {
			*warnings = append(*warnings, portable.Warning{
				Project: projectSlug,
				Service: svcSlug,
				Message: fmt.Sprintf("skipped unsupported environment variable key %q (must match Berth naming rules and not start with BERTH_)", k),
			})
			continue
		}
		pair := [2]string{svcSlug, k}
		if seen[pair] {
			continue
		}
		seen[pair] = true
		env.Variables = append(env.Variables, portable.Variable{
			Key:       k,
			Service:   svcSlug,
			BuildTime: e.buildTime,
			Value:     nil, // Rule 3: plaintext values are never carried in portable files.
		})
	}
	if strippedValues > 0 {
		*warnings = append(*warnings, portable.Warning{
			Project: projectSlug,
			Service: svcSlug,
			Message: fmt.Sprintf("stripped %d plaintext environment variable value(s) for security; set values in Berth after import", strippedValues),
		})
	}
}

type envEntry struct {
	key       string
	hadValue  bool
	buildTime bool
}

func parseDotEnvKeys(raw string) []envEntry {
	var out []envEntry
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, hasEq := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		out = append(out, envEntry{key: k, hadValue: hasEq && strings.TrimSpace(v) != ""})
	}
	return out
}

func addDomains(env *portable.Environment, svcSlug string, rawHosts []string, seenHosts map[string]bool) {
	for _, raw := range rawHosts {
		for _, part := range strings.Split(raw, ",") {
			h := extractHostname(part)
			if h == "" || seenHosts[h] {
				continue
			}
			seenHosts[h] = true
			env.Domains = append(env.Domains, portable.Domain{Hostname: h, Service: svcSlug})
		}
	}
}

func extractHostname(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			s = u.Hostname()
		}
	} else {
		if idx := strings.IndexByte(s, '/'); idx >= 0 {
			s = s[:idx]
		}
		if host, _, ok := strings.Cut(s, ":"); ok {
			s = host
		}
	}
	s = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
	if s == "" || s == "localhost" || strings.ContainsAny(s, " *?/") || !strings.Contains(s, ".") {
		return ""
	}
	return s
}

func parseCPUMilli(v any) int {
	switch t := v.(type) {
	case float64:
		if t > 0 {
			return clampInt(int(t*1000), 100, 32000)
		}
	case int:
		if t > 0 {
			return clampInt(t*1000, 100, 32000)
		}
	case string:
		s := strings.TrimSpace(strings.ToLower(t))
		if s == "" || s == "0" {
			return 0
		}
		if strings.HasSuffix(s, "m") {
			if n, err := strconv.Atoi(strings.TrimSuffix(s, "m")); err == nil && n > 0 {
				return clampInt(n, 100, 32000)
			}
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			return clampInt(int(f*1000), 100, 32000)
		}
	}
	return 0
}

func parseMemoryMB(v any) int {
	switch t := v.(type) {
	case float64:
		n := int64(t)
		if n > 1024*1024 {
			return clampInt(int(n>>20), 64, 131072)
		}
		if n > 0 {
			return clampInt(int(n), 64, 131072)
		}
	case int:
		if t > 1024*1024 {
			return clampInt(t>>20, 64, 131072)
		}
		if t > 0 {
			return clampInt(t, 64, 131072)
		}
	case string:
		s := strings.TrimSpace(strings.ToUpper(t))
		if s == "" || s == "0" {
			return 0
		}
		mult := 1.0
		switch {
		case strings.HasSuffix(s, "GI") || strings.HasSuffix(s, "GB"):
			mult = 1024
			s = s[:len(s)-2]
		case strings.HasSuffix(s, "G"):
			mult = 1024
			s = s[:len(s)-1]
		case strings.HasSuffix(s, "MI") || strings.HasSuffix(s, "MB"):
			s = s[:len(s)-2]
		case strings.HasSuffix(s, "M"):
			s = s[:len(s)-1]
		case strings.HasSuffix(s, "KI") || strings.HasSuffix(s, "KB"):
			mult = 1.0 / 1024.0
			s = s[:len(s)-2]
		case strings.HasSuffix(s, "K"):
			mult = 1.0 / 1024.0
			s = s[:len(s)-1]
		case strings.HasSuffix(s, "B"):
			mult = 1.0 / (1024.0 * 1024.0)
			s = s[:len(s)-1]
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil && f > 0 {
			return clampInt(int(f*mult), 64, 131072)
		}
	}
	return 0
}

func parseFirstPort(v any) int {
	switch t := v.(type) {
	case float64:
		if int(t) >= 1 && int(t) <= 65535 {
			return int(t)
		}
	case int:
		if t >= 1 && t <= 65535 {
			return t
		}
	case string:
		for _, tok := range strings.Split(t, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			// Handle "8080:3000/tcp", "127.0.0.1:8080:3000", "3000/tcp", "3000"
			if slash := strings.IndexByte(tok, '/'); slash >= 0 {
				tok = tok[:slash]
			}
			parts := strings.Split(tok, ":")
			last := strings.TrimSpace(parts[len(parts)-1])
			if dash := strings.IndexByte(last, '-'); dash >= 0 {
				last = last[:dash]
			}
			if n, err := strconv.Atoi(last); err == nil && n >= 1 && n <= 65535 {
				return n
			}
		}
	}
	return 0
}

// splitArgv splits a simple command string into an argv slice without invoking a shell (rule 1).
func splitArgv(cmd string) []string {
	var args []string
	var cur strings.Builder
	inSingle, inDouble, escaped := false, false, false
	flush := func() {
		if cur.Len() > 0 {
			args = append(args, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		switch {
		case c == '\\' && !inSingle:
			escaped = true
		case c == '\'' && !inDouble:
			inSingle = !inSingle
		case c == '"' && !inSingle:
			inDouble = !inDouble
		case (c == ' ' || c == '\t' || c == '\n' || c == '\r') && !inSingle && !inDouble:
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return args
}

func parseCommandField(v any) []string {
	switch t := v.(type) {
	case string:
		return splitArgv(strings.TrimSpace(t))
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// sanitizeNamedVolume converts a named volume mount into core.Volume, rejecting host bind mounts
// and container engine sockets (AGENTS.md rule 6).
func sanitizeNamedVolume(source, target, projSlug, svcSlug string, warnings *[]portable.Warning) (core.Volume, bool) {
	source = strings.TrimSpace(source)
	target = strings.TrimSpace(target)
	if target == "" || !strings.HasPrefix(target, "/") {
		return core.Volume{}, false
	}
	if strings.Contains(source, "docker.sock") || strings.Contains(source, "podman.sock") ||
		strings.Contains(target, "docker.sock") || strings.Contains(target, "podman.sock") {
		*warnings = append(*warnings, portable.Warning{
			Project: projSlug,
			Service: svcSlug,
			Message: "dropped container engine socket mount (forbidden by Berth security rules)",
		})
		return core.Volume{}, false
	}
	if source == "" || strings.HasPrefix(source, "/") || strings.HasPrefix(source, ".") || strings.HasPrefix(source, "~") || strings.Contains(source, "/") {
		*warnings = append(*warnings, portable.Warning{
			Project: projSlug,
			Service: svcSlug,
			Message: fmt.Sprintf("dropped host bind mount for %q (host paths are forbidden; create a named volume in Berth if persistence is needed)", target),
		})
		return core.Volume{}, false
	}
	volName := toSlug(source, "data")
	cleanMount := path.Clean(target)
	if cleanMount == "/" {
		return core.Volume{}, false
	}
	return core.Volume{Name: volName, MountPath: cleanMount}, true
}

func strField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if s, ok := v.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func boolField(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch t := v.(type) {
			case bool:
				return t
			case string:
				return strings.EqualFold(strings.TrimSpace(t), "true") || strings.TrimSpace(t) == "1"
			case float64:
				return t != 0
			case int:
				return t != 0
			}
		}
	}
	return false
}

func intField(m map[string]any, keys ...string) int {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch t := v.(type) {
			case float64:
				return int(t)
			case int:
				return t
			case string:
				if n, err := strconv.Atoi(strings.TrimSpace(t)); err == nil {
					return n
				}
			}
		}
	}
	return 0
}

func hasKey(m map[string]any, k string) bool {
	_, ok := m[k]
	return ok
}

func hasAny(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func sortedKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
