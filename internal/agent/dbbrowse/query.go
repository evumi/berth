package dbbrowse

import (
	"bytes"
	"context"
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
	"time"
	"unicode"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/moby/moby/client"
)

const QueryMaxRows = 200
const QueryMaxSQL = 32 << 10

type QueryResult struct {
	PreviewReset bool        `json:"preview_reset,omitempty"`
	Columns      []string    `json:"columns"`
	Rows         [][]*string `json:"rows"`
	AffectedRows int64       `json:"affected_rows"`
	Truncated    bool        `json:"truncated"`
	DurationMS   int64       `json:"duration_ms"`
	Mode         string      `json:"mode"`

	jsonBytes int // Upper bound including final metadata; never serialized.
}

// Words a read query may place before "(": pure functions, plus reserved
// keywords that open groups or subqueries and cannot be unquoted function names.
// Read-only transactions/tokens still enforce the read boundary; this list keeps
// side-effecting, administrative and file/network functions out of the subset.
var readCallAllowed = map[string]bool{
	// Aggregates.
	"COUNT": true, "SUM": true, "AVG": true, "MIN": true, "MAX": true, "STRING_AGG": true, "ARRAY_AGG": true,
	"JSON_AGG": true, "JSONB_AGG": true, "JSON_OBJECT_AGG": true, "JSONB_OBJECT_AGG": true,
	"BOOL_AND": true, "BOOL_OR": true, "EVERY": true, "GROUP_CONCAT": true, "JSON_GROUP_ARRAY": true, "JSON_GROUP_OBJECT": true,
	// Strings and conversion.
	"COALESCE": true, "NULLIF": true, "CAST": true, "CONVERT": true, "IFNULL": true, "IF": true, "IIF": true,
	"LOWER": true, "UPPER": true, "LENGTH": true,
	"CHAR_LENGTH": true, "ABS": true, "ROUND": true, "TRIM": true, "SUBSTRING": true, "SUBSTR": true, "REPLACE": true,
	"CONCAT": true, "CONCAT_WS": true, "LEFT": true, "RIGHT": true, "LPAD": true, "RPAD": true, "REPEAT": true,
	"REVERSE": true, "SPLIT_PART": true, "STRPOS": true, "OVERLAY": true, "TRANSLATE": true, "INITCAP": true,
	"FORMAT": true, "CHR": true, "ASCII": true, "MD5": true, "SHA1": true, "SHA2": true, "ENCODE": true, "DECODE": true,
	"REGEXP_REPLACE": true, "REGEXP_SUBSTR": true, "REGEXP_INSTR": true, "LOCATE": true, "INSTR": true,
	"SUBSTRING_INDEX": true, "PRINTF": true, "CHAR": true, "UNICODE": true, "HEX": true, "QUOTE": true, "TYPEOF": true,
	// Numeric.
	"CEIL": true, "CEILING": true, "FLOOR": true, "POWER": true, "POW": true, "SQRT": true, "EXP": true,
	"LN": true, "LOG": true, "LOG2": true, "LOG10": true, "MOD": true, "SIGN": true, "TRUNC": true, "TRUNCATE": true,
	"DEGREES": true, "RADIANS": true, "PI": true, "GREATEST": true, "LEAST": true, "RAND": true, "RANDOM": true,
	// Date/time.
	"NOW": true, "DATE_TRUNC": true, "DATE_PART": true, "EXTRACT": true, "DATE_FORMAT": true, "STR_TO_DATE": true,
	"TO_CHAR": true, "TO_DATE": true, "TO_TIMESTAMP": true, "AGE": true, "MAKE_DATE": true, "MAKE_TIMESTAMP": true,
	"MAKE_TIME": true, "DATE_ADD": true, "DATE_SUB": true, "DATEDIFF": true, "TIMESTAMPDIFF": true,
	"TIMESTAMPADD": true, "UNIX_TIMESTAMP": true, "FROM_UNIXTIME": true, "CURDATE": true, "CURTIME": true,
	"UTC_TIMESTAMP": true, "CONVERT_TZ": true, "DATE": true, "TIME": true, "DATETIME": true, "JULIANDAY": true,
	"STRFTIME": true, "INTERVAL": true,
	// JSON.
	"JSON_BUILD_OBJECT": true, "JSONB_BUILD_OBJECT": true, "JSON_BUILD_ARRAY": true, "JSONB_BUILD_ARRAY": true,
	"JSON_ARRAY_ELEMENTS": true, "JSONB_ARRAY_ELEMENTS": true, "JSON_ARRAY_ELEMENTS_TEXT": true,
	"JSONB_ARRAY_ELEMENTS_TEXT": true, "JSON_EACH": true, "JSONB_EACH": true, "JSON_EACH_TEXT": true,
	"JSONB_EACH_TEXT": true, "JSON_TYPEOF": true, "JSONB_TYPEOF": true, "JSON_ARRAY_LENGTH": true,
	"JSONB_ARRAY_LENGTH": true, "JSON_EXTRACT_PATH": true, "JSONB_EXTRACT_PATH": true,
	"JSON_EXTRACT_PATH_TEXT": true, "JSONB_EXTRACT_PATH_TEXT": true, "JSONB_SET": true, "JSONB_INSERT": true,
	"JSONB_PRETTY": true, "ROW_TO_JSON": true, "TO_JSON": true, "TO_JSONB": true, "ARRAY_TO_JSON": true,
	"JSON_OBJECT": true, "JSON_ARRAY": true, "JSON_EXTRACT": true, "JSON_UNQUOTE": true, "JSON_CONTAINS": true,
	"JSON_LENGTH": true, "JSON_KEYS": true, "JSON_TYPE": true,
	// Window functions.
	"ROW_NUMBER": true, "RANK": true, "DENSE_RANK": true, "PERCENT_RANK": true, "CUME_DIST": true, "NTILE": true,
	"LAG": true, "LEAD": true, "FIRST_VALUE": true, "LAST_VALUE": true, "NTH_VALUE": true,
	// Constructors and keywords that cannot be unquoted function names.
	"ARRAY": true, "ROW": true, "UNNEST": true, "GROUPING": true, "WITHIN": true, "POSITION": true,
	"IN": true, "EXISTS": true, "AS": true, "OVER": true, "FILTER": true, "SELECT": true,
	"AND": true, "OR": true, "NOT": true, "ON": true, "WHERE": true, "FROM": true, "JOIN": true, "LATERAL": true,
	"USING": true, "VALUES": true, "WHEN": true, "THEN": true, "ELSE": true, "CASE": true,
	"HAVING": true, "UNION": true, "INTERSECT": true, "EXCEPT": true, "ALL": true, "ANY": true, "SOME": true,
	"DISTINCT": true,
}

