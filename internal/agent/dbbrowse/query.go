package dbbrowse

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/moby/moby/client"
)

const QueryMaxRows = core.DatabaseQueryMaxRows
const QueryMaxSQL = core.DatabaseQueryMaxSQL

type QueryResult struct {
	core.DatabaseQueryResult

	jsonBytes int // Upper bound including final metadata; never serialized.
}

// ValidateQuery uses the shared conservative SQL subset. Database protocols and
// read-only transactions independently enforce statement isolation.
func ValidateQuery(text string, write bool) error {
	return core.ValidateDatabaseQuery(text, write)
}

var (
	errResultTooLarge = errors.New("result too large")
	errWireTooLarge   = errors.New("database wire result too large")
)

// resultTooLarge reports a result or a single value that exceeds the byte budgets, as
// opposed to a failure of the query itself.
func resultTooLarge(err error) bool {
	if errors.Is(err, errResultTooLarge) || errors.Is(err, errWireTooLarge) {
		return true
	}
	_, ok := errors.AsType[*pgproto3.ExceededMaxBodyLenErr](err)
	return ok
}

// queryErrorCode classifies engine rejections that cannot have committed a
// single statement. It returns only a stable class, never engine text.
func queryErrorCode(err error) string {
	if pg, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pg.Code {
		case "42601":
			return "syntax_error"
		case "42501", "28P01":
			return "permission_denied"
		case "42P01", "42703", "42883", "42P02", "42P10", "42804", "3D000":
			return "query_error"
		case "57014":
			return "timeout"
		}
	}
	if my, ok := errors.AsType[*mysql.MySQLError](err); ok {
		switch my.Number {
		case 1064:
			return "syntax_error"
		case 1044, 1045, 1142, 1143, 1227:
			return "permission_denied"
		case 1146, 1054, 1305, 1109, 1051, 1046, 1049:
			return "query_error"
		case 3024, 1205:
			return "timeout"
		}
	}
	return ""
}

func (r *Runner) Query(ctx context.Context, q *agentpb.DatabaseQuery) (*agentpb.DatabaseQueryResult, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	fail := func(code string) (*agentpb.DatabaseQueryResult, error) {
		return &agentpb.DatabaseQueryResult{ErrorCode: code}, nil
	}
	if q.GetResetPreview() && (q.GetKind() != "libsql" || !q.GetWrite() || q.GetSql() != "" || !strings.HasPrefix(q.GetEnvironmentId(), "env_resources_")) {
		return fail("invalid")
	}
	if !q.GetResetPreview() && ValidateQuery(q.GetSql(), q.GetWrite()) != nil {
		return fail("invalid")
	}
	release, ok := r.acquireSlot(q.GetContainerId(), q.GetWrite())
	if !ok {
		return fail("busy")
	}
	defer release()
	ins, err := r.Docker.ContainerInspect(ctx, q.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		return fail("unavailable")
	}
	c := ins.Container
	if c.Config == nil || c.State == nil || !c.State.Running {
		return fail("unavailable")
	}
	for key, want := range map[string]string{"berth.instance": q.GetInstanceId(), "berth.org": q.GetOrgId(), "berth.service": q.GetServiceId(), "berth.env": q.GetEnvironmentId()} {
		if want == "" || c.Config.Labels[key] != want {
			return fail("unavailable")
		}
	}
	if q.GetResetPreview() && q.GetEnvironmentId() != "env_resources_"+c.Config.Labels["berth.project"] {
		return fail("invalid")
	}
	env := map[string]string{}
	for _, v := range c.Config.Env {
		if k, x, ok := strings.Cut(v, "="); ok {
			env[k] = x
		}
	}
	if q.GetKind() != "postgres" && q.GetKind() != "mysql" && q.GetDatabase() != "" || selectDatabase(q.GetKind(), q.GetDatabase(), env) != nil {
		return fail("invalid")
	}
	out := &QueryResult{DatabaseQueryResult: core.DatabaseQueryResult{Columns: []string{}, Rows: [][]*string{}, Mode: "read"}}
	if q.GetWrite() {
		out.Mode = "write"
	}
	switch q.GetKind() {
	case "postgres":
		addr, e := backend(c, "5432/tcp")
		if e != nil {
			return fail("unavailable")
		}
		if !q.GetWrite() {
			err = r.queryPostgresRead(ctx, addr, env, q, out)
		} else {
			err = queryPostgres(ctx, addr, env, q, out)
		}
	case "mysql":
		addr, e := backend(c, "3306/tcp")
		if e != nil {
			return fail("unavailable")
		}
		err = queryMySQL(ctx, addr, env, q, out)
	case "libsql":
		addr, e := backend(c, "8080/tcp")
		if e != nil {
			return fail("unavailable")
		}
		if q.GetResetPreview() {
			err = resetPreviewLibSQL(ctx, addr, q.GetToken())
			out.PreviewReset = err == nil
		} else {
			err = queryLibSQL(ctx, addr, q, out)
		}
	default:
		return fail("invalid")
	}
	if err != nil {
		var timeoutErr net.Error
		if !q.GetWrite() && (errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded || (errors.As(err, &timeoutErr) && timeoutErr.Timeout())) {
			return fail("timeout")
		}
		if code := queryErrorCode(err); code != "" {
			return fail(code)
		}
		// A write that fails this way did not commit, but the panel treats every failed
		// write as unconfirmed, so only reads get the specific code.
		if !q.GetWrite() && resultTooLarge(err) {
			return fail("result_too_large")
		}
		if q.GetWrite() {
			return fail("write_failed")
		}
		return fail("query_failed")
	}
	out.DurationMS = time.Since(start).Milliseconds()
	raw, err := json.Marshal(out)
	if err != nil || len(raw) > maxOutput {
		return fail("result_too_large")
	}
	return &agentpb.DatabaseQueryResult{Json: raw}, nil
}

