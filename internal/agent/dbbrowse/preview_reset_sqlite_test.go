package dbbrowse

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// sqliteLibSQL answers the /v2/pipeline subset the reset uses from one real SQLite
// connection, so schema ordering is decided by SQLite itself rather than a script.
func sqliteLibSQL(t *testing.T, db *sql.DB) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Requests []struct {
				Type string `json:"type"`
				Stmt struct {
					SQL string `json:"sql"`
				} `json:"stmt"`
				SQL string `json:"sql"`
			} `json:"requests"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		type result struct {
			Rows [][]map[string]string `json:"rows"`
		}
		var results []any
		for _, req := range body.Requests {
			fail := func(err error) {
				results = append(results, map[string]any{"type": "error", "error": map[string]string{"message": err.Error()}})
			}
			switch req.Type {
			case "execute":
				rows, err := db.Query(req.Stmt.SQL)
				if err != nil {
					fail(err)
					continue
				}
				res := result{Rows: [][]map[string]string{}}
				cols, _ := rows.Columns()
				for rows.Next() {
					vals := make([]string, len(cols))
					ptrs := make([]any, len(cols))
					for i := range vals {
						ptrs[i] = &vals[i]
					}
					if err := rows.Scan(ptrs...); err != nil {
						t.Error(err)
					}
					row := []map[string]string{}
					for _, v := range vals {
						row = append(row, map[string]string{"type": "text", "value": v})
					}
					res.Rows = append(res.Rows, row)
				}
				rows.Close()
				results = append(results, map[string]any{"type": "ok", "response": map[string]any{"type": "execute", "result": res}})
			case "sequence":
				if _, err := db.Exec(req.SQL); err != nil {
					fail(err)
					continue
				}
				results = append(results, map[string]any{"type": "ok", "response": map[string]any{"type": "sequence"}})
			default:
				results = append(results, map[string]any{"type": "ok", "response": map[string]any{"type": "close"}})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"baton": "b", "results": results})
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func TestPreviewResetDropsVirtualTablesFirstAfterVacuum(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "preview.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`CREATE TABLE parent (id INTEGER PRIMARY KEY)`,
		`CREATE VIRTUAL TABLE search USING fts5(body)`,
		`CREATE VIEW sample AS SELECT * FROM parent`,
		// VACUUM rewrites sqlite_schema; the FTS5 helper tables can then precede it.
		`VACUUM`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(stmt, err)
		}
	}
	if err := resetPreviewLibSQL(context.Background(), sqliteLibSQL(t, db), "token"); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE substr(name,1,7) <> 'sqlite_'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("schema left after reset: %d %v", left, err)
	}
}
