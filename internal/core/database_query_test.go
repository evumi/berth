package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDatabaseQueryValidation(t *testing.T) {
	for _, tc := range []struct {
		sql       string
		write, ok bool
	}{
		{"WITH x AS (SELECT 1) SELECT * INTO stolen FROM x", true, false},
		{"SELECT * FROM t WHERE a = 1 AND (b = 2 OR c = 3)", false, true},
		{"SELECT * FROM (SELECT id FROM t) s JOIN u ON (u.id = s.id) WHERE NOT (s.id IN (1, 2))", false, true},
		{"SELECT CASE WHEN (a > 1) THEN (a) ELSE (0) END FROM t UNION ALL (SELECT 1)", false, true},
		{"SELECT * FROM t WHERE a = 1 AND evil(b)", false, false},
		{"SELECT * FROM t WHERE x.and(1)", false, false},
		{"SELECT now(), date_trunc('day', now()), jsonb_build_object('a', 1), row_number() OVER () FROM t", false, true},
		{"SELECT extract(year FROM now()), array(SELECT 1), position('a' IN 'cat') FROM t", false, true},
		{"SELECT ifnull(NULL, 1), date_format(now(), '%Y'), group_concat(x) FROM t", false, true},
		{"SELECT evil(2)", false, false},
		{"SELECT 1 INTO stolen", true, false},
		{"WITH x AS (SELECT 1) SELECT * FROM x", true, true},
		{"WITH x AS (DELETE FROM users RETURNING *) SELECT * FROM x", false, false}, {"SELECT 1", false, true}, {"SELECT 'a;b'", false, true}, {"SELECT count(*) FROM things;", false, true}, {"WITH x AS (SELECT 1) SELECT * FROM x", false, true},
		{"SELECT 1; DELETE FROM users", true, false}, {"SELECT 1; COMMIT", false, false}, {"SET transaction_read_only=off", false, false}, {"SELECT set_config('transaction_read_only','off',false)", false, false}, {"SELECT evil()", false, false}, {"SELECT public.count(*) FROM x", false, false}, {"SELECT \"evil\"()", false, false}, {"SELECT pg_read_file('/etc/passwd')", true, false}, {"SELECT load_file('/etc/passwd')", true, false}, {"SELECT 1 INTO OUTFILE '/tmp/a'", false, false}, {"SELECT 1 /*! INTO OUTFILE '/tmp/a' */", false, false}, {"SELECT $$x$$", false, false}, {"\\! id", true, false}, {"DROP TABLE users", true, false}, {"DELETE FROM users", false, false}, {"UPDATE users SET name='x'", true, true}, {"INSERT INTO users(name) VALUES ('x')", true, true},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			err := ValidateDatabaseQuery(tc.sql, tc.write)
			if (err == nil) != tc.ok {
				t.Fatalf("allowed=%v err=%v", tc.ok, err)
			}
		})
	}
}

func TestDatabaseQueryValidationBoundsAndQuoting(t *testing.T) {
	for _, tc := range []struct {
		name, sql string
		ok        bool
	}{
		{"empty", "", false},
		{"whitespace", " ", false},
		{"limit", "SELECT 1" + strings.Repeat(" ", DatabaseQueryMaxSQL-len("SELECT 1")), true},
		{"over limit", "SELECT 1" + strings.Repeat(" ", DatabaseQueryMaxSQL), false},
		{"unterminated", "SELECT 'value", false},
		{"escaped quote", "SELECT 'it''s'", true},
		{"null byte", "SELECT 1\x00", false},
		{"line comment", "SELECT 1 -- ignored", false},
		{"block comment", "SELECT /* ignored */ 1", false},
		{"semicolon in identifier", "SELECT \"semi;colon\" FROM t", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, write := range []bool{false, true} {
				if err := ValidateDatabaseQuery(tc.sql, write); (err == nil) != tc.ok {
					t.Fatalf("write=%v allowed=%v err=%v", write, tc.ok, err)
				}
			}
		})
	}
}

func TestDatabaseQueryResultJSON(t *testing.T) {
	value := "value"
	result := DatabaseQueryResult{Columns: []string{"text", "nullable"}, Rows: [][]*string{{&value, nil}}, AffectedRows: 1, Truncated: true, DurationMS: 2, Mode: "read"}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"columns":["text","nullable"],"rows":[["value",null]],"affected_rows":1,"truncated":true,"duration_ms":2,"mode":"read"}`
	if string(data) != want {
		t.Fatalf("got %s, want %s", data, want)
	}
	result.PreviewReset = true
	data, err = json.Marshal(result)
	if err != nil || !strings.Contains(string(data), `"preview_reset":true`) {
		t.Fatalf("preview reset missing: %s, %v", data, err)
	}
}
