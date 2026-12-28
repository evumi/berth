package core

import "strings"

// LogTokenMaxLen: the plain form of a private value shorter than this, held only by variables
// whose names carry no secret marker (LogRelaxedValues), is redacted as a whole token, never
// inside a longer run of word characters. Every encoded form (base64, URL) of every value, and
// every value under a secret-looking name, is matched as a plain substring. Both redactors
// (internal/agent/redact, internal/panel/deploy) and PublicLogVariable use these definitions.
const LogTokenMaxLen = 8

// LogTokenOnly reports whether a value is short enough for the whole-token rule.
func LogTokenOnly(value string) bool { return len(value) < LogTokenMaxLen }

// LogSecretMarkers are the name fragments (upper case) that make a variable's value never
// relaxed: no shape or path exemption and no whole-token rule. A name that contains one is
// redacted by plain substring matching of every form. "PWD" is a marker except as the exact name
// PWD (the working directory); see LogSecretName.
var LogSecretMarkers = []string{
	"PASS", "PWD", "SECRET", "TOKEN", "KEY", "AUTH", "CRED", "PRIVATE", "SALT", "PIN", "OTP",
	"CODE", "HOOK", "SIGN", "SESSION", "COOKIE", "HASH", "CERT", "DSN", "URL", "URI", "CONN",
}

// LogSecretName reports whether the variable name looks like it holds a secret.
// Exact uppercase "PWD" (POSIX working directory) is not a secret marker; lowercase "pwd" is.
func LogSecretName(key string) bool {
	hasLower := false
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 0x80 {
			return logSecretNameUnicode(key)
		}
		if c >= 'a' && c <= 'z' {
			hasLower = true
		}
	}
	if !hasLower {
		for _, m := range LogSecretMarkers {
			if m == "PWD" && key == "PWD" {
				continue
			}
			if strings.Contains(key, m) {
				return true
			}
		}
		return false
	}
	for _, m := range LogSecretMarkers {
		if containsASCIIUpper(key, m) {
			return true
		}
	}
	return false
}

func logSecretNameUnicode(key string) bool {
	k := strings.ToUpper(key)
	for _, m := range LogSecretMarkers {
		if m == "PWD" && key == "PWD" {
			continue
		}
		if strings.Contains(k, m) {
			return true
		}
	}
	return false
}