// Reserve the longest int64 metadata values before accepting any rows, since
// affected_rows and duration_ms are only known after the result is consumed.
func initQueryBudget(out *QueryResult) error {
	if out.jsonBytes != 0 {
		return nil
	}
	envelope := *out
	envelope.Rows = [][]*string{}
	envelope.AffectedRows = -1 << 63
	envelope.DurationMS = -1 << 63
	envelope.Truncated = false
	raw, err := json.Marshal(envelope)
	if err != nil || len(raw) > maxOutput {
		return errResultTooLarge
	}
	out.jsonBytes = len(raw)
	return nil
}

// appendQueryRow adds one row. In read mode, a row that does not fit once earlier rows
// are in hand ends the result as truncated instead of failing it: the user keeps the rows
// that fit, as with the row limit. A write never does this; it must fail rather than
// report success for a result it cannot return in full.
func appendQueryRow(out *QueryResult, values []any) error {
	err := addQueryRow(out, values)
	if errors.Is(err, errResultTooLarge) && out.Mode == "read" && len(out.Rows) > 0 {
		out.Truncated = true
		return nil
	}
	return err
}

func addQueryRow(out *QueryResult, values []any) error {
	if err := initQueryBudget(out); err != nil {
		return err
	}
	if len(out.Rows) >= QueryMaxRows {
		out.Truncated = true
		return nil
	}
	row := make([]*string, len(values))
	for i, v := range values {
		if v == nil {
			continue
		}
		var s string
		switch x := v.(type) {
		case []byte:
			s = string(x)
		case time.Time:
			s = x.Format(time.RFC3339Nano)
		default:
			s = fmt.Sprint(v)
		}
		if len(s) > maxOutput {
			return errResultTooLarge
		}
		row[i] = &s
	}
	added := jsonRowEncodedLen(row)
	if len(out.Rows) > 0 {
		added++ // Comma between rows; the envelope already includes [].
	}
	if added > maxOutput-out.jsonBytes {
		return errResultTooLarge
	}
	out.jsonBytes += added
	out.Rows = append(out.Rows, row)
	return nil
}

// jsonRowEncodedLen computes the exact byte length encoding/json produces for row ([]*string)
// without allocating or marshaling every row twice.
func jsonRowEncodedLen(row []*string) int {
	n := 2 // '[' and ']'
	for i, cell := range row {
		if i > 0 {
			n++ // ','
		}
		if cell == nil {
			n += 4 // null
			continue
		}
		n += jsonStringEncodedLen(*cell)
	}
	return n
}

func jsonStringEncodedLen(s string) int {
	n := 2 // surrounding quotes
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			switch b {
			case '\\', '"', '\b', '\f', '\n', '\r', '\t':
				n += 2
			case '<', '>', '&':
				n += 6 // \u003c / \u003e / \u0026
			default:
				if b < 0x20 {
					n += 6 // \u00xx
				} else {
					n++
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			// encoding/json replaces each invalid UTF-8 byte with U+FFFD (3 UTF-8 bytes).
			n += 3
		} else if r == '\u2028' || r == '\u2029' {
			n += 6
		} else {
			n += size
		}
		i += size
	}
	return n
}

func closePGConn(conn *pgconn.PgConn) {
	if conn == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = conn.Conn().Close()
	_ = conn.Close(closeCtx)
}

