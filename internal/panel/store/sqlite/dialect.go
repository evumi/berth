package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgconn"
)

// One implementation serves two engines. The queries are written once, in the SQLite dialect,
// with `?` placeholders and only constructs both engines accept. The few differences are
// handled in three places:
//
//   - rewritePG (below) rewrites the syntax that cannot be written portably (placeholders,
//     INSERT OR IGNORE, instr, LIMIT -1);
//   - code that needs engine-specific SQL (JSON functions, VACUUM) branches on DB.pg;
//   - the schema is kept per engine: migrations/ for SQLite, migrations_pg/ for PostgreSQL
//     (a baseline equal to SQLite's schema at 0094, then one file per later migration).
//
// A test fails when the two directories fall out of step.

// sqlConn is the pool seen by the store: *sql.DB whose statements are rewritten for the engine.
type sqlConn struct {
	*sql.DB
	pg bool
	// single marks SQLite's one-connection writer pool, and txOwner is the goroutine whose
	// transaction holds that connection (0 when none does); see checkTx.
	single  bool
	txOwner atomic.Uint64
}

// errOuterStoreInTx reports a transaction callback that used the store it was called on instead
// of the one passed to it.
var errOuterStoreInTx = errors.New("store used inside its own transaction: use the store passed to the callback")

// checkTx refuses a statement that could never run: the calling goroutine's own transaction holds
// the only connection, so waiting for it would block every writer until the context ends.
func (c *sqlConn) checkTx() error {
	if owner := c.txOwner.Load(); owner != 0 && owner == goroutineID() {
		return errOuterStoreInTx
	}
	return nil
}

// goroutineID reads the number from the "goroutine N [running]:" header. A context cannot tell
// the transaction's own goroutine from others that share it, which may wait their turn.
func goroutineID() uint64 {
	var buf [64]byte
	s := strings.TrimPrefix(string(buf[:runtime.Stack(buf[:], false)]), "goroutine ")
	s, _, _ = strings.Cut(s, " ")
	id, _ := strconv.ParseUint(s, 10, 64)
	return id
}

// outerStoreRow is a pool that only fails, because database/sql offers no other way to build a
// *sql.Row carrying an error.
var outerStoreRow = sql.OpenDB(failConnector{})

type failConnector struct{}

func (failConnector) Connect(context.Context) (driver.Conn, error) { return nil, errOuterStoreInTx }
func (failConnector) Driver() driver.Driver                        { return nil }

// splitConn routes non-transactional read-only queries to the SQLite reader pool and all writes
// (including INSERT/UPDATE/DELETE ... RETURNING) to the single-connection writer pool.
type splitConn struct {
	write *sqlConn
	read  *sqlConn
}

func (s *splitConn) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return s.write.ExecContext(ctx, q, args...)
}

func (s *splitConn) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if isReadOnlyQuery(q) {
		return s.read.QueryContext(ctx, q, args...)
	}
	return s.write.QueryContext(ctx, q, args...)
}

func (s *splitConn) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	if isReadOnlyQuery(q) {
		return s.read.QueryRowContext(ctx, q, args...)
	}
	return s.write.QueryRowContext(ctx, q, args...)
}

func (s *splitConn) PrepareContext(ctx context.Context, q string) (*sqlStmt, error) {
	if isReadOnlyQuery(q) {
		return s.read.PrepareContext(ctx, q)
	}
	return s.write.PrepareContext(ctx, q)
}

// isReadOnlyQuery reports whether q is a pure read-only SQLite query (SELECT or WITH ... SELECT)
// safe to execute on the query_only reader pool. Statements with write clauses (INSERT/UPDATE/DELETE
// including RETURNING, PRAGMA, DDL, VACUUM) return false and run on the writer pool.
func isReadOnlyQuery(q string) bool {
	i := skipSQLTrivia(q, 0)
	tok, next := readSQLWord(q, i)
	if strings.EqualFold(tok, "SELECT") {
		return true
	}
	if !strings.EqualFold(tok, "WITH") {
		return false
	}
	// Walk past CTE definitions (each ending in `(...)` at depth 0) to inspect the main verb.
	depth := 0
	seenCTEBody := false
	for pos := next; pos < len(q); {
		pos = skipSQLTrivia(q, pos)
		if pos >= len(q) {
			return false
		}
		ch := q[pos]
		switch ch {
		case '\'':
			pos = skipSQLQuoted(q, pos, '\'')
		case '"':
			pos = skipSQLQuoted(q, pos, '"')
		case '(':
			depth++
			pos++
		case ')':
			if depth > 0 {
				depth--
				if depth == 0 && seenCTEBody {
					// Look ahead past the CTE body closing paren.
					la := skipSQLTrivia(q, pos+1)
					if la < len(q) && q[la] == ',' {
						seenCTEBody = false
						pos = la + 1
						continue
					}
					verb, _ := readSQLWord(q, la)
					return strings.EqualFold(verb, "SELECT") || strings.EqualFold(verb, "VALUES")
				}
			}
			pos++
		default:
			if depth == 0 && isSQLIdentStart(ch) {
				w, end := readSQLWord(q, pos)
				if strings.EqualFold(w, "AS") {
					seenCTEBody = true
				}
				pos = end
			} else {
				pos++
			}
		}
	}
	return false
}

