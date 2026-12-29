package core

import (
	"strings"
	"testing"
)

func TestPublicLogVariable(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		public     bool
	}{
		{"PORT", "8080", true}, {"REDIS_PORT", "6379", true}, {"PGPORT", "5432", true},
		{"HTTP_PORT", "0", true}, {"SERVER_PORT", "65535", true},
		{"PORT", "65536", true}, {"PORT", "", false}, {"PORT", "-1", false},
		{"PORT", "+8080", false}, {"PORT", "8080\n", false}, {"PORT", "private-value", false},
		{"PASSWORD", "8080", false}, {"API_TOKEN", "6379", false}, {"SECRET_PORT", "5432", false},
		{"PASSWORD", "123456", false}, {"PORT", "123456", false},
		{"NODE_ENV", "production", true}, {"NODE_ENV", "private-value", false},
		{"LOG_LEVEL", "INFO", true}, {"LOG_LEVEL", "private-value", false},
		{"SECRET", "production", false}, {"CUSTOM", "info", false},
		{"DATABASE_URL", "postgres://user:credential@localhost:5432/db", false},
	} {
		t.Run(tc.key+"/"+tc.value, func(t *testing.T) {
			if got := PublicLogVariable(tc.key, tc.value); got != tc.public {
				t.Fatalf("public = %v, want %v", got, tc.public)
			}
		})
	}
}

func TestLogShapeAndPathRules(t *testing.T) {
	for _, tc := range []struct {
		name, key, value string
		public           bool
	}{
		{"bool true", "FEATURE", "true", true}, {"bool mixed case", "FEATURE", "False", true},
		{"bool yes", "X", "YES", true}, {"bool off under secret name", "API_TOKEN", "off", true},
		{"bool-like word", "X", "truely", false}, {"bool with space", "X", "true ", false},
		{"5 digits", "RETRIES", "99999", true}, {"5 digits under secret name", "PASSWORD", "99999", false}, {"1 digit", "X", "0", true},
		{"6 digits", "PASSWORD", "123456", false}, {"signed int", "X", "-12", false}, {"mixed digits", "X", "12a4", false},
		{"path under _DIR", "FLOWISE_DATA_DIR", "/home/node/.flowise", true},
		{"path under _PATH", "DB_PATH", "/data/db-1/app_v2.sqlite", true},
		{"path under _FILE", "CONFIG_FILE", "/run/conf/app.yaml", true}, {"path under secret-named _FILE", "SECRET_FILE", "/run/secrets/token", false},
		{"path under HOME", "HOME", "/root", true}, {"path under PWD", "PWD", "/app", true},
		{"path under TMPDIR", "TMPDIR", "/tmp", true},
		{"path under _ROOT, _HOME, _FOLDER, _LOCATION", "APP_ROOT", "/srv/app", true},
		{"path under _HOME", "JAVA_HOME", "/opt/java", true}, {"path under _FOLDER", "UP_FOLDER", "/up", true},
		{"_LOCATION is not a path name", "DATA_LOCATION", "/d", false},
		{"path under _DIRECTORY", "DATA_DIRECTORY", "/data/app", true},
		{"path under DATA_DIR", "DATA_DIR", "/data/app", true},
		{"hook path is a secret name", "WEBHOOK_PATH", "/hooks/x", false},
		{"signing dir is a secret name", "SIGNING_DIR", "/data/app", false},
		{"PWD is exempt from the PWD marker", "PWD", "/app/src", true},
		{"OLDPWD is not", "OLDPWD", "/app/src", false},
		{"segment of 64 bytes", "DATA_DIR", "/" + strings.Repeat("a", 64), true},
		{"segment of 80 random characters", "DATA_DIR", "/" + strings.Repeat("aB3x", 20), false},
		{"digits only path", "DATA_DIR", "/123/4-5", false},
		{"PIN 4821", "PIN", "4821", false}, {"PIN under another name", "ADMIN_PIN", "4821", false},
		{"RETRIES 3", "RETRIES", "3", true}, {"ADMIN_USER true", "ADMIN_USER", "true", true},
		{"CODE marker", "ZIP_CODE", "12345", false}, {"OTP marker", "OTP", "123456", false},
		{"path under a non-path key", "API_KEY", "/home/node/.flowise", false},
		{"path under key that only contains DIR", "DIRECTORY", "/x/y", false},
		{"lowercase key", "data_dir", "/x/y", false},
		{"relative path", "DATA_DIR", "data/x", false}, {"root only", "DATA_DIR", "/", false},
		{"trailing slash", "DATA_DIR", "/data/", false}, {"double slash", "DATA_DIR", "/data//x", false},
		{"dot dot", "DATA_DIR", "/data/../x", false},
		{"base64-looking secret under path key", "KEY_FILE", "/Zm9vYmFy+bGFyZ2U=", false},
		{"base64 with slashes under path key", "TOKEN_PATH", "/a1B2c3/d4E5f6==", false},
		{"space in path", "DATA_DIR", "/my data", false}, {"url", "DATA_DIR", "http://x/y", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := PublicLogVariable(tc.key, tc.value); got != tc.public {
				t.Fatalf("PublicLogVariable(%q, %q) = %v, want %v", tc.key, tc.value, got, tc.public)
			}
		})
	}
}