func dialPostgresConn(ctx context.Context, addr string, env map[string]string, write bool) (*pgconn.PgConn, *queryConn, error) {
	cfg, err := pgconn.ParseConfig("")
	if err != nil {
		return nil, nil, err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, nil, err
	}
	n, _ := strconv.Atoi(port)
	cfg.Host = host
	cfg.Port = uint16(n)
	cfg.User = env["POSTGRES_USER"]
	cfg.Password = env["POSTGRES_PASSWORD"]
	cfg.Database = env["POSTGRES_DB"]
	cfg.TLSConfig = nil
	cfg.Fallbacks = nil
	// PGTARGETSESSIONATTRS in the agent's environment would reject read-only sessions.
	cfg.ValidateConnect = nil
	cfg.AfterConnect = nil
	// Do not let PGKRBSRVNAME/PGKRB5... from the agent environment enable Kerberos.
	cfg.KerberosSrvName = ""
	cfg.KerberosSpn = ""
	// pgx 5.8+ also reads PGCHANNELBINDING, PG{MIN,MAX}PROTOCOLVERSION, PGREQUIREAUTH,
	// PGSSLCERTMODE and PGSSLNEGOTIATION; any of them could break the managed connection.
	cfg.ChannelBinding = "disable"
	cfg.MinProtocolVersion = "3.0"
	cfg.MaxProtocolVersion = "3.0"
	cfg.RequireAuth = ""
	cfg.SSLCertMode = "disable"
	cfg.SSLNegotiation = ""
	cfg.ConnectTimeout = 3 * time.Second
	var wire *queryConn
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialQueryConn(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		wire = c
		return c, nil
	}
	// The driver allocates a whole message before the wire budget sees a byte of it, so a
	// single 1 GB value would take 1 GB of the shared agent. No row over the output
	// budget can be returned anyway.
	cfg.MaxProtocolMessageBodyLen = maxOutput
	cfg.RuntimeParams = map[string]string{"search_path": "pg_catalog,public", "statement_timeout": "8000", "lock_timeout": "1000", "default_transaction_read_only": "on"}
	if write {
		cfg.RuntimeParams["default_transaction_read_only"] = "off"
	}
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	return conn, wire, nil
}

func (r *Runner) queryPostgresRead(ctx context.Context, addr string, env map[string]string, q *agentpb.DatabaseQuery, out *QueryResult) error {
	key := pgPoolKey{
		addr:   addr,
		user:   env["POSTGRES_USER"],
		db:     env["POSTGRES_DB"],
		pwHash: sha256.Sum256([]byte(env["POSTGRES_PASSWORD"])),
	}
	for attempt := range 2 {
		conn, wire := r.takePGReadConn(ctx, key)
		reused := conn != nil
		if !reused {
			var err error
			conn, wire, err = dialPostgresConn(ctx, addr, env, false)
			if err != nil {
				return err
			}
		}
		clean, err := execPostgresOnConn(ctx, conn, q, out)
		if err == nil && clean {
			r.keepPGReadConn(q.GetDatabase(), key, conn, wire)
			return nil
		}
		closePGConn(conn)
		if err == nil {
			return nil
		}
		// Only retry if an idle pooled connection broke before returning rows or PG errors.
		if !reused || len(out.Rows) > 0 || queryErrorCode(err) != "" || resultTooLarge(err) || ctx.Err() != nil || attempt > 0 {
			return err
		}
		out.Columns = []string{}
		out.Rows = [][]*string{}
		out.jsonBytes = 0
		out.Truncated = false
	}
	return errors.New("postgres read query failed")
}

func queryPostgres(ctx context.Context, addr string, env map[string]string, q *agentpb.DatabaseQuery, out *QueryResult) error {
	conn, _, err := dialPostgresConn(ctx, addr, env, q.GetWrite())
	if err != nil {
		return err
	}
	// Closing the socket aborts any uncommitted transaction without draining a
	// failed/oversized result. Bound Terminate too, including on canceled queries.
	defer closePGConn(conn)
	_, err = execPostgresOnConn(ctx, conn, q, out)
	return err
}