func skipSQLTrivia(q string, i int) int {
	for i < len(q) {
		switch {
		case q[i] == ' ' || q[i] == '\t' || q[i] == '\n' || q[i] == '\r':
			i++
		case q[i] == '-' && i+1 < len(q) && q[i+1] == '-':
			i += 2
			for i < len(q) && q[i] != '\n' {
				i++
			}
		case q[i] == '/' && i+1 < len(q) && q[i+1] == '*':
			i += 2
			for i+1 < len(q) && !(q[i] == '*' && q[i+1] == '/') {
				i++
			}
			if i+1 < len(q) {
				i += 2
			} else {
				i = len(q)
			}
		default:
			return i
		}
	}
	return i
}

func skipSQLQuoted(q string, i int, quote byte) int {
	i++
	for i < len(q) {
		if q[i] == quote {
			if i+1 < len(q) && q[i+1] == quote {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return i
}

func isSQLIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isSQLIdentPart(c byte) bool {
	return isSQLIdentStart(c) || (c >= '0' && c <= '9')
}

func readSQLWord(q string, i int) (string, int) {
	if i >= len(q) || !isSQLIdentStart(q[i]) {
		return "", i
	}
	j := i + 1
	for j < len(q) && isSQLIdentPart(q[j]) {
		j++
	}
	return q[i:j], j
}

// sqlTx is a transaction on sqlConn with the same rewriting.
type sqlTx struct {
	*sql.Tx
	pg bool
}

// sqlStmt is a prepared statement on sqlConn or sqlTx with PostgreSQL argument mapping.
type sqlStmt struct {
	*sql.Stmt
	pg bool
}

func (s *sqlStmt) ExecContext(ctx context.Context, args ...any) (sql.Result, error) {
	if s.pg {
		args = pgArgs(args)
	}
	return s.Stmt.ExecContext(ctx, args...)
}

func (s *sqlStmt) QueryContext(ctx context.Context, args ...any) (*sql.Rows, error) {
	if s.pg {
		args = pgArgs(args)
	}
	return s.Stmt.QueryContext(ctx, args...)
}

func (s *sqlStmt) QueryRowContext(ctx context.Context, args ...any) *sql.Row {
	if s.pg {
		args = pgArgs(args)
	}
	return s.Stmt.QueryRowContext(ctx, args...)
}

func (c *sqlConn) PrepareContext(ctx context.Context, q string) (*sqlStmt, error) {
	if err := c.checkTx(); err != nil {
		return nil, err
	}
	if c.pg {
		q = rewritePG(q)
	}
	st, err := c.DB.PrepareContext(ctx, q)
	if err != nil {
		return nil, err
	}
	return &sqlStmt{Stmt: st, pg: c.pg}, nil
}

func (c *sqlConn) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	if err := c.checkTx(); err != nil {
		return nil, err
	}
	q, args = prepare(c.pg, q, args)
	return c.DB.ExecContext(ctx, q, args...)
}

func (c *sqlConn) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if err := c.checkTx(); err != nil {
		return nil, err
	}
	q, args = prepare(c.pg, q, args)
	return c.DB.QueryContext(ctx, q, args...)
}

func (c *sqlConn) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	if c.checkTx() != nil {
		return outerStoreRow.QueryRowContext(ctx, q)
	}
	q, args = prepare(c.pg, q, args)
	return c.DB.QueryRowContext(ctx, q, args...)
}

// Exec, Query and QueryRow are the context-free forms (used by tests); they rewrite too.
func (c *sqlConn) Exec(q string, args ...any) (sql.Result, error) {
	return c.ExecContext(context.Background(), q, args...)
}

func (c *sqlConn) Query(q string, args ...any) (*sql.Rows, error) {
	return c.QueryContext(context.Background(), q, args...)
}

func (c *sqlConn) QueryRow(q string, args ...any) *sql.Row {
	return c.QueryRowContext(context.Background(), q, args...)
}

func (c *sqlConn) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sqlTx, error) {
	if err := c.checkTx(); err != nil {
		return nil, err
	}
	tx, err := c.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &sqlTx{Tx: tx, pg: c.pg}, nil
}

func (t *sqlTx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	q, args = prepare(t.pg, q, args)
	return t.Tx.ExecContext(ctx, q, args...)
}

func (t *sqlTx) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	q, args = prepare(t.pg, q, args)
	return t.Tx.QueryContext(ctx, q, args...)
}

func (t *sqlTx) PrepareContext(ctx context.Context, q string) (*sqlStmt, error) {
	if t.pg {
		q = rewritePG(q)
	}
	st, err := t.Tx.PrepareContext(ctx, q)
	if err != nil {
		return nil, err
	}
	return &sqlStmt{Stmt: st, pg: t.pg}, nil
}

