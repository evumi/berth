package sandboxes

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
)

const (
	maxSandboxNameLen     = 64
	maxSandboxEnvVars     = 128
	maxSandboxEnvBytes    = 64 << 10 // 64 KiB total env key+value bytes
	maxExecArgs           = 256
	maxExecCmdBytes       = 64 << 10
	maxFilePathLen        = 1024
	maxWarmPoolPerTpl     = 32
	maxAuditCmdSummaryLen = 256
	localImagePrefix      = "berth/"
)

var (
	imageRe = regexp.MustCompile(`^(?:[a-zA-Z0-9](?:[a-zA-Z0-9.-]*[a-zA-Z0-9])?(?::[0-9]{1,5})?/)?` +
		`[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*` +
		`(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(?:@sha256:[a-f0-9]{64})?$`)
	imageIDRe      = regexp.MustCompile(`^(?i:sha256:)?[0-9a-fA-F]+$`)
	envKeyRe       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	egressNameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	headerNameRe   = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	dnsLabelRe     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	statusDeniedRe = regexp.MustCompile(`\b40[13]\b`)
	manifestNotFnd = regexp.MustCompile(`manifest for \S+ not found`)
	osDeniedStrip  = strings.NewReplacer("permission denied", "")
)

func invalid(field, msg string) error {
	return &InputError{Field: field, Message: msg}
}

func validSandboxName(name string) bool {
	if len(name) > maxSandboxNameLen {
		return false
	}
	return !strings.ContainsFunc(name, unicode.IsControl)
}

func validExternalUserID(s string) bool {
	if len(s) > 128 {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsControl)
}

func validateEgressSecrets(in []core.SandboxEgressSecretInput) ([]core.SandboxEgressSecretInput, []core.SandboxEgressSecretMeta, []string, []string, error) {
	if len(in) == 0 {
		return nil, nil, nil, nil, nil
	}
	if len(in) > core.MaxSandboxEgressSecrets {
		return nil, nil, nil, nil, invalid("egress_secrets", fmt.Sprintf("at most %d egress secrets are allowed", core.MaxSandboxEgressSecrets))
	}
	seenName := map[string]bool{}
	norm := make([]core.SandboxEgressSecretInput, 0, len(in))
	meta := make([]core.SandboxEgressSecretMeta, 0, len(in))
	hosts := make([]string, 0, len(in))
	redact := make([]string, 0, len(in))
	for i, raw := range in {
		name := strings.ToLower(strings.TrimSpace(raw.Name))
		if !egressNameRe.MatchString(name) {
			return nil, nil, nil, nil, invalid("egress_secrets", fmt.Sprintf("egress_secrets[%d].name must be 1-32 lowercase alphanumeric, underscore, or hyphen characters", i))
		}
		if seenName[name] {
			return nil, nil, nil, nil, invalid("egress_secrets", fmt.Sprintf("duplicate egress secret name %q", name))
		}
		seenName[name] = true

		targetURL := strings.TrimSpace(raw.TargetBaseURL)
		u, err := url.Parse(targetURL)
		if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
			return nil, nil, nil, nil, invalid("egress_secrets", fmt.Sprintf("egress_secrets[%d].target_base_url must be a valid https:// base URL without credentials or query", i))
		}
		host := strings.ToLower(u.Hostname())
		if strings.Contains(host, "*") || !validEgressPattern(host) {
			return nil, nil, nil, nil, invalid("egress_secrets", fmt.Sprintf("egress_secrets[%d].target_base_url host %q must be a concrete public domain name", i, host))
		}

		hdr := strings.TrimSpace(raw.HeaderName)
		if !headerNameRe.MatchString(hdr) {
			return nil, nil, nil, nil, invalid("egress_secrets", fmt.Sprintf("egress_secrets[%d].header_name is invalid", i))
		}
		switch strings.ToLower(hdr) {
		case "host", "content-length", "transfer-encoding", "connection", "proxy-authorization", "x-forwarded-for", "x-forwarded-host":
			return nil, nil, nil, nil, invalid("egress_secrets", fmt.Sprintf("egress_secrets[%d].header_name %q is reserved", i, hdr))
		}
		if strings.ContainsAny(raw.HeaderPrefix, "\r\n\x00") || len(raw.HeaderPrefix) > 64 {
			return nil, nil, nil, nil, invalid("egress_secrets", fmt.Sprintf("egress_secrets[%d].header_prefix is invalid", i))
		}
		if raw.Value == "" || len(raw.Value) > 8192 || strings.ContainsAny(raw.Value, "\r\n\x00") {
			return nil, nil, nil, nil, invalid("egress_secrets", fmt.Sprintf("egress_secrets[%d].secret_value is required and must not contain control newlines", i))
		}
		envBase := strings.TrimSpace(raw.EnvBaseURL)
		if envBase != "" && !validEnvKey(envBase) {
			return nil, nil, nil, nil, invalid("egress_secrets", fmt.Sprintf("egress_secrets[%d].env_base_url %q is not a valid environment variable name", i, envBase))
		}
		envPh := strings.TrimSpace(raw.EnvPlaceholder)
		if envPh != "" && !validEnvKey(envPh) {
			return nil, nil, nil, nil, invalid("egress_secrets", fmt.Sprintf("egress_secrets[%d].env_placeholder %q is not a valid environment variable name", i, envPh))
		}
		clean := core.SandboxEgressSecretInput{
			Name:           name,
			TargetBaseURL:  strings.TrimRight(u.String(), "/"),
			HeaderName:     hdr,
			HeaderPrefix:   raw.HeaderPrefix,
			Value:          raw.Value,
			EnvBaseURL:     envBase,
			EnvPlaceholder: envPh,
		}
		norm = append(norm, clean)
		meta = append(meta, core.SandboxEgressSecretMeta{
			Name:           clean.Name,
			TargetBaseURL:  clean.TargetBaseURL,
			HeaderName:     clean.HeaderName,
			HeaderPrefix:   clean.HeaderPrefix,
			EnvBaseURL:     clean.EnvBaseURL,
			EnvPlaceholder: clean.EnvPlaceholder,
			Last4:          secrets.Last4(clean.Value),
		})
		hosts = append(hosts, host)
		redact = append(redact, clean.Value)
	}
	return norm, meta, hosts, redact, nil
}