// execPostgresOnConn runs q on an open PgConn and reports clean=true only when the
// transaction ended cleanly and the connection is safe to return to the read pool.
func execPostgresOnConn(ctx context.Context, conn *pgconn.PgConn, q *agentpb.DatabaseQuery, out *QueryResult) (clean bool, err error) {
	begin := "BEGIN READ ONLY"
	if q.GetWrite() {
		begin = "BEGIN READ WRITE"
	}
	if _, err = conn.ExecParams(ctx, begin, nil, nil, nil, nil).Close(); err != nil {
		return false, err
	}
	// Parse rejects multiple statements. Nil result formats request PostgreSQL
	// text representations, preserving NULL and integers without type codecs.
	rows := conn.ExecParams(ctx, q.GetSql(), nil, nil, nil, nil)
	for _, f := range rows.FieldDescriptions() {
		out.Columns = append(out.Columns, f.Name)
	}
	if err = initQueryBudget(out); err != nil {
		return false, err
	}
	for rows.NextRow() {
		values := make([]any, len(rows.Values()))
		for i, v := range rows.Values() {
			if v != nil {
				values[i] = v
			}
		}
		if err = appendQueryRow(out, values); err != nil {
			return false, err
		}
		if out.Truncated {
			break
		}
	}
	if out.Truncated && out.Mode == "read" {
		// Rows past the limit are not wanted and draining them would fail a result that is
		// already in hand. Leaving clean=false ensures the caller closes the connection.
		return false, nil
	}
	// Close drains through ReadyForQuery, including deferred errors. Its reads
	// remain bounded by the query context, socket deadline and wire budget.
	tag, err := rows.Close()
	if err != nil {
		if resultTooLarge(err) && out.Mode == "read" && len(out.Rows) > 0 {
			out.Truncated = true
			return false, nil
		}
		return false, err
	}
	if tag.Insert() || tag.Update() || tag.Delete() {
		out.AffectedRows = tag.RowsAffected()
	}
	end := "ROLLBACK"
	if q.GetWrite() {
		end = "COMMIT"
	}
	tag, err = conn.ExecParams(ctx, end, nil, nil, nil, nil).Close()
	if err == nil && q.GetWrite() && tag.String() != "COMMIT" {
		return false, errors.New("transaction did not commit")
	}
	return err == nil && !q.GetWrite(), err
}
func queryMySQL(ctx context.Context, addr string, env map[string]string, q *agentpb.DatabaseQuery, out *QueryResult) (err error) {
	var wire *queryConn
	// database/sql returns the driver's "invalid connection" when the wire budget cuts a
	// read; put the cause back so the caller can tell a too-large result from a failure.
	defer func() {
		if err != nil && wire != nil && wire.exhausted.Load() && !errors.Is(err, errWireTooLarge) {
			err = fmt.Errorf("%w: %w", errWireTooLarge, err)
		}
	}()
	cfg := mysql.NewConfig()
	cfg.Net = "tcp"
	cfg.Addr = addr
	cfg.User = env["MYSQL_USER"]
	cfg.Passwd = env["MYSQL_PASSWORD"]
	cfg.DBName = env["MYSQL_DATABASE"]
	cfg.Timeout = 3 * time.Second
	cfg.ReadTimeout = 8 * time.Second
	cfg.WriteTimeout = 8 * time.Second
	cfg.MultiStatements = false
	// Only limits packets the client sends; the driver has no limit for packets it reads,
	// so a single read costs at most one packet (16 MiB) before the wire budget cuts it.
	cfg.MaxAllowedPacket = maxOutput
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialQueryConn(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		wire = c // One connection: SetMaxOpenConns(1) below.
		return c, nil
	}
	cfg.AllowAllFiles = false
	// Its lines go to stderr past the agent's log: a cut-off read makes it report the closed
	// connection, and every error is returned to the caller anyway.
	cfg.Logger = quietLogger{}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return err
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !q.GetWrite()})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, q.GetSql())
	if err != nil {
		return err
	}
	defer stmt.Close()
	// MySQL DML has no RETURNING. Exec preserves affected row counts.
	// Match the validator's first word: "UPDATE`t`SET" must still use Exec.
	head := strings.TrimLeft(q.GetSql(), " \t\r\n(")
	head = strings.ToUpper(head[:len(head)-len(strings.TrimLeftFunc(head, unicode.IsLetter))])
	if head == "INSERT" || head == "UPDATE" || head == "DELETE" {
		res, e := stmt.ExecContext(ctx)
		if e != nil {
			return e
		}
		out.AffectedRows, _ = res.RowsAffected()
		return tx.Commit()
	}
	rows, err := stmt.QueryContext(ctx)
	if err != nil {
		return err
	}
	out.Columns, err = rows.Columns()
	if err != nil {
		rows.Close()
		return err
	}
	types, err := rows.ColumnTypes()
	if err != nil {
		rows.Close()
		return err
	}
	if err = initQueryBudget(out); err != nil {
		rows.Close()
		return err
	}
	for rows.Next() {
		vals := make([]any, len(out.Columns))
		ptrs := make([]any, len(vals))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err = rows.Scan(ptrs...); err != nil {
			rows.Close()
			return err
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok && mysqlBinaryType(types[i].DatabaseTypeName()) {
				vals[i] = "0x" + hex.EncodeToString(b)
			}
		}
		if err = appendQueryRow(out, vals); err != nil {
			rows.Close()
			return err
		}
		if out.Truncated {
			break
		}
	}
	if out.Truncated && out.Mode == "read" {
		// Do not drain the omitted rows: that would fail a result already in hand once
		// they exceed the wire budget. Closing the socket makes Close return at once.
		_ = wire.Close()
		_ = rows.Close()
		return nil
	}
	// Close drains rows omitted by truncation; errors can arrive only then.
	if err = rows.Close(); err == nil {
		err = rows.Err()
	}
	if err != nil {
		if out.Mode == "read" && len(out.Rows) > 0 && wire.exhausted.Load() {
			out.Truncated = true
			return nil
		}
		return err
	}
	if q.GetWrite() {
		return tx.Commit()
	}
	return nil
}