// Booleans are public under any name; connection metadata and run modes are public under names
// without a secret marker; everything else keeps its rule.
func TestLogBooleansAndConnectionMetadata(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		public     bool
	}{
		{"DB_PASSWORD", "true", true}, {"API_TOKEN", "No", true}, {"SECRET", "OFF", true},
		{"DB_PASSWORD", "truely", false}, {"API_TOKEN", "12", false},
		{"POSTGRES_DB", "dawarich", true}, {"DATABASE_USERNAME", "postgres", true}, {"DB_USER", "postgres", true},
		{"MYSQL_DATABASE", "app", true}, {"APP_DB_NAME", "app", true}, {"DB_HOST", "db.internal", true},
		{"REDIS_HOSTNAME", "cache", true}, {"DB_PORT", "5432", true}, {"DB_PORT", "not-a-port", false},
		{"DB_PORT", "700000", false}, {"FOO_SCHEME", "https", true}, {"FOO_PROTOCOL", "https", true},
		{"OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf", true}, {"OTEL_EXPORTER_OTLP_PROTOCOL", "secret-val", false},
		{"RAILS_ENV", "production", true}, {"APP_ENV", "staging", true},
		{"ENV", "prod", true}, {"ENVIRONMENT", "prod", true}, {"PHP_ENV", "dev", true}, {"FLASK_ENV", "test", true},
		{"DJANGO_ENV", "local", true}, {"NODE_ENV", "staging", true}, {"MY_ENV", "live", true},
		{"EXTRA_ENV", "SECRET=hunter2", false}, {"APP_ENV", "private-secret-value", false},
		{"db_user", "postgres", true},
		// credentials stuffed into connection-metadata keys must never be exempted
		{"REDIS_HOST", "redis://:s3cr3t@redis:6379", false},
		{"ELASTICSEARCH_HOST", "https://elastic:myPass@es:9200", false},
		{"SMTP_USER", "user:pass", false},
		{"SMTP_USER", "AKIAIOSFODNN7EXAMPLE", false},
		{"SMTP_USER", "AbCdEfGh12345678", false},
		{"MONGO_DATABASE", "mongodb://admin:s3cr3t@host/db", false},
		{"DB_HOST", "db.internal:5432", true}, {"DB_HOST", "[::1]:5432", true},
		// exact bare names: PROTOCOL and SCHEME count, HOST, USER and DB do not
		{"PROTOCOL", "https", true}, {"SCHEME", "https", true},
		{"HOST", "db.internal", false}, {"USER", "postgres", false}, {"DB", "dawarich", false},
		// a secret marker wins (lowercase pwd is also a secret marker; only POSIX PWD is exempt)
		{"pwd", "12345", false}, {"pwd", "secret", false},
		{"WEBHOOK_HOST", "hooks.example.com", false}, {"DB_PASSWORD_HOST", "x", false}, {"API_KEY_USER", "x", false},
		{"SESSION_ENV", "prod", false}, {"DATABASE_URL", "postgres://u:p@h/db", false},
		// a database name is connection metadata; a general _NAME suffix is not
		{"DATABASE_NAME", "dawarich", true}, {"APP_DATABASE_NAME", "dawarich", true}, {"APP_NAME", "x", false},
		// other suffixes and lookalikes stay private
		{"DB_USERS", "x", false}, {"ENVIRONMENT_FILE", "x", false},
	} {
		if got := PublicLogVariable(tc.key, tc.value); got != tc.public {
			t.Errorf("PublicLogVariable(%q, %q) = %v, want %v", tc.key, tc.value, got, tc.public)
		}
	}
}