func validSandboxImage(ref, registryAddr string) bool {
	if len(ref) == 0 || len(ref) > 255 || !imageRe.MatchString(ref) || strings.Contains(ref, "..") || imageIDRe.MatchString(ref) {
		return false
	}
	low := strings.ToLower(ref)
	for _, p := range []string{localImagePrefix, "docker.io/" + localImagePrefix, "index.docker.io/" + localImagePrefix, "registry-1.docker.io/" + localImagePrefix} {
		if strings.HasPrefix(low, p) {
			return false
		}
	}
	if regAddr := strings.TrimSpace(registryAddr); regAddr != "" {
		if domain, ok := core.ImageRegistryHost(ref); ok {
			domainLow := strings.ToLower(domain)
			regLow := strings.ToLower(regAddr)
			regHost := regLow
			if h, _, err := net.SplitHostPort(regLow); err == nil {
				regHost = h
			}
			host := domainLow
			if h, _, err := net.SplitHostPort(domainLow); err == nil {
				host = h
			}
			if domainLow == regLow || host == regHost {
				return false
			}
		}
	}
	return true
}

func validEnvKey(k string) bool {
	return envKeyRe.MatchString(k) && !strings.HasPrefix(strings.ToUpper(k), "BERTH_")
}

func validateEnv(env map[string]string, field string) ([]core.SandboxEnvMeta, []string, error) {
	if len(env) > maxSandboxEnvVars {
		return nil, nil, invalid(field, fmt.Sprintf("at most %d environment variables are allowed", maxSandboxEnvVars))
	}
	total := 0
	keys := make([]string, 0, len(env))
	for k, v := range env {
		if !validEnvKey(k) {
			return nil, nil, invalid(field, fmt.Sprintf("invalid environment variable name %q", k))
		}
		if strings.ContainsRune(v, 0) {
			return nil, nil, invalid(field, fmt.Sprintf("environment variable %q contains a NUL byte", k))
		}
		total += len(k) + len(v)
		if total > maxSandboxEnvBytes {
			return nil, nil, invalid(field, fmt.Sprintf("environment variables exceed %d bytes", maxSandboxEnvBytes))
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	meta := make([]core.SandboxEnvMeta, 0, len(keys))
	seen := map[string]bool{}
	redact := make([]string, 0, len(keys))
	for _, k := range keys {
		v := env[k]
		meta = append(meta, core.SandboxEnvMeta{Key: k, Last4: secrets.Last4(v)})
		if v != "" && !core.PublicLogVariable(k, v) && !seen[v] {
			seen[v] = true
			redact = append(redact, v)
		}
	}
	sort.Slice(redact, func(i, j int) bool {
		if len(redact[i]) != len(redact[j]) {
			return len(redact[i]) > len(redact[j])
		}
		return redact[i] < redact[j]
	})
	return meta, redact, nil
}

func validEgressPattern(pattern string) bool {
	if len(pattern) == 0 || len(pattern) > 253 {
		return false
	}
	host := pattern
	if strings.HasPrefix(host, "*.") {
		host = host[2:]
	}
	if host == "" || strings.Contains(host, "*") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !dnsLabelRe.MatchString(l) {
			return false
		}
	}
	return true
}

func cleanSandboxPath(raw string) (string, error) {
	if raw == "" {
		return "", invalid("path", "path is required")
	}
	if len(raw) > maxFilePathLen {
		return "", invalid("path", "path is too long")
	}
	if strings.ContainsRune(raw, 0) || strings.ContainsFunc(raw, unicode.IsControl) {
		return "", invalid("path", "path contains invalid control characters")
	}
	if !strings.HasPrefix(raw, "/") {
		return "", invalid("path", "path must be an absolute path")
	}
	return path.Clean(raw), nil
}

func validReadPath(clean string) bool {
	return clean == "/home/user" || clean == "/tmp" ||
		strings.HasPrefix(clean, "/home/user/") || strings.HasPrefix(clean, "/tmp/")
}

func validDeletePath(clean string) bool {
	switch clean {
	case "/", "/home", "/home/user", "/tmp":
		return false
	}
	return strings.HasPrefix(clean, "/home/user/") || strings.HasPrefix(clean, "/tmp/")
}

func validWritePath(clean string) bool {
	return validDeletePath(clean)
}

func sandboxShortID(id string) string {
	rest := strings.TrimPrefix(strings.ToLower(id), "sbx_")
	var b strings.Builder
	for _, r := range rest {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			if b.Len() == 8 {
				break
			}
		}
	}
	if b.Len() == 0 {
		return "sbx"
	}
	return b.String()
}

