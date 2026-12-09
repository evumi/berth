package core

import (
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// PublicLogVariable recognizes ordinary diagnostic settings by both name and value.
// Unknown variables remain private. Boolean words are public under any name (two possible
// values carry no secret). Integers of at most 5 digits, clean paths under location-like names
// and the values of connection-metadata and run-mode names (LogConnectionName) are public too,
// but never under a secret-looking name (LogSecretMarkers, log_redaction.go);
// a value that another, non-public variable also holds is still redacted through that variable.
// This affects log matching only, not variable storage, reveal APIs or build secret mounts.
func PublicLogVariable(key, value string) bool {
	if LogShapePublicFor(key, value) || LogPathPublic(key, value) || LogConnectionName(key) {
		return true
	}
	switch key {
	case "PORT", "APP_PORT", "HTTP_PORT", "HTTPS_PORT", "SERVER_PORT", "TCP_PORT", "UDP_PORT",
		"METRICS_PORT", "HEALTH_PORT", "DB_PORT", "DATABASE_PORT", "POSTGRES_PORT", "PGPORT",
		"MYSQL_PORT", "REDIS_PORT", "MONGO_PORT", "MONGODB_PORT":
		if len(value) == 0 || len(value) > 5 {
			return false
		}
		for _, c := range value {
			if c < '0' || c > '9' {
				return false
			}
		}
		port, err := strconv.Atoi(value)
		return err == nil && port <= 65535
	case "NODE_ENV":
		switch value {
		case "production", "development", "test":
			return true
		}
	case "LOG_LEVEL", "OTEL_LOG_LEVEL":
		switch strings.ToLower(value) {
		case "trace", "debug", "info", "warn", "warning", "error", "fatal", "panic", "silent", "off":
			return true
		}
	case "OTEL_EXPORTER_OTLP_PROTOCOL":
		switch value {
		case "http/protobuf", "http/json", "grpc":
			return true
		}
	case "OTEL_TRACES_EXPORTER", "OTEL_METRICS_EXPORTER", "OTEL_LOGS_EXPORTER":
		switch value {
		case "otlp", "none", "console":
			return true
		}
	case "OTEL_TRACES_SAMPLER":
		switch value {
		case "always_on", "always_off", "traceidratio", "parentbased_always_on", "parentbased_always_off", "parentbased_traceidratio":
			return true
		}
	case "OTEL_TRACES_SAMPLER_ARG":
		if f, err := strconv.ParseFloat(value, 64); err == nil && f >= 0 && f <= 1 {
			return true
		}
	case "OTEL_EXPORTER_OTLP_ENDPOINT":
		// Only plain http(s)://host[:port] (or Berth's /v1/otel bridge path) without credentials,
		// query parameters, fragments, or arbitrary path tokens that might embed API keys.
		u, err := url.Parse(value)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Opaque != "" {
			return false
		}
		if u.RawQuery != "" || u.Fragment != "" || u.RawFragment != "" {
			return false
		}
		return u.Path == "" || u.Path == "/" || u.Path == "/v1/otel"
	case "OTEL_SERVICE_NAME":
		// Strictly bounded printable service identifier (no secrets or delimiter injection).
		return len(value) > 0 && len(value) <= 128 &&
			!strings.ContainsAny(value, ",=\r\n\t ") &&
			!strings.ContainsFunc(value, unicode.IsControl) &&
			!strings.Contains(strings.ToLower(value), "botel_")
	}
	return false
}