func TestLogTokenFits(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, last   byte
		before, after int
		fits          bool
	}{
		{"edges", 'a', 'n', -1, -1, true}, {"space around", 'a', 'n', ' ', ' ', true},
		{"equals before", 'a', 'n', '=', '"', true}, {"letter after", 'a', 'n', ' ', 'i', false},
		{"digit before", 'a', 'n', '1', ' ', false}, {"underscore after", 'a', 'n', ' ', '_', false},
		{"hyphen after is a boundary", 'a', 'n', '/', '-', true},
		{"non-word edge cannot be embedded", '-', 'x', 'a', ' ', true},
		{"non-word last edge", 'a', '=', ' ', 'z', true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LogTokenFits(tc.first, tc.last, tc.before, tc.after); got != tc.fits {
				t.Fatalf("got %v want %v", got, tc.fits)
			}
		})
	}
	if !LogTokenOnly("1234567") || LogTokenOnly("12345678") {
		t.Fatal("token threshold is 8")
	}
}

func TestLogSecretName(t *testing.T) {
	for name, want := range map[string]bool{
		"DB_PASSWORD": true, "db_pass": true, "PWD": false, "pwd": true, "OLDPWD": true, "MY_PWD": true,
		"API_KEY": true, "AUTH_HEADER": true, "CREDENTIALS": true, "PRIVATE_ID": true, "SALT": true,
		"PIN": true, "OTP_SEED": true, "ZIP_CODE": true, "WEBHOOK": true, "SIGNING": true,
		"SESSION_ID": true, "COOKIE": true, "HASH": true, "TLS_CERT": true, "SENTRY_DSN": true,
		"DATABASE_URL": true, "REDIS_URI": true, "CONN_STR": true, "SECRET": true, "TOKEN": true,
		"ADMIN_USER": false, "RETRIES": false, "DATA_DIR": false, "HOME": false, "LOG_LEVEL": false,
	} {
		if got := LogSecretName(name); got != want {
			t.Errorf("LogSecretName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestLogRelaxedValues(t *testing.T) {
	env := map[string]string{
		"ADMIN_USER": "admin", "DB_PASSWORD": "hunter2", "OTHER": "hunter2", "LONG": "admin-long-value",
		"ROOT_PASSWORD": "admin2", "SHARED": "admin2", "EMPTY": "",
	}
	got := LogRelaxedValues(env)
	if len(got) != 1 || !got["admin"] {
		t.Fatalf("got %v, want only admin (hunter2 and admin2 are shared with a secret name)", got)
	}
	strict, tok := SplitLogValues([]string{"admin", "hunter2", "unknown"}, env)
	if len(tok) != 1 || tok[0] != "admin" || len(strict) != 2 {
		t.Fatalf("strict %q tokenOnly %q", strict, tok)
	}
}

func TestStopGraceDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		svc  Service
		want int
	}{
		{"no volume", Service{}, 10},
		{"volume", Service{Volumes: []Volume{{Name: "d", MountPath: "/d"}}}, 30},
		{"explicit with volume", Service{StopGrace: 7, Volumes: []Volume{{Name: "d", MountPath: "/d"}}}, 7},
		{"explicit without volume", Service{StopGrace: 90}, 90},
	} {
		s := tc.svc
		s.Defaults()
		if s.StopGrace != tc.want {
			t.Errorf("%s: StopGrace = %d, want %d", tc.name, s.StopGrace, tc.want)
		}
	}
}

func TestValidateServiceFileAndOverlap(t *testing.T) {
	if err := ValidateServiceFile("/etc/app.conf", 0o444, 0, 0, -1); err == nil {
		t.Fatal("negative size must fail")
	}
	if !PathsOverlap("/data", "/data") || !PathsOverlap("/data/a", "/data") || !PathsOverlap("/data", "/data/a") {
		t.Fatal("PathsOverlap must match both directions")
	}
	if PathsOverlap("/data", "/data2") || PathsOverlap("/data2", "/data") {
		t.Fatal("PathsOverlap matched sibling prefix")
	}
}

func TestPublicHostnameOrderIndependentAndSkipsWildcard(t *testing.T) {
	svc := &Service{ID: "svc_1", Public: true}
	t1 := Deployment{}.CreatedAt.Add(1)
	t2 := t1.Add(1)
	t3 := t2.Add(1)
	domsByCreated := []Domain{
		{ID: "dom_1", ServiceID: "svc_1", EnvironmentID: "env_1", Hostname: "z-app.example.com", Generated: false, CreatedAt: t1},
		{ID: "dom_2", ServiceID: "svc_1", EnvironmentID: "env_1", Hostname: "a-alias.example.com", Generated: false, CreatedAt: t2},
		{ID: "dom_3", ServiceID: "svc_1", EnvironmentID: "env_1", Hostname: "*.example.com", Generated: false, CreatedAt: t3},
	}
	domsByHostname := []Domain{domsByCreated[2], domsByCreated[1], domsByCreated[0]}
	if got := PublicHostname(svc, "env_1", domsByCreated); got != "z-app.example.com" {
		t.Fatalf("created order: got %q, want z-app.example.com", got)
	}
	if got := PublicHostname(svc, "env_1", domsByHostname); got != "z-app.example.com" {
		t.Fatalf("hostname order: got %q, want z-app.example.com", got)
	}
	// Wildcard created earliest must not shadow a concrete custom or generated domain.
	wildFirst := []Domain{
		{ID: "dom_w", ServiceID: "svc_1", EnvironmentID: "env_1", Hostname: "*.example.com", Generated: false, CreatedAt: t1},
		{ID: "dom_g", ServiceID: "svc_1", EnvironmentID: "env_1", Hostname: "app.berth.app", Generated: true, CreatedAt: t2},
	}
	if got := PublicHostname(svc, "env_1", wildFirst); got != "app.berth.app" {
		t.Fatalf("wildcard first: got %q, want app.berth.app", got)
	}
}

func TestLogRedactionZeroAllocs(t *testing.T) {
	if allocs := testing.AllocsPerRun(100, func() {
		_ = LogSecretName("DATABASE_URL")
		_ = LogSecretName("db_password")
		_ = LogSecretName("REDIS_HOST")
		_ = PublicLogVariable("DATA_DIR", "/home/node/.flowise")
		_ = PublicLogVariable("DB_HOST", "db.internal:5432")
		_ = PublicLogVariable("NODE_ENV", "production")
		_ = PublicLogVariable("db_user", "postgres")
		_ = PublicLogVariable("FEATURE_FLAG", "TRUE")
	}); allocs != 0 {
		t.Fatalf("expected 0 allocs on ASCII log classification hot paths, got %.1f", allocs)
	}
}
