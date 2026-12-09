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
func LogSecretName(key string) bool {
	k := strings.ToUpper(key)
	for _, m := range LogSecretMarkers {
		if m == "PWD" && k == "PWD" {
			continue
		}
		if strings.Contains(k, m) {
			return true
		}
	}
	return false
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

// LogShapePublic reports values that cannot be secrets by their shape: the boolean words in
// any case and decimal integers of at most 5 digits. Booleans are exempt under any name, integers
// only under names without a secret marker (PublicLogVariable); a redactor, which sees no
// names, does not use this.
func LogShapePublic(value string) bool {
	return LogBoolean(value) || logSmallInt(value)
}

// LogBoolean reports the boolean words true/false/yes/no/on/off in any case.
func LogBoolean(value string) bool {
	switch strings.ToLower(value) {
	case "true", "false", "yes", "no", "on", "off":
		return true
	}
	return false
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
	for _, seg := range strings.Split(v[1:], "/") {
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
	}
	return letter
}

// LogPathPublic reports a clean absolute path under a location-like variable name that has no
// secret marker. The name is required: a base64 secret can start with "/".
func LogPathPublic(key, value string) bool {
	return logPathKey(key) && !LogSecretName(key) && logCleanPath(value)
}

// LogShapePublicFor is LogShapePublic for a named variable: booleans are exempt under any name,
// integers only under names without a secret marker.
func LogShapePublicFor(key, value string) bool {
	return LogBoolean(value) || (!LogSecretName(key) && logSmallInt(value))
}

// LogConnectionName reports names whose values are connection metadata or a run mode, not
// credentials: user, database, host, port, scheme and protocol suffixes, and the usual
// environment-name variables. Names with a secret marker (WEBHOOK_HOST) never qualify. The bare
// names PROTOCOL, SCHEME and DATABASE_NAME count; bare HOST, USER and DB do not (too generic to
// vouch for), nor does a general _NAME suffix.
func LogConnectionName(key string) bool {
	if LogSecretName(key) {
		return false
	}
	k := strings.ToUpper(key)
	switch k {
	case "ENV", "ENVIRONMENT", "NODE_ENV", "RAILS_ENV", "APP_ENV", "PHP_ENV", "FLASK_ENV", "DJANGO_ENV",
		"PROTOCOL", "SCHEME", "DATABASE_NAME":
		return true
	}
	for _, suf := range []string{"_USER", "_USERNAME", "_DB", "_DATABASE", "_DB_NAME", "_DATABASE_NAME", "_HOST", "_HOSTNAME",
		"_PORT", "_SCHEME", "_PROTOCOL", "_ENV"} {
		if strings.HasSuffix(k, suf) {
			return true
		}
	}
	return false
}