type quietLogger struct{}

func (quietLogger) Print(...any) {}

// The driver uses charset 63 (binary), not merely BINARY_FLAG, to distinguish
// BLOB/TEXT and BINARY/CHAR. Binary collations on text still produce text names.
func mysqlBinaryType(name string) bool {
	switch name {
	case "BINARY", "VARBINARY", "TINYBLOB", "BLOB", "MEDIUMBLOB", "LONGBLOB", "BIT", "GEOMETRY", "VECTOR":
		return true
	default:
		return false
	}
}

func queryLibSQL(ctx context.Context, addr string, q *agentpb.DatabaseQuery, out *QueryResult) error {
	body, _ := json.Marshal(map[string]any{"requests": []any{map[string]any{"type": "execute", "stmt": map[string]any{"sql": q.GetSql(), "want_rows": true}}, map[string]any{"type": "close"}}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/v2/pipeline", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+q.GetToken())
	hc := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer hc.CloseIdleConnections()
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("query failed")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOutput+1))
	if err != nil || len(raw) > maxOutput {
		return errResultTooLarge
	}
	var data struct {
		Results []struct {
			Type     string `json:"type"`
			Response struct {
				Result struct {
					Cols []struct {
						Name string `json:"name"`
					} `json:"cols"`
					Rows [][]struct {
						Type   string `json:"type"`
						Value  any    `json:"value"`
						Base64 string `json:"base64"`
					} `json:"rows"`
					Affected int64 `json:"affected_row_count"`
				} `json:"result"`
			} `json:"response"`
		} `json:"results"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err = dec.Decode(&data); err != nil || len(data.Results) == 0 || data.Results[0].Type != "ok" {
		return errors.New("query failed")
	}
	res := data.Results[0].Response.Result
	for _, c := range res.Cols {
		out.Columns = append(out.Columns, c.Name)
	}
	out.AffectedRows = res.Affected
	if err = initQueryBudget(out); err != nil {
		return err
	}
	for _, row := range res.Rows {
		values := make([]any, len(row))
		for i, v := range row {
			if v.Type == "null" {
				continue
			}
			values[i] = v.Value
			if v.Type == "blob" {
				values[i] = v.Base64
			}
		}
		if err = appendQueryRow(out, values); err != nil {
			return err
		}
		if out.Truncated {
			break
		}
	}
	return nil
}

// Bound bytes received before driver decoding as well as the final JSON. Large
// protocol rows fail closed rather than allowing an unbounded result stream.
type queryConn struct {
	net.Conn
	remaining int64
	// exhausted records that the budget ended a read, for drivers that report only
	// "invalid connection" and lose the cause.
	exhausted atomic.Bool
}

func (c *queryConn) resetBudget(ctx context.Context, limit int64) {
	c.remaining = limit
	c.exhausted.Store(false)
	deadline := time.Now().Add(8 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = c.Conn.SetDeadline(deadline)
}

func (c *queryConn) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		c.exhausted.Store(true)
		return 0, errWireTooLarge
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.Conn.Read(p)
	c.remaining -= int64(n)
	return n, err
}
func queryDial(ctx context.Context, network, addr string) (net.Conn, error) {
	return dialQueryConn(ctx, network, addr)
}
func dialQueryConn(ctx context.Context, network, addr string) (*queryConn, error) {
	c, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(8 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = c.SetDeadline(deadline)
	return &queryConn{Conn: c, remaining: 2 * maxOutput}, nil
}