// ValidateQuery intentionally supports a conservative SQL subset. Protocol-level
// preparation and read-only transactions independently enforce statement isolation.
func ValidateQuery(text string, write bool) error {
	if len(text) == 0 || len(text) > QueryMaxSQL {
		return errors.New("SQL must contain 1 to 32768 bytes")
	}
	var words []string
	for i := 0; i < len(text); {
		c := text[i]
		if c == '\'' || c == '"' || c == '`' {
			quote := c
			i++
			closed := false
			for i < len(text) {
				if text[i] == '\\' || text[i] == 0 {
					return errors.New("backslash escapes are not supported")
				}
				if text[i] == quote {
					i++
					if i < len(text) && text[i] == quote {
						i++
						continue
					}
					closed = true
					break
				}
				i++
			}
			if !closed {
				return errors.New("unterminated SQL string or identifier")
			}
			if strings.HasPrefix(strings.TrimSpace(text[i:]), "(") {
				return errors.New("quoted function calls are not supported")
			}
			continue
		}
		if c == ';' {
			if strings.TrimSpace(text[i+1:]) != "" {
				return errors.New("execute one statement at a time")
			}
			break
		}
		if c == '\\' || c == '$' || c == 0 || c == '#' || (i+1 < len(text) && ((c == '-' && text[i+1] == '-') || (c == '/' && text[i+1] == '*'))) {
			return errors.New("comments, dollar quoting and client commands are not supported")
		}
		if unicode.IsLetter(rune(c)) || c == '_' {
			j := i + 1
			for j < len(text) && (unicode.IsLetter(rune(text[j])) || unicode.IsDigit(rune(text[j])) || text[j] == '_') {
				j++
			}
			word := strings.ToUpper(text[i:j])
			if !write && strings.HasPrefix(strings.TrimSpace(text[j:]), "(") {
				if !readCallAllowed[word] || (i > 0 && strings.HasSuffix(strings.TrimSpace(text[:i]), ".")) {
					return errors.New("function is outside the read-only SQL subset")
				}
			}
			words = append(words, word)
			i = j
		} else {
			i++
		}
	}
	if len(words) == 0 {
		return errors.New("SQL statement is required")
	}
	switch words[0] {
	case "SELECT", "WITH":
	case "INSERT", "UPDATE", "DELETE":
		if !write {
			return errors.New("use confirmed write mode for mutations")
		}
	default:
		return errors.New("only SELECT, WITH, INSERT, UPDATE and DELETE are supported")
	}
	// These features escape a single data statement (files, sessions, transactions,
	// external connections or executable code). They are deliberately out of scope.
	for _, w := range words {
		if (!write || words[0] == "WITH") && (w == "INSERT" || w == "UPDATE" || w == "DELETE") {
			return errors.New("mutations in read mode or WITH are not supported")
		}
		switch w {
		case "INTO", "OUTFILE", "DUMPFILE", "LOAD_FILE", "SLEEP", "BENCHMARK", "SET_CONFIG", "DBLINK", "COPY", "CALL", "DO", "PRAGMA", "ATTACH", "DETACH", "BEGIN", "COMMIT", "ROLLBACK", "SET", "RESET", "CREATE", "ALTER", "DROP", "GRANT", "REVOKE", "VACUUM", "LOAD_EXTENSION":
			// INSERT INTO and UPDATE SET are the only allowed occurrences.
			if (w == "INTO" && write && words[0] == "INSERT") || (w == "SET" && write && words[0] == "UPDATE") {
				continue
			}
			return errors.New("administrative SQL is not supported")
		}
		if strings.HasPrefix(w, "PG_") || strings.HasPrefix(w, "LO_") {
			return errors.New("server administration functions are not supported")
		}
	}
	return nil
}