func dnsLabel(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 63 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func previewHostname(sandboxID string, port int, orgSlug, baseDomain, publicIP string) (string, error) {
	short := sandboxShortID(sandboxID)
	if baseDomain != "" {
		slug := dnsLabel(orgSlug)
		if slug == "" {
			slug = "org"
		}
		return fmt.Sprintf("%s-%d.%s.preview.%s", short, port, slug, strings.ToLower(strings.TrimSpace(baseDomain))), nil
	}
	if ipStr := strings.TrimSpace(publicIP); ipStr != "" {
		addr, err := netip.ParseAddr(ipStr)
		if err != nil || addr.Zone() != "" {
			return "", &UnavailableError{Message: "sandbox preview ports require a valid public IP address"}
		}
		addr = addr.Unmap()
		var ipLabel string
		if addr.Is4() {
			ipLabel = addr.String()
		} else {
			b := addr.As16()
			ipLabel = fmt.Sprintf("%x-%x-%x-%x-%x-%x-%x-%x",
				uint16(b[0])<<8|uint16(b[1]),
				uint16(b[2])<<8|uint16(b[3]),
				uint16(b[4])<<8|uint16(b[5]),
				uint16(b[6])<<8|uint16(b[7]),
				uint16(b[8])<<8|uint16(b[9]),
				uint16(b[10])<<8|uint16(b[11]),
				uint16(b[12])<<8|uint16(b[13]),
				uint16(b[14])<<8|uint16(b[15]),
			)
		}
		return fmt.Sprintf("%s-%d.%s.sslip.io", short, port, ipLabel), nil
	}
	return "", &UnavailableError{Message: "sandbox preview ports require a configured base domain or public IP"}
}

// scrubSecrets redacts secret values (plus URL-escaped and base64 forms for non-trivial values)
// from diagnostic/error strings before they are logged, persisted, or returned.
func scrubSecrets(msg string, vals ...string) string {
	if msg == "" || len(vals) == 0 {
		return msg
	}
	seen := make(map[string]struct{}, len(vals))
	uniq := make([]string, 0, len(vals))
	add := func(v string) {
		if v == "" {
			return
		}
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		uniq = append(uniq, v)
	}
	for _, v := range vals {
		if v == "" {
			continue
		}
		add(v)
		if len(v) >= 6 {
			if esc := url.QueryEscape(v); esc != v {
				add(esc)
			}
			if b64 := base64.StdEncoding.EncodeToString([]byte(v)); b64 != v {
				add(b64)
			}
		}
	}
	sort.Slice(uniq, func(i, j int) bool {
		if len(uniq[i]) != len(uniq[j]) {
			return len(uniq[i]) > len(uniq[j])
		}
		return uniq[i] < uniq[j]
	})
	for _, v := range uniq {
		msg = strings.ReplaceAll(msg, v, "***")
	}
	return msg
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	last := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		last = i
	}
	return s[:last]
}

