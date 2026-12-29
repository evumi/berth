package secrets

import (
	"context"
	"net"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// Match kinds returned by DiscoverServiceReferences, ordered strongest to weakest.
const (
	RefMatchInternalHost = "internal_host"
	RefMatchSlug         = "slug"
	RefMatchPublicDomain = "public_domain"
)

// ServiceRefTarget describes one candidate target service and its non-secret addresses in a
// single environment. Only hostnames (internal DNS, gateway hosts, slug, public domains) are
// compared against variable values — never credentials or secrets.
type ServiceRefTarget struct {
	ServiceID     string
	Slug          string
	Port          int
	IsDatabase    bool
	InternalHosts []string
	PublicHosts   []string
}

// ServiceReference is one inferred dependency: SourceServiceID has one or more variables
// (ViaKeys) in the environment whose values address TargetServiceID.
type ServiceReference struct {
	SourceServiceID string   `json:"source_service_id"`
	TargetServiceID string   `json:"target_service_id"`
	ViaKeys         []string `json:"via_keys"`
	MatchKind       string   `json:"match_kind"`
}

// DiscoverServiceReferences scans effective runtime variables of each non-database service in
// sources (in envID) and returns inferred references whose values address one of targets by
// internal hostname, Docker network slug, or public domain.
//
// Plaintext stays inside this package and is cleared immediately after scanning; values are
// never returned, logged, or compared against another service's secrets.
func (b *Box) DiscoverServiceReferences(
	ctx context.Context,
	os store.OrgStore,
	envID string,
	sources []core.Service,
	targets []ServiceRefTarget,
) ([]ServiceReference, error) {
	idx := buildRefIndex(targets)
	if idx.empty() || len(sources) == 0 {
		return []ServiceReference{}, nil
	}
	e, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	vars, err := os.Variables(ctx, envID)
	if err != nil {
		return nil, err
	}
	allOrgVars, err := os.OrgVariables(ctx)
	if err != nil {
		return nil, err
	}

	// Group env-wide and per-service variables without decrypting anything yet.
	var envWide []*core.Variable
	bySvc := map[string][]*core.Variable{}
	for i := range vars {
		v := &vars[i]
		if v.ServiceID == "" {
			envWide = append(envWide, v)
		} else {
			bySvc[v.ServiceID] = append(bySvc[v.ServiceID], v)
		}
	}

	// Cache decrypted env-wide values as []byte so we can clear them all before returning.
	envWidePlain := make(map[string][]byte, len(envWide))
	defer func() {
		for k, pt := range envWidePlain {
			clear(pt)
			delete(envWidePlain, k)
		}
	}()
	for _, v := range envWide {
		pt, err := b.DecryptVariable(ctx, v)
		if err != nil {
			return nil, err
		}
		envWidePlain[v.Key] = pt
	}

	// Decrypt each org variable at most once (only if it applies to at least one source service),
	// and wipe every plaintext buffer on return.
	orgPlain := map[string][]byte{}
	defer func() {
		for k, pt := range orgPlain {
			clear(pt)
			delete(orgPlain, k)
		}
	}()
	orgValue := func(v *core.OrgVariable) (string, error) {
		if pt, ok := orgPlain[v.ID]; ok {
			return string(pt), nil
		}
		pt, err := b.decryptOrgVariable(ctx, v)
		if err != nil {
			return "", err
		}
		orgPlain[v.ID] = pt
		return string(pt), nil
	}

	type edgeKey struct{ src, dst string }
	type edgeAcc struct {
		keys map[string]bool
		kind string
	}
	edges := map[edgeKey]*edgeAcc{}
	record := func(srcID, dstID, varKey, matchKind string) {
		if srcID == "" || dstID == "" || srcID == dstID {
			return
		}
		k := edgeKey{src: srcID, dst: dstID}
		acc := edges[k]
		if acc == nil {
			acc = &edgeAcc{keys: map[string]bool{}, kind: matchKind}
			edges[k] = acc
		}
		acc.keys[varKey] = true
		if matchRank(matchKind) < matchRank(acc.kind) {
			acc.kind = matchKind
		}
	}

	envWideStaticMatches := map[string]map[string]string{}

	for i := range sources {
		svc := &sources[i]
		if svc.Deleting || svc.Platform != "" || svc.Source.Type == core.SourceDatabase {
			continue
		}
		if svc.ProjectID != e.ProjectID {
			continue
		}

		// Build applicable org variables for this service (same scoping as Resolve).
		appOrg := map[string]*core.OrgVariable{}
		for j := range allOrgVars {
			ov := &allOrgVars[j]
			if ov.OrgID == os.OrgID() && ov.AppliesTo(e, svc) {
				appOrg[ov.Key] = ov
			}
		}
		expandOrg := func(raw string) (string, error) {
			if len(appOrg) == 0 || !strings.Contains(raw, "${{") || !orgRef.MatchString(raw) {
				return raw, nil
			}
			var ferr error
			out := orgRef.ReplaceAllStringFunc(raw, func(m string) string {
				name := orgRef.FindStringSubmatch(m)[1]
				ov, ok := appOrg[name]
				if !ok {
					return m
				}
				val, err := orgValue(ov)
				if err != nil {
					ferr = err
					return m
				}
				return val
			})
			return out, ferr
		}

		seenKey := map[string]bool{}
		// 1. Service-specific variables (highest precedence).
		for _, v := range bySvc[svc.ID] {
			seenKey[v.Key] = true
			pt, err := b.DecryptVariable(ctx, v)
			if err != nil {
				return nil, err
			}
			val, err := expandOrg(string(pt))
			clear(pt)
			if err != nil {
				return nil, err
			}
			for dstID, kind := range idx.matchValue(v.Key, val) {
				record(svc.ID, dstID, v.Key, kind)
			}
		}
		// 2. Environment-wide variables not overridden by this service.
		// Pre-matched once for env-wide vars without ${{ org.* }} references.
		for _, v := range envWide {
			if seenKey[v.Key] {
				continue
			}
			seenKey[v.Key] = true
			raw := string(envWidePlain[v.Key])
			if !strings.Contains(raw, "${{") {
				matches, cached := envWideStaticMatches[v.Key]
				if !cached {
					matches = idx.matchValue(v.Key, raw)
					envWideStaticMatches[v.Key] = matches
				}
				for dstID, kind := range matches {
					record(svc.ID, dstID, v.Key, kind)
				}
				continue
			}
			val, err := expandOrg(raw)
			if err != nil {
				return nil, err
			}
			for dstID, kind := range idx.matchValue(v.Key, val) {
				record(svc.ID, dstID, v.Key, kind)
			}
		}
		// 3. Applicable org variables not overridden by env-wide or service-specific vars.
		for key, ov := range appOrg {
			if seenKey[key] {
				continue
			}
			val, err := orgValue(ov)
			if err != nil {
				return nil, err
			}
			for dstID, kind := range idx.matchValue(key, val) {
				record(svc.ID, dstID, key, kind)
			}
		}
	}

	out := make([]ServiceReference, 0, len(edges))
	for k, acc := range edges {
		keys := make([]string, 0, len(acc.keys))
		for vk := range acc.keys {
			keys = append(keys, vk)
		}
		sort.Strings(keys)
		out = append(out, ServiceReference{
			SourceServiceID: k.src,
			TargetServiceID: k.dst,
			ViaKeys:         keys,
			MatchKind:       acc.kind,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SourceServiceID != out[j].SourceServiceID {
			return out[i].SourceServiceID < out[j].SourceServiceID
		}
		return out[i].TargetServiceID < out[j].TargetServiceID
	})
	return out, nil
}

func matchRank(kind string) int {
	switch kind {
	case RefMatchInternalHost:
		return 0
	case RefMatchSlug:
		return 1
	case RefMatchPublicDomain:
		return 2
	default:
		return 3
	}
}

type internalHostEntry struct {
	host     string
	targetID string
}

type refIndex struct {
	internalHosts       map[string]string
	internalHostEntries []internalHostEntry
	publicHosts         map[string]string
	slugs               map[string]ServiceRefTarget
}

func buildRefIndex(targets []ServiceRefTarget) *refIndex {
	idx := &refIndex{
		internalHosts: map[string]string{},
		publicHosts:   map[string]string{},
		slugs:         map[string]ServiceRefTarget{},
	}
	for _, t := range targets {
		if t.ServiceID == "" {
			continue
		}
		for _, h := range t.InternalHosts {
			nh := normalizeHost(h)
			if nh == "" {
				continue
			}
			if _, exists := idx.internalHosts[nh]; !exists {
				idx.internalHosts[nh] = t.ServiceID
				idx.internalHostEntries = append(idx.internalHostEntries, internalHostEntry{host: nh, targetID: t.ServiceID})
			}
		}
		for _, h := range t.PublicHosts {
			nh := normalizeHost(h)
			if nh == "" {
				continue
			}
			if _, exists := idx.publicHosts[nh]; !exists {
				idx.publicHosts[nh] = t.ServiceID
			}
		}
		if ns := normalizeHost(t.Slug); ns != "" {
			if _, exists := idx.slugs[ns]; !exists {
				idx.slugs[ns] = t
			}
		}
	}
	// Longer hostnames first so specific names win cleanly.
	sort.Slice(idx.internalHostEntries, func(i, j int) bool {
		if len(idx.internalHostEntries[i].host) != len(idx.internalHostEntries[j].host) {
			return len(idx.internalHostEntries[i].host) > len(idx.internalHostEntries[j].host)
		}
		return idx.internalHostEntries[i].host < idx.internalHostEntries[j].host
	})
	return idx
}

func (idx *refIndex) empty() bool {
	return len(idx.internalHosts) == 0 && len(idx.publicHosts) == 0 && len(idx.slugs) == 0
}

func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	h = strings.TrimSuffix(h, ".")
	return h
}

var (
	networkSchemes = map[string]bool{
		"http": true, "https": true, "ws": true, "wss": true,
		"grpc": true, "grpcs": true, "tcp": true,
		"postgres": true, "postgresql": true,
		"mysql": true, "mariadb": true,
		"redis": true, "rediss": true, "valkey": true, "valkeys": true,
		"mongodb": true, "mongodb+srv": true,
		"libsql": true, "amqp": true, "amqps": true,
		"nats": true, "clickhouse": true, "memcached": true,
	}
	urlStartRE = regexp.MustCompile(`(?i)(?:^|[^a-z0-9+.-])(?:jdbc:)?([a-z][a-z0-9+.-]{1,20})://`)
	dsnHostRE  = regexp.MustCompile(`(?i)(?:^|[\s;,])(?:host|server)\s*=\s*(?:'([^']+)'|"([^"]+)"|([^\s;]+))`)
)

func isNetworkScheme(scheme string) bool {
	if networkSchemes[scheme] {
		return true
	}
	base, _, ok := strings.Cut(scheme, "+")
	return ok && networkSchemes[base]
}

func isOriginAllowlistKey(key string) bool {
	u := strings.ToUpper(key)
	for _, tok := range []string{"CORS", "ALLOWED_ORIGIN", "ALLOW_ORIGIN", "TRUSTED_ORIGIN", "ORIGIN_ALLOWLIST"} {
		if strings.Contains(u, tok) {
			return true
		}
	}
	return false
}

func isHostKey(key string) bool {
	u := strings.ToUpper(key)
	if slices.Contains([]string{"HOST", "HOSTS", "HOSTNAME", "PGHOST", "SERVER"}, u) {
		return true
	}
	return strings.HasSuffix(u, "_HOST") || strings.HasSuffix(u, "_HOSTS") || strings.HasSuffix(u, "_HOSTNAME") || strings.HasSuffix(u, "_SERVER")
}

func isHostChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-'
}