// containsASCIIUpper reports whether ASCII string s contains ASCII-uppercase needle
// case-insensitively without allocating.
func containsASCIIUpper(s, needle string) bool {
	n := len(needle)
	if n == 0 {
		return true
	}
	limit := len(s) - n
	if limit < 0 {
		return false
	}
	first := needle[0]
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c != first {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			sc := s[i+j]
			if sc >= 'a' && sc <= 'z' {
				sc -= 'a' - 'A'
			}
			if sc != needle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func hasSuffixASCIIUpper(s, upperSuffix string) bool {
	if len(s) < len(upperSuffix) {
		return false
	}
	off := len(s) - len(upperSuffix)
	for i := 0; i < len(upperSuffix); i++ {
		c := s[off+i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c != upperSuffix[i] {
			return false
		}
	}
	return true
}

func equalASCIIUpper(s, upper string) bool {
	if len(s) != len(upper) {
		return false
	}
	for i := 0; i < len(upper); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c != upper[i] {
			return false
		}
	}
	return true
}

// LogRelaxedValues returns the values of env that get the whole-token rule: short (LogTokenOnly),
// held only by variables without a secret marker. A value that any secret-named variable also
// holds is not in the set.
func LogRelaxedValues(env map[string]string) map[string]bool {
	out := map[string]bool{}
	strict := map[string]bool{}
	for k, v := range env {
		if v == "" {
			continue
		}
		if LogSecretName(k) || !LogTokenOnly(v) {
			strict[v] = true
		} else {
			out[v] = true
		}
	}
	for v := range strict {
		delete(out, v)
	}
	return out
}

// SplitLogValues splits values into those matched everywhere and those that only match as a
// whole token, judged by what env says about them. A value env does not hold is strict.
func SplitLogValues(values []string, env map[string]string) (strict, tokenOnly []string) {
	relaxed := LogRelaxedValues(env)
	for _, v := range values {
		if relaxed[v] {
			tokenOnly = append(tokenOnly, v)
		} else {
			strict = append(strict, v)
		}
	}
	return strict, tokenOnly
}

// LogWordByte is a byte of the token alphabet [A-Za-z0-9_].
func LogWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

// LogTokenFits reports whether a match whose first and last bytes are first and last is not
// embedded in a longer run of word bytes. before and after are the neighbouring bytes, or -1
// at the edge of the text. An edge that is not a word byte (a pattern like "-x") cannot be
// embedded on that side.
func LogTokenFits(first, last byte, before, after int) bool {
	if LogWordByte(first) && before >= 0 && LogWordByte(byte(before)) {
		return false
	}
	if LogWordByte(last) && after >= 0 && LogWordByte(byte(after)) {
		return false
	}
	return true
}

// LogBoolean reports the boolean words true/false/yes/no/on/off in any case.
func LogBoolean(value string) bool {
	switch len(value) {
	case 2:
		return strings.EqualFold(value, "no") || strings.EqualFold(value, "on")
	case 3:
		return strings.EqualFold(value, "yes") || strings.EqualFold(value, "off")
	case 4:
		return strings.EqualFold(value, "true")
	case 5:
		return strings.EqualFold(value, "false")
	default:
		return false
	}
}

func logSmallInt(value string) bool {
	if len(value) == 0 || len(value) > 5 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

// logPathKey: names whose values are filesystem locations. _LOCATION, _URL and the like are not.
func logPathKey(key string) bool {
	switch key {
	case "HOME", "PWD", "TMPDIR":
		return true
	}
	for _, suf := range []string{"_DIR", "_DIRECTORY", "_FOLDER", "_HOME", "_ROOT", "_PATH", "_FILE"} {
		if strings.HasSuffix(key, suf) {
			return true
		}
	}
	return false
}

// logCleanPath: absolute, every segment 1..64 bytes of [A-Za-z0-9._-], no dot segments, and at
// least one segment with a letter (a path made of digits or dashes only is not a location).
func logCleanPath(v string) bool {
	if len(v) < 2 || v[0] != '/' {
		return false
	}
	letter := false
	rest := v[1:]
	for {
		idx := strings.IndexByte(rest, '/')
		var seg string
		if idx >= 0 {
			seg = rest[:idx]
			rest = rest[idx+1:]
		} else {
			seg = rest
		}
		if seg == "" || seg == "." || seg == ".." || len(seg) > 64 {
			return false
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			isLetter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
			if !(isLetter || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
				return false
			}
			letter = letter || isLetter
		}
		if idx < 0 {
			break
		}
	}
	return letter
}

// LogPathPublic reports a clean absolute path under a location-like variable name that has no
// secret marker. The name is required: a base64 secret can start with "/".
func LogPathPublic(key, value string) bool {
	return logPathKey(key) && !LogSecretName(key) && logCleanPath(value)
}

// LogShapePublicFor reports values exempt by shape for a named variable: booleans are exempt
// under any name, integers of at most 5 digits only under names without a secret marker.
func LogShapePublicFor(key, value string) bool {
	return LogBoolean(value) || (!LogSecretName(key) && logSmallInt(value))
}

// LogConnectionPublic reports non-secret connection metadata or run-mode values under names
// without a secret marker. Both the name and the value's shape must qualify, so a credential
// or URL stuffed into a metadata key (e.g. REDIS_HOST=redis://:secret@host, SMTP_USER=user:pass)
// stays private. Bare HOST, USER and DB do not qualify, nor does a general _NAME suffix.
func LogConnectionPublic(key, value string) bool {
	if value == "" || LogSecretName(key) {
		return false
	}
	return logConnectionPublicKnownNonSecret(key, value)
}

func logConnectionPublicKnownNonSecret(key, value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] >= 0x80 {
			return logConnectionPublicUpper(strings.ToUpper(key), value)
		}
	}
	switch {
	case equalASCIIUpper(key, "ENV") || equalASCIIUpper(key, "ENVIRONMENT") || hasSuffixASCIIUpper(key, "_ENV"):
		return logRunMode(value)
	case equalASCIIUpper(key, "PROTOCOL") || equalASCIIUpper(key, "SCHEME") ||
		hasSuffixASCIIUpper(key, "_PROTOCOL") || hasSuffixASCIIUpper(key, "_SCHEME"):
		return logProtocol(value)
	case hasSuffixASCIIUpper(key, "_PORT"):
		return logPort(value)
	case hasSuffixASCIIUpper(key, "_HOST") || hasSuffixASCIIUpper(key, "_HOSTNAME"):
		return logHostname(value)
	case equalASCIIUpper(key, "DATABASE_NAME") || hasSuffixASCIIUpper(key, "_USER") || hasSuffixASCIIUpper(key, "_USERNAME") ||
		hasSuffixASCIIUpper(key, "_DB") || hasSuffixASCIIUpper(key, "_DATABASE") ||
		hasSuffixASCIIUpper(key, "_DB_NAME") || hasSuffixASCIIUpper(key, "_DATABASE_NAME"):
		return logIdentifier(value)
	}
	return false
}

func logConnectionPublicUpper(k, value string) bool {
	switch {
	case k == "ENV" || k == "ENVIRONMENT" || strings.HasSuffix(k, "_ENV"):
		return logRunMode(value)
	case k == "PROTOCOL" || k == "SCHEME" || strings.HasSuffix(k, "_PROTOCOL") || strings.HasSuffix(k, "_SCHEME"):
		return logProtocol(value)
	case strings.HasSuffix(k, "_PORT"):
		return logPort(value)
	case strings.HasSuffix(k, "_HOST") || strings.HasSuffix(k, "_HOSTNAME"):
		return logHostname(value)
	case k == "DATABASE_NAME" || strings.HasSuffix(k, "_USER") || strings.HasSuffix(k, "_USERNAME") ||
		strings.HasSuffix(k, "_DB") || strings.HasSuffix(k, "_DATABASE") ||
		strings.HasSuffix(k, "_DB_NAME") || strings.HasSuffix(k, "_DATABASE_NAME"):
		return logIdentifier(value)
	}
	return false
}

func logPort(v string) bool {
	if len(v) == 0 || len(v) > 5 {
		return false
	}
	n := 0
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
		n = n*10 + int(v[i]-'0')
	}
	return n <= 65535
}