func privateEnvValues(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		if v != "" && !core.PublicLogVariable(k, v) {
			out = append(out, v)
		}
	}
	return out
}

func auditExecSummary(req core.SandboxExecRequest) string {
	var s string
	if len(req.Argv) > 0 {
		s = strings.Join(req.Argv, " ")
	} else {
		s = req.Cmd
	}
	s = strings.TrimSpace(s)
	if vals := privateEnvValues(req.Env); len(vals) > 0 {
		s = scrubSecrets(s, vals...)
	}
	return truncateUTF8(s, maxAuditCmdSummaryLen)
}

// classifyCreateError formats container/image creation failures without exposing secrets
// and returns a non-empty field name when the failure is a user-actionable input error.
func classifyCreateError(image string, credentialUsed bool, raw string) (safeMsg, field string) {
	msg := strings.TrimSpace(raw)
	if len(msg) > 400 {
		msg = truncateUTF8(msg, 400) + "…"
	}
	low := osDeniedStrip.Replace(strings.ToLower(msg))
	host := "docker.io"
	if h, ok := core.ImageRegistryHost(image); ok {
		host = strings.ToLower(h)
	}
	authField := "image"
	if credentialUsed {
		authField = "registry_credential_id"
	}
	for _, s := range []string{"unauthorized", "denied", "authentication required", "forbidden", "insufficient_scope",
		"incorrect username or password", "requires authentication", "no basic auth credentials"} {
		if strings.Contains(low, s) {
			if credentialUsed {
				return fmt.Sprintf("could not pull %s: registry %s refused access with the selected credential", image, host), authField
			}
			return fmt.Sprintf("could not pull %s: registry %s requires authentication", image, host), authField
		}
	}
	if statusDeniedRe.MatchString(low) {
		if credentialUsed {
			return fmt.Sprintf("could not pull %s: registry %s refused access with the selected credential", image, host), authField
		}
		return fmt.Sprintf("could not pull %s: registry %s requires authentication", image, host), authField
	}
	for _, s := range []string{"manifest unknown", "name unknown", "repository does not exist", "registry 404"} {
		if strings.Contains(low, s) {
			return fmt.Sprintf("could not pull %s: image not found on registry %s", image, host), "image"
		}
	}
	if manifestNotFnd.MatchString(low) {
		return fmt.Sprintf("could not pull %s: image not found on registry %s", image, host), "image"
	}
	for _, s := range []string{"invalid reference", "invalid image", "no matching manifest", "unknown platform", "invalid tag"} {
		if strings.Contains(low, s) {
			return msg, "image"
		}
	}
	if msg == "" {
		return "sandbox creation failed", ""
	}
	return msg, ""
}

// sanitizeCreateError formats container/image creation failures without exposing secrets.
func sanitizeCreateError(image string, credentialUsed bool, raw string) string {
	msg, _ := classifyCreateError(image, credentialUsed, raw)
	return msg
}