func (idx *refIndex) matchValue(key, value string) map[string]string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	out := map[string]string{}
	add := func(targetID, kind string) {
		if targetID == "" {
			return
		}
		if cur, ok := out[targetID]; !ok || matchRank(kind) < matchRank(cur) {
			out[targetID] = kind
		}
	}
	allowPublic := !isOriginAllowlistKey(key)
	matchHost := func(h string, allowSlug bool) {
		h = normalizeHost(h)
		if h == "" {
			return
		}
		if tid, ok := idx.internalHosts[h]; ok {
			add(tid, RefMatchInternalHost)
			return
		}
		if allowPublic {
			if tid, ok := idx.publicHosts[h]; ok {
				add(tid, RefMatchPublicDomain)
				return
			}
		}
		if allowSlug {
			if t, ok := idx.slugs[h]; ok {
				add(t.ServiceID, RefMatchSlug)
			}
		}
	}

	// 1. Direct token-bounded scan for *.berth.internal hostnames (unambiguous everywhere).
	lower := strings.ToLower(value)
	if strings.Contains(lower, ".berth.internal") {
		for _, ent := range idx.internalHostEntries {
			pos := 0
			for {
				i := strings.Index(lower[pos:], ent.host)
				if i < 0 {
					break
				}
				start := pos + i
				end := start + len(ent.host)
				leftOK := start == 0 || (!isHostChar(lower[start-1]) && lower[start-1] != '.')
				rightOK := end == len(lower) || (!isHostChar(lower[end]) && lower[end] != '.')
				if leftOK && rightOK {
					add(ent.targetID, RefMatchInternalHost)
					break
				}
				pos = start + 1
			}
		}
	}

	// 2. Network URLs (including embedded URLs in CSV/JSON lists, +driver schemes, and jdbc: prefixes).
	if strings.Contains(value, "://") {
		matches := urlStartRE.FindAllStringSubmatchIndex(value, -1)
		for i, m := range matches {
			scheme := strings.ToLower(value[m[2]:m[3]])
			if !isNetworkScheme(scheme) {
				continue
			}
			authStart := m[1]
			limit := len(value)
			if i+1 < len(matches) && matches[i+1][0] < limit {
				limit = matches[i+1][0]
			}
			token := value[authStart:limit]
			if cut := strings.IndexAny(token, " \t\r\n\"'<>{}|\\"); cut >= 0 {
				token = token[:cut]
			}
			matchAuth := func(auth string) {
				if at := strings.LastIndexByte(auth, '@'); at >= 0 {
					auth = auth[at+1:]
				}
				for _, part := range strings.Split(auth, ",") {
					part = strings.TrimSpace(part)
					if !strings.HasPrefix(part, "[") {
						part = strings.TrimRight(part, "]")
					}
					if part == "" {
						continue
					}
					matchHost(stripPort(part), true)
				}
			}
			firstDelim := strings.IndexAny(token, "/?#;()")
			if firstDelim < 0 {
				matchAuth(token)
				continue
			}
			head := token[:firstDelim]
			matchAuth(head)
			// Raw unescaped passwords (e.g. postgres://user:p/ss?w#d@host:5432/db) can contain
			// '/', '?', '#', ';', '(', or ')' before '@'. When the prefix looks like user:pass
			// rather than an http(s)/ws(s) domain:port or already-authenticated authority, also
			// extract the authority after the next '@' before path/query.
			if strings.Contains(head, ":") && !isHTTPStyleHostOrAuth(scheme, head) {
				if relAt := strings.IndexByte(token[firstDelim+1:], '@'); relAt >= 0 {
					alt := token[firstDelim+1+relAt+1:]
					if cut := strings.IndexAny(alt, "/?#;()"); cut >= 0 {
						alt = alt[:cut]
					}
					matchAuth(alt)
				}
			}
		}
	}

	// 3. Key=Value DSNs (libpq host=..., ADO/SQL Server Server=...).
	if strings.Contains(value, "=") {
		for _, m := range dsnHostRE.FindAllStringSubmatch(value, -1) {
			raw := m[1]
			if raw == "" {
				raw = m[2]
			}
			if raw == "" {
				raw = m[3]
			}
			for _, part := range strings.Split(raw, ",") {
				matchHost(stripPort(part), true)
			}
		}
	}

	// 4. Bare host:port or comma-separated host:port list.
	if strings.Contains(value, ":") && !strings.Contains(value, "://") {
		for _, part := range strings.Split(value, ",") {
			part = strings.Trim(strings.TrimSpace(part), `"'`)
			h, pStr, err := net.SplitHostPort(part)
			if err != nil {
				continue
			}
			port, err := strconv.Atoi(pStr)
			if err != nil || port < 1 || port > 65535 {
				continue
			}
			nh := normalizeHost(h)
			if tid, ok := idx.internalHosts[nh]; ok {
				add(tid, RefMatchInternalHost)
				continue
			}
			if allowPublic {
				if tid, ok := idx.publicHosts[nh]; ok {
					add(tid, RefMatchPublicDomain)
					continue
				}
			}
			if t, ok := idx.slugs[nh]; ok && portMatchesTarget(port, t) {
				add(t.ServiceID, RefMatchSlug)
			}
		}
	}

	// 5. Explicit host-named variable keys (e.g. PGHOST=sluice-postgres-lax, MAGPIE_HOST=magpie-us).
	if isHostKey(key) {
		for _, part := range strings.Split(value, ",") {
			part = strings.Trim(strings.TrimSpace(part), `"'`)
			matchHost(stripPort(part), true)
		}
	}

	if len(out) == 0 {
		return nil
	}
	return out
}

func stripPort(hostPort string) string {
	hostPort = strings.TrimSpace(hostPort)
	if hostPort == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(hostPort); err == nil {
		return h
	}
	if strings.HasPrefix(hostPort, "[") && strings.HasSuffix(hostPort, "]") {
		return hostPort[1 : len(hostPort)-1]
	}
	return hostPort
}

func isHTTPStyleHostOrAuth(scheme, head string) bool {
	switch scheme {
	case "http", "https", "ws", "wss":
	default:
		return false
	}
	if strings.Contains(head, "@") {
		return true
	}
	h, pStr, err := net.SplitHostPort(head)
	if err != nil {
		return false
	}
	p, err := strconv.Atoi(pStr)
	return err == nil && p >= 1 && p <= 65535 && strings.Contains(h, ".")
}

func portMatchesTarget(port int, t ServiceRefTarget) bool {
	if t.Port == 0 {
		return false
	}
	if port == t.Port {
		return true
	}
	if t.IsDatabase && (port == databases.RedisReadPort || port == 6432) {
		return true
	}
	return false
}
