package backup

import (
	"strings"
	"testing"
)

func TestPlanNeverPutsSecretsInArgv(t *testing.T) {
	cases := map[string]map[string]string{
		"postgres": {"PGUSER": "app", "PGPASSWORD": "pw-postgres-123", "PGDATABASE": "app"},
		"mysql":    {"MYSQL_PWD": "pw-mysql-123", "BERTH_DB_USER": "root", "BERTH_DB_NAME": "app"},
		"redis":    {"REDISCLI_AUTH": "pw-redis-123"},
		"mongodb":  {"BERTH_DB_USER": "root", "BERTH_DB_PASSWORD": "pw-mongo-123"},
	}
	for kind, env := range cases {
		p, err := Plan(kind, env)
		if err != nil {
			t.Fatal(err)
		}
		argv := strings.Join(p.argv, " ")
		if strings.Contains(argv, "pw-") {
			t.Errorf("%s: secret in argv: %s", kind, argv)
		}
		carried := false
		for _, v := range p.env {
			carried = carried || strings.HasPrefix(v, "pw-")
		}
		carried = carried || strings.Contains(string(p.file), "pw-mongo-123")
		if !carried {
			t.Errorf("%s: the password reaches the tool neither by env nor by file", kind)
		}
		if len(p.secrets) == 0 {
			t.Errorf("%s: nothing to redact", kind)
		}
	}
	if p, _ := Plan("mysql", cases["mysql"]); p.argv[len(p.argv)-2] != "--" || p.argv[len(p.argv)-1] != "app" {
		t.Errorf("mysql positionals must follow --: %v", p.argv)
	}
	if _, err := Plan("mysql", map[string]string{"BERTH_DB_NAME": "--all-databases"}); err == nil {
		t.Error("option-looking database name accepted")
	}
	if _, err := Plan("mysql", map[string]string{"BERTH_DB_NAME": "a;rm -rf /"}); err == nil {
		t.Error("odd database name accepted")
	}
	if _, err := Plan("oracle", nil); err == nil {
		t.Error("unknown kind accepted")
	}
}

func TestValidateKey(t *testing.T) {
	for key, ok := range map[string]bool{
		"org_x/svc_y/2026-10-26T03:00:00Z.sql.gz":         true,
		"backups/org_x/svc_y/2026-10-26T03:00:00Z.rdb.gz": true,
		"/abs":                    false,
		"a/../b":                  false,
		"a//b":                    false,
		"a b":                     false,
		"":                        false,
		"a\nb":                    false,
		strings.Repeat("a", 1025): false,
	} {
		if got := ValidateKey(key) == nil; got != ok {
			t.Errorf("ValidateKey(%q) = %v", key, got)
		}
	}
}
