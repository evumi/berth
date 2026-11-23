package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
)

// TableCount is one table's row count on both sides after a copy.
type TableCount struct {
	Table          string
	Source, Target int64
}

// CopyToPostgres copies every row of the SQLite database at srcPath into dst, an empty
// PostgreSQL store, in one transaction, then compares the row count of every table. Any
// difference rolls everything back. The source file is not modified: it is first snapshotted
// (VACUUM INTO) and the copy is migrated to this binary's schema, so a database written by an
// older panel works and one a panel is still using is read consistently.
func CopyToPostgres(ctx context.Context, srcPath string, dst *DB, progress func(table string, rows int64)) ([]TableCount, error) {
	if !dst.pg {
		return nil, errors.New("the target is not a PostgreSQL store")
	}
	if _, err := os.Stat(srcPath); err != nil {
		return nil, fmt.Errorf("source database: %w", err)
	}
	tmp, err := os.MkdirTemp("", "berth-migrate-db-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	snap := filepath.Join(tmp, "berth.db")
	if err := snapshotSQLite(ctx, srcPath, snap); err != nil {
		return nil, fmt.Errorf("snapshot the source database: %w", err)
	}
	src, err := Open(snap)
	if err != nil {
		return nil, fmt.Errorf("open the source database: %w", err)
	}
	defer src.Close()

	srcTables, err := sqliteTables(ctx, src)
	if err != nil {
		return nil, err
	}
	dstTables, err := pgTables(ctx, dst)
	if err != nil {
		return nil, err
	}
	if diff := tableSetDiff(srcTables, dstTables); diff != "" {
		return nil, fmt.Errorf("the two schemas differ (%s): this panel version expects the same tables on both", diff)
	}
	order, err := fkOrder(ctx, src, srcTables)
	if err != nil {
		return nil, err
	}

	var counts []TableCount
	err = dst.atomic(ctx, func(t *DB) error {
		counts = counts[:0]
		for _, tbl := range order {
			var one int
			err := t.q.QueryRowContext(ctx, `SELECT 1 FROM `+quoteIdent(tbl)+` LIMIT 1`).Scan(&one)
			if err == nil {
				return fmt.Errorf("the target database is not empty (table %s has rows): %w", tbl, core.ErrConflict)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		for _, tbl := range order {
			n, err := copyTable(ctx, src, t, tbl)
			if err != nil {
				return fmt.Errorf("copy %s: %w", tbl, err)
			}
			if progress != nil {
				progress(tbl, n)
			}
		}
		if err := resetIdentities(ctx, t); err != nil {
			return err
		}
		for _, tbl := range order {
			var c TableCount
			c.Table = tbl
			if err := src.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(tbl)).Scan(&c.Source); err != nil {
				return err
			}
			if err := t.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(tbl)).Scan(&c.Target); err != nil {
				return err
			}
			counts = append(counts, c)
			if c.Source != c.Target {
				return fmt.Errorf("row count of %s differs after the copy: %d in SQLite, %d in PostgreSQL", tbl, c.Source, c.Target)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return counts, nil
}

func snapshotSQLite(ctx context.Context, path, dest string) error {
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		return err
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	_, err = raw.ExecContext(ctx, `VACUUM INTO ?`, dest)
	return err
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func sqliteTables(ctx context.Context, d *DB) ([]string, error) {
	rows, err := d.q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name <> 'schema_migrations' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return scanStrings(rows)
}

func pgTables(ctx context.Context, d *DB) ([]string, error) {
	rows, err := d.q.QueryContext(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = current_schema() AND table_type = 'BASE TABLE' AND table_name <> 'schema_migrations' ORDER BY table_name`)
	if err != nil {
		return nil, err
	}
	return scanStrings(rows)
}

func scanStrings(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func tableSetDiff(a, b []string) string {
	in := func(l []string) map[string]bool {
		m := map[string]bool{}
		for _, s := range l {
			m[s] = true
		}
		return m
	}
	ma, mb := in(a), in(b)
	var d []string
	for _, s := range a {
		if !mb[s] {
			d = append(d, s+" only in SQLite")
		}
	}
	for _, s := range b {
		if !ma[s] {
			d = append(d, s+" only in PostgreSQL")
		}
	}
	return strings.Join(d, ", ")
}

// fkOrder sorts tables so every table comes after the tables its foreign keys reference.
func fkOrder(ctx context.Context, d *DB, tables []string) ([]string, error) {
	deps := map[string][]string{}
	for _, t := range tables {
		rows, err := d.q.QueryContext(ctx, `SELECT "table" FROM pragma_foreign_key_list(?)`, t)
		if err != nil {
			return nil, err
		}
		refs, err := scanStrings(rows)
		if err != nil {
			return nil, err
		}
		for _, r := range refs {
			if r != t { // a self-reference is satisfied by row order within the table
				deps[t] = append(deps[t], r)
			}
		}
	}
	sort.Strings(tables)
	done := map[string]bool{}
	var out []string
	var visit func(t string, path []string) error
	visit = func(t string, path []string) error {
		if done[t] {
			return nil
		}
		for _, p := range path {
			if p == t {
				return fmt.Errorf("foreign keys form a cycle through %s", t)
			}
		}
		for _, r := range deps[t] {
			if err := visit(r, append(path, t)); err != nil {
				return err
			}
		}
		done[t] = true
		out = append(out, t)
		return nil
	}
	for _, t := range tables {
		if err := visit(t, nil); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type pgColumn struct {
	name, typ string
}

func copyTable(ctx context.Context, src, dst *DB, table string) (int64, error) {
	// Target columns, in order.
	crows, err := dst.q.QueryContext(ctx, `SELECT column_name, data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = ? ORDER BY ordinal_position`, table)
	if err != nil {
		return 0, err
	}
	var pgCols []pgColumn
	for crows.Next() {
		var c pgColumn
		if err := crows.Scan(&c.name, &c.typ); err != nil {
			crows.Close()
			return 0, err
		}
		pgCols = append(pgCols, c)
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		return 0, err
	}
	srows, err := src.q.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return 0, err
	}
	liteCols, err := scanStrings(srows)
	if err != nil {
		return 0, err
	}
	have := map[string]bool{}
	for _, c := range liteCols {
		have[c] = true
	}
	var cols []pgColumn
	var sel []string
	for _, c := range pgCols {
		switch {
		case have[c.name]:
			cols = append(cols, c)
			sel = append(sel, quoteIdent(c.name))
		case c.name == "rowid":
			// SQLite's implicit rowid is a real column on the PostgreSQL side (insertion order).
			cols = append(cols, c)
			sel = append(sel, "rowid")
		}
	}
	known := map[string]bool{}
	for _, c := range pgCols {
		known[c.name] = true
	}
	for _, c := range liteCols {
		if !known[c] {
			return 0, fmt.Errorf("column %s exists in SQLite but not in PostgreSQL", c)
		}
	}
	if len(cols) == 0 {
		return 0, nil
	}
	rows, err := src.q.QueryContext(ctx, `SELECT `+strings.Join(sel, ", ")+` FROM `+quoteIdent(table)+` ORDER BY rowid`)
	if err != nil {
		// WITHOUT ROWID tables cannot be ordered by rowid.
		rows, err = src.q.QueryContext(ctx, `SELECT `+strings.Join(sel, ", ")+` FROM `+quoteIdent(table))
		if err != nil {
			return 0, err
		}
	}
	defer rows.Close()

	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = quoteIdent(c.name)
	}
	batchRows := max(1, min(500, 30000/len(cols)))
	one := "(" + placeholders(len(cols)) + ")"
	var (
		total int64
		batch []any
		n     int
	)
	flush := func() error {
		if n == 0 {
			return nil
		}
		q := `INSERT INTO ` + quoteIdent(table) + `(` + strings.Join(names, ",") + `) VALUES ` + strings.TrimSuffix(strings.Repeat(one+",", n), ",")
		if _, err := dst.q.ExecContext(ctx, q, batch...); err != nil {
			return err
		}
		batch, n = batch[:0], 0
		return nil
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return total, err
		}
		for i, c := range cols {
			v, err := convertValue(vals[i], c.typ)
			if err != nil {
				return total, fmt.Errorf("row %d column %s: %w", total+1, c.name, err)
			}
			batch = append(batch, v)
		}
		n++
		total++
		if n == batchRows {
			if err := flush(); err != nil {
				return total, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return total, err
	}
	return total, flush()
}

// convertValue adapts SQLite's loosely typed value to the PostgreSQL column type.
func convertValue(v any, typ string) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch typ {
	case "bytea":
		switch x := v.(type) {
		case []byte:
			return x, nil
		case string:
			return []byte(x), nil
		}
	case "text":
		var s string
		switch x := v.(type) {
		case string:
			s = x
		case []byte:
			s = string(x)
		case int64:
			return strconv.FormatInt(x, 10), nil
		case float64:
			return strconv.FormatFloat(x, 'g', -1, 64), nil
		default:
			return nil, fmt.Errorf("unexpected %T for text", v)
		}
		if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
			return nil, errors.New("text is not valid UTF-8 or contains NUL, which PostgreSQL cannot store")
		}
		return s, nil
	case "bigint", "integer", "smallint":
		switch x := v.(type) {
		case int64:
			return x, nil
		case float64:
			if x == float64(int64(x)) {
				return int64(x), nil
			}
		case string:
			if n, err := strconv.ParseInt(x, 10, 64); err == nil {
				return n, nil
			}
		case []byte:
			if n, err := strconv.ParseInt(string(x), 10, 64); err == nil {
				return n, nil
			}
		}
	case "double precision", "real":
		switch x := v.(type) {
		case float64:
			return x, nil
		case int64:
			return float64(x), nil
		}
	default:
		return v, nil
	}
	return nil, fmt.Errorf("cannot store %T as %s", v, typ)
}

// resetIdentities moves every identity sequence past the copied values.
func resetIdentities(ctx context.Context, d *DB) error {
	rows, err := d.q.QueryContext(ctx, `SELECT table_name, column_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND is_identity = 'YES'`)
	if err != nil {
		return err
	}
	type tc struct{ t, c string }
	var l []tc
	for rows.Next() {
		var x tc
		if err := rows.Scan(&x.t, &x.c); err != nil {
			rows.Close()
			return err
		}
		l = append(l, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, x := range l {
		q := fmt.Sprintf(`SELECT setval(pg_get_serial_sequence(?, ?), COALESCE((SELECT MAX(%s) FROM %s), 0) + 1, false)`, quoteIdent(x.c), quoteIdent(x.t))
		var ignore int64
		if err := d.q.QueryRowContext(ctx, q, quoteIdent(x.t), x.c).Scan(&ignore); err != nil {
			return fmt.Errorf("reset sequence of %s.%s: %w", x.t, x.c, err)
		}
	}
	return nil
}