// queryErrorCode classifies engine rejections that cannot have committed a
// single statement. It returns only a stable class, never engine text.
func queryErrorCode(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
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
	var my *mysql.MySQLError
	if errors.As(err, &my) {
		switch my.Number {
		case 1064:
			return "syntax_error"
		case 1044, 1045, 1142, 1143, 1227:
			return "permission_denied"
		case 1146, 1054, 1305, 1109, 1051, 1046:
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
	if _, busy := r.active.LoadOrStore(q.GetContainerId(), true); busy {
		return fail("busy")
	}
	defer r.active.Delete(q.GetContainerId())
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
	out := &QueryResult{Columns: []string{}, Rows: [][]*string{}, Mode: "read"}
	if q.GetWrite() {
		out.Mode = "write"
	}
	switch q.GetKind() {
	case "postgres":
		addr, e := backend(c, "5432/tcp")
		if e != nil {
			return fail("unavailable")
		}
		err = queryPostgres(ctx, addr, env, q, out)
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
		return errors.New("result too large")
	}
	out.jsonBytes = len(raw)
	return nil
}

func appendQueryRow(out *QueryResult, values []any) error {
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
			return errors.New("result too large")
		}
		row[i] = &s
	}
	raw, err := json.Marshal(row)
	added := len(raw)
	if len(out.Rows) > 0 {
		added++ // Comma between rows; the envelope already includes [].
	}
	if err != nil || added > maxOutput-out.jsonBytes {
		return errors.New("result too large")
	}
	out.jsonBytes += added
	out.Rows = append(out.Rows, row)
	return nil
}
func queryPostgres(ctx context.Context, addr string, env map[string]string, q *agentpb.DatabaseQuery, out *QueryResult) error {
	cfg, err := pgconn.ParseConfig("")
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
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
	cfg.ConnectTimeout = 3 * time.Second
	cfg.DialFunc = queryDial
	cfg.RuntimeParams = map[string]string{"search_path": "pg_catalog,public", "statement_timeout": "8000", "lock_timeout": "1000", "default_transaction_read_only": "on"}
	if q.GetWrite() {
		cfg.RuntimeParams["default_transaction_read_only"] = "off"
	}
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	// Closing the socket aborts any uncommitted transaction without draining a
	// failed/oversized result. Bound Terminate too, including on canceled queries.
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Conn().Close()
		_ = conn.Close(closeCtx)
	}()
	begin := "BEGIN READ ONLY"
	if q.GetWrite() {
		begin = "BEGIN READ WRITE"
	}
	if _, err = conn.ExecParams(ctx, begin, nil, nil, nil, nil).Close(); err != nil {
		return err
	}
	// Parse rejects multiple statements. Nil result formats request PostgreSQL
	// text representations, preserving NULL and integers without type codecs.
	rows := conn.ExecParams(ctx, q.GetSql(), nil, nil, nil, nil)
	for _, f := range rows.FieldDescriptions() {
		out.Columns = append(out.Columns, f.Name)
	}
	if err = initQueryBudget(out); err != nil {
		return err
	}
	for rows.NextRow() {
		values := make([]any, len(rows.Values()))
		for i, v := range rows.Values() {
			if v != nil {
				values[i] = v
			}
		}
		if err = appendQueryRow(out, values); err != nil {
			return err
		}
		if out.Truncated {
			break
		}
	}
	// Close drains through ReadyForQuery, including deferred errors. Its reads
	// remain bounded by the query context, socket deadline and wire budget.
	tag, err := rows.Close()
	if err != nil {
		return err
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
		return errors.New("transaction did not commit")
	}
	return err
}
func queryMySQL(ctx context.Context, addr string, env map[string]string, q *agentpb.DatabaseQuery, out *QueryResult) error {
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
	cfg.MaxAllowedPacket = maxOutput
	cfg.DialFunc = queryDial
	cfg.AllowAllFiles = false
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
	// Close drains rows omitted by truncation; errors can arrive only then.
	if err = rows.Close(); err != nil {
		return err
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if q.GetWrite() {
		return tx.Commit()
	}
	return nil
}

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
		return errors.New("result too large")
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
}

func (c *queryConn) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		return 0, errors.New("database wire result too large")
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.Conn.Read(p)
	c.remaining -= int64(n)
	return n, err
}
func queryDial(ctx context.Context, network, addr string) (net.Conn, error) {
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