func logRunMode(v string) bool {
	switch strings.ToLower(v) {
	case "production", "prod", "development", "dev", "staging", "stage",
		"test", "testing", "local", "preview", "qa", "uat", "sandbox",
		"ci", "debug", "release", "demo", "live":
		return true
	}
	return false
}

func logProtocol(v string) bool {
	switch strings.ToLower(v) {
	case "http", "https", "ws", "wss", "tcp", "udp", "tls", "ssl", "grpc", "grpcs",
		"h2", "h2c", "http/protobuf", "http/json", "postgres", "postgresql", "mysql",
		"redis", "rediss", "mongodb", "amqp", "amqps", "smtp", "smtps", "imap", "imaps",
		"ldap", "ldaps", "s3", "ftp", "sftp", "ssh", "mqtt", "mqtts", "unix":
		return true
	}
	return false
}

// logHostname matches a clean DNS hostname or IP literal with an optional :port, rejecting URLs,
// userinfo (@), paths, queries, whitespace and control characters.
func logHostname(v string) bool {
	if len(v) == 0 || len(v) > 253 {
		return false
	}
	host := v
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end <= 1 {
			return false
		}
		rest := host[end+1:]
		if rest != "" {
			if rest[0] != ':' || !logPort(rest[1:]) {
				return false
			}
		}
		inner := host[1:end]
		for i := 0; i < len(inner); i++ {
			c := inner[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') || c == ':' || c == '.') {
				return false
			}
		}
		return true
	}
	if idx := strings.LastIndexByte(host, ':'); idx >= 0 {
		if !logPort(host[idx+1:]) {
			return false
		}
		host = host[:idx]
		if host == "" {
			return false
		}
	}
	rest := host
	for {
		idx := strings.IndexByte(rest, '.')
		var label string
		if idx >= 0 {
			label = rest[:idx]
			rest = rest[idx+1:]
		} else {
			label = rest
		}
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
			if !ok {
				return false
			}
		}
		if idx < 0 {
			break
		}
	}
	return true
}

// logIdentifier matches a simple user or database identifier (no URLs, colons, @, slashes,
// whitespace, or known API-key shapes).
func logIdentifier(v string) bool {
	if len(v) == 0 || len(v) > 64 {
		return false
	}
	low := strings.ToLower(v)
	for _, pref := range []string{"akia", "asia", "sk_", "pk_", "ghp_", "gho_", "ghu_", "ghs_", "glpat-", "xox", "botel_"} {
		if strings.HasPrefix(low, pref) {
			return false
		}
	}
	hasUpper, hasLower, hasDigit := false, false, false
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		case c == '.' || c == '_' || c == '-':
		default:
			return false
		}
	}
	// A long mixed-case alphanumeric string looks like a generated credential, not a username/db.
	if len(v) >= 16 && hasUpper && hasLower && hasDigit {
		return false
	}
	return true
}