func (t *sqlTx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	q, args = prepare(t.pg, q, args)
	return t.Tx.QueryRowContext(ctx, q, args...)
}

func prepare(pg bool, q string, args []any) (string, []any) {
	if !pg {
		return q, args
	}
	return rewritePG(q), pgArgs(args)
}

// pgArgs maps the loose values SQLite accepts onto what PostgreSQL's typed parameters take:
// booleans are stored as 0/1 integers and a nil []byte is an empty blob, not NULL.
func pgArgs(args []any) []any {
	var out []any
	for i, a := range args {
		var v any
		switch x := a.(type) {
		case bool:
			v = int64(b2i(x))
		case []byte:
			if x != nil {
				continue
			}
			v = []byte{}
		default:
			continue
		}
		if out == nil {
			out = append([]any(nil), args...)
		}
		out[i] = v
	}
	if out == nil {
		return args
	}
	return out
}

var (
	pgRewrites     sync.Map // string -> string
	pgRewriteN     atomic.Int64
	reInstr        = regexp.MustCompile(`\binstr\(`)
	reScalarMax    = regexp.MustCompile(`(?i)\bmax\(([^(),]+),([^()]*)\)`)
	reLimitAll     = regexp.MustCompile(`LIMIT\s+-1\b`)
	reInsertIgnore = regexp.MustCompile(`(?i)(^|\s)INSERT\s+OR\s+IGNORE\s+INTO`)
)

// rewritePG converts one SQLite-dialect statement to PostgreSQL. Results are cached: the set of
// statements is small and fixed.
func rewritePG(q string) string {
	if v, ok := pgRewrites.Load(q); ok {
		return v.(string)
	}
	out := rewritePGUncached(q)
	// Statements built from variable-length lists (IN (...), batch inserts) have many shapes;
	// stop remembering them rather than grow without bound.
	if pgRewriteN.Add(1) <= 8192 {
		pgRewrites.Store(q, out)
	}
	return out
}

func rewritePGUncached(q string) string {
	// Split into code and single-quoted literals so a `?` or a keyword inside text is untouched.
	var b strings.Builder
	n := 0
	insertIgnore := false
	for i := 0; i < len(q); {
		if q[i] == '\'' {
			j := i + 1
			for j < len(q) {
				if q[j] == '\'' {
					if j+1 < len(q) && q[j+1] == '\'' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			if j < len(q) {
				j++
			}
			b.WriteString(q[i:j])
			i = j
			continue
		}
		j := i
		for j < len(q) && q[j] != '\'' {
			j++
		}
		seg := q[i:j]
		var sb strings.Builder
		for k := 0; k < len(seg); k++ {
			if seg[k] == '?' {
				n++
				sb.WriteString("$" + strconv.Itoa(n))
			} else {
				sb.WriteByte(seg[k])
			}
		}
		seg = sb.String()
		seg = reInstr.ReplaceAllString(seg, "strpos(")
		seg = reLimitAll.ReplaceAllString(seg, "LIMIT ALL")
		// max(a, b) with two arguments is SQLite's scalar maximum; the aggregate takes one.
		seg = reScalarMax.ReplaceAllString(seg, "GREATEST(${1},${2})")
		if reInsertIgnore.MatchString(seg) {
			insertIgnore = true
			seg = reInsertIgnore.ReplaceAllString(seg, "${1}INSERT INTO")
		}
		b.WriteString(seg)
		i = j
	}
	out := b.String()
	if insertIgnore {
		if k := strings.LastIndex(strings.ToUpper(out), " RETURNING "); k >= 0 {
			out = out[:k] + " ON CONFLICT DO NOTHING" + out[k:]
		} else {
			out = strings.TrimRight(out, " \t\n;") + " ON CONFLICT DO NOTHING"
		}
	}
	return out
}

// pgError returns the PostgreSQL error inside err, if any.
func pgError(err error) (*pgconn.PgError, bool) {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe, true
	}
	return nil, false
}

// savepoint runs fn so that its failure does not abort the surrounding transaction. SQLite lets
// a transaction continue after a failed statement; PostgreSQL does not.
func (d *DB) savepoint(ctx context.Context, fn func() error) error {
	if !d.pg || !d.inTx {
		return fn()
	}
	d.spN++
	name := "sp_" + strconv.Itoa(d.spN)
	if _, err := d.q.ExecContext(ctx, "SAVEPOINT "+name); err != nil {
		return fmt.Errorf("savepoint: %w", err)
	}
	if err := fn(); err != nil {
		if _, rerr := d.q.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+name); rerr != nil {
			return fmt.Errorf("rollback to savepoint: %w (after %v)", rerr, err)
		}
		return err
	}
	_, err := d.q.ExecContext(ctx, "RELEASE SAVEPOINT "+name)
	return err
}
