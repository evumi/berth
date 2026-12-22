package dbbrowse

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

func TestQueryValidation(t *testing.T) {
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
			err := ValidateQuery(tc.sql, tc.write)
			if (err == nil) != tc.ok {
				t.Fatalf("allowed=%v err=%v", tc.ok, err)
			}
		})
	}
}
func TestQueryErrorCode(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&pgconn.PgError{Code: "42601"}, "syntax_error"},
		{&pgconn.PgError{Code: "42501"}, "permission_denied"},
		{&pgconn.PgError{Code: "42P01"}, "query_error"},
		{&pgconn.PgError{Code: "57014"}, "timeout"},
		{&mysql.MySQLError{Number: 1064}, "syntax_error"},
		{&mysql.MySQLError{Number: 1142}, "permission_denied"},
		{&mysql.MySQLError{Number: 1146}, "query_error"},
		{&mysql.MySQLError{Number: 3024}, "timeout"},
		{errors.New("network"), ""},
	} {
		if got := queryErrorCode(tc.err); got != tc.want {
			t.Fatalf("%v: got %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestQueryRowBoundsAndNull(t *testing.T) {
	out := &QueryResult{DatabaseQueryResult: core.DatabaseQueryResult{Columns: []string{"value"}, Rows: [][]*string{}, Mode: "read"}}
	if err := appendQueryRow(out, []any{nil}); err != nil || out.Rows[0][0] != nil {
		t.Fatal("NULL lost")
	}
	for range QueryMaxRows {
		if err := appendQueryRow(out, []any{"value"}); err != nil {
			t.Fatal(err)
		}
	}
	if !out.Truncated || len(out.Rows) != QueryMaxRows {
		t.Fatal("row limit lost")
	}
	out.Rows = nil
	if appendQueryRow(out, []any{strings.Repeat("x", maxOutput)}) == nil {
		t.Fatal("byte limit lost")
	}
}
func TestLibSQLQueryTransportAndErrors(t *testing.T) {
	sql := "SELECT 'private-value'"
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/pipeline" || r.Header.Get("Authorization") != "Bearer scoped-ro-token" {
			t.Error("transport scope lost")
		}
		var body struct {
			Requests []struct {
				Type string
				Stmt struct{ SQL string }
			}
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Requests[0].Stmt.SQL != sql {
			t.Error("SQL changed in transit")
		}
		if fail {
			w.Write([]byte(`{"results":[{"type":"error","error":{"message":"private-value secret-password"}}]}`))
			return
		}
		w.Write([]byte(`{"results":[{"type":"ok","response":{"result":{"cols":[{"name":"n"}],"rows":[[{"type":"null"}],[{"type":"integer","value":"9007199254740993"}]],"affected_row_count":0}}}]}`))
	}))
	defer srv.Close()
	q := &agentpb.DatabaseQuery{Sql: sql, Token: "scoped-ro-token"}
	out := &QueryResult{}
	if err := queryLibSQL(context.Background(), strings.TrimPrefix(srv.URL, "http://"), q, out); err != nil {
		t.Fatal(err)
	}
	if out.Rows[0][0] != nil || *out.Rows[1][0] != "9007199254740993" {
		t.Fatal("typed value lost")
	}
	fail = true
	if err := queryLibSQL(context.Background(), strings.TrimPrefix(srv.URL, "http://"), q, &QueryResult{}); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal("error was not sanitized")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if queryLibSQL(ctx, strings.TrimPrefix(srv.URL, "http://"), q, &QueryResult{}) == nil {
		t.Fatal("cancel ignored")
	}
}

// This is a wire peer, not a database: every statement must arrive as one
// Parse/Bind/Describe/Execute/Sync exchange, with text result formats.
func postgresQueryPeer(t *testing.T, respond func(*pgproto3.Backend, int, string) bool) (string, <-chan []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	done := make(chan []string, 1)
	go func() {
		var statements []string
		defer func() { done <- statements }()
		c, err := ln.Accept()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		defer ln.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		peer := pgproto3.NewBackend(c, c)
		msg, err := peer.ReceiveStartupMessage()
		if err != nil {
			t.Error(err)
			return
		}
		startup, ok := msg.(*pgproto3.StartupMessage)
		if !ok {
			t.Errorf("expected plaintext startup, got %T", msg)
			return
		}
		for key, want := range map[string]string{"user": "managed-user", "database": "managed-db", "search_path": "pg_catalog,public", "statement_timeout": "8000", "lock_timeout": "1000"} {
			if startup.Parameters[key] != want {
				t.Errorf("startup %s = %q, want %q", key, startup.Parameters[key], want)
			}
		}
		peer.Send(&pgproto3.AuthenticationOk{})
		peer.Send(&pgproto3.BackendKeyData{ProcessID: 123, SecretKey: []byte{0, 0, 0x01, 0xc8}})
		peer.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if err = peer.Flush(); err != nil {
			t.Error(err)
			return
		}
		for {
			msg, err = peer.Receive()
			if err != nil {
				return // Client closes failed transactions without another command.
			}
			if _, ok := msg.(*pgproto3.Terminate); ok {
				return
			}
			parse, ok := msg.(*pgproto3.Parse)
			if !ok {
				t.Errorf("expected extended Parse, got %T", msg)
				return
			}
			sql := parse.Query
			statements = append(statements, sql)
			if len(statements) == 1 {
				want := "on"
				if sql == "BEGIN READ WRITE" {
					want = "off"
				}
				if startup.Parameters["default_transaction_read_only"] != want {
					t.Errorf("startup read-only default disagrees with %s", sql)
				}
			}
			for _, kind := range []string{"bind", "describe", "execute", "sync"} {
				msg, err = peer.Receive()
				if err != nil {
					t.Error(err)
					return
				}
				valid := false
				switch m := msg.(type) {
				case *pgproto3.Bind:
					valid = kind == "bind" && len(m.Parameters) == 0 && len(m.ResultFormatCodes) == 0
				case *pgproto3.Describe:
					valid = kind == "describe" && m.ObjectType == 'P'
				case *pgproto3.Execute:
					valid = kind == "execute"
				case *pgproto3.Sync:
					valid = kind == "sync"
				}
				if !valid {
					t.Errorf("expected %s in text-only exchange, got %#v", kind, msg)
					return
				}
			}
			peer.Send(&pgproto3.ParseComplete{})
			peer.Send(&pgproto3.BindComplete{})
			if !respond(peer, len(statements)-1, sql) {
				return
			}
		}
	}()
	return ln.Addr().String(), done
}

func postgresCommand(peer *pgproto3.Backend, tag string, status byte) {
	peer.Send(&pgproto3.NoData{})
	peer.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
	peer.Send(&pgproto3.ReadyForQuery{TxStatus: status})
}

func TestPostgresQueryExtendedTransactions(t *testing.T) {
	for _, tc := range []struct {
		name, sql, tag string
		write          bool
		fail           string
		rowCount       int
		affected       int64
	}{
		{name: "read text and null", sql: "SELECT n FROM data", tag: "SELECT 2", rowCount: 2},
		{name: "write returning", sql: "UPDATE data SET n=1 RETURNING n", tag: "UPDATE 2", write: true, rowCount: 2, affected: 2},
		{name: "write no rows", sql: "DELETE FROM data", tag: "DELETE 7", write: true, affected: 7},
		{name: "truncate then commit", sql: "UPDATE data SET n=1 RETURNING n", tag: "UPDATE 202", write: true, rowCount: 202, affected: 202},
		{name: "begin failure", sql: "DELETE FROM data", write: true, fail: "begin"},
		{name: "parse rejects multiple statements", sql: "DELETE FROM data; DELETE FROM other", write: true, fail: "query"},
		{name: "deferred error after command", sql: "DELETE FROM data", tag: "DELETE 7", write: true, fail: "deferred"},
		{name: "error after truncated rows", sql: "UPDATE data SET n=1 RETURNING n", tag: "UPDATE 202", write: true, rowCount: 202, fail: "deferred"},
		{name: "commit error", sql: "DELETE FROM data", tag: "DELETE 7", write: true, fail: "commit"},
		{name: "commit returns rollback", sql: "DELETE FROM data", tag: "DELETE 7", write: true, fail: "rollback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Existing environment-derived defaults cannot override managed routing,
			// credentials, TLS choice or the fixed session restrictions.
			t.Setenv("PGHOST", "unreachable.invalid")
			t.Setenv("PGUSER", "ambient-user")
			t.Setenv("PGDATABASE", "ambient-db")
			t.Setenv("PGSSLMODE", "require")
			t.Setenv("PGOPTIONS", "-c search_path=evil")
			addr, done := postgresQueryPeer(t, func(peer *pgproto3.Backend, step int, sql string) bool {
				if step == 0 && tc.fail == "begin" || step == 1 && tc.fail == "query" || step == 2 && tc.fail == "commit" {
					peer.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "42601", Message: "rejected"})
					peer.Send(&pgproto3.ReadyForQuery{TxStatus: 'E'})
				} else if step == 0 {
					postgresCommand(peer, "BEGIN", 'T')
				} else if step == 1 {
					if tc.rowCount > 0 {
						peer.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("n"), DataTypeOID: 20, DataTypeSize: 8, TypeModifier: -1}}})
						peer.Send(&pgproto3.DataRow{Values: [][]byte{nil}})
						for i := 1; i < tc.rowCount; i++ {
							peer.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("9223372036854775807")}})
						}
					} else {
						peer.Send(&pgproto3.NoData{})
					}
					peer.Send(&pgproto3.CommandComplete{CommandTag: []byte(tc.tag)})
					if tc.fail == "deferred" {
						peer.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "23505", Message: "deferred constraint"})
					}
					peer.Send(&pgproto3.ReadyForQuery{TxStatus: 'T'})
				} else {
					tag := sql
					if tc.fail == "rollback" {
						tag = "ROLLBACK"
					}
					postgresCommand(peer, tag, 'I')
				}
				return peer.Flush() == nil
			})
			out := &QueryResult{}
			err := queryPostgres(context.Background(), addr, map[string]string{"POSTGRES_USER": "managed-user", "POSTGRES_DB": "managed-db"}, &agentpb.DatabaseQuery{Sql: tc.sql, Write: tc.write}, out)
			if (err != nil) != (tc.fail != "") {
				t.Fatalf("err=%v, fail=%s", err, tc.fail)
			}
			statements := <-done
			begin, end := "BEGIN READ ONLY", "ROLLBACK"
			if tc.write {
				begin, end = "BEGIN READ WRITE", "COMMIT"
			}
			want := []string{begin, tc.sql, end}
			switch tc.fail {
			case "begin":
				want = want[:1]
			case "query", "deferred":
				want = want[:2]
			}
			if !reflect.DeepEqual(statements, want) {
				t.Fatalf("statements = %q, want %q", statements, want)
			}
			if tc.fail != "" {
				return
			}
			if out.AffectedRows != tc.affected || len(out.Rows) != min(tc.rowCount, QueryMaxRows) || out.Truncated != (tc.rowCount > QueryMaxRows) {
				t.Fatalf("unexpected result: %+v", out)
			}
			if tc.rowCount > 0 && (out.Columns[0] != "n" || out.Rows[0][0] != nil || *out.Rows[1][0] != "9223372036854775807") {
				t.Fatalf("text/null changed: %+v", out)
			}
		})
	}
}

// pgx 5.8+ reads these from the environment too; each one, honored, would make the
// plaintext, trust-auth managed connection fail.
func TestPostgresQueryIgnoresAmbientProtocolSettings(t *testing.T) {
	t.Setenv("PGCHANNELBINDING", "require")
	t.Setenv("PGMINPROTOCOLVERSION", "3.2")
	t.Setenv("PGMAXPROTOCOLVERSION", "3.2")
	t.Setenv("PGREQUIREAUTH", "scram-sha-256")
	t.Setenv("PGSSLCERTMODE", "require")
	t.Setenv("PGSSLNEGOTIATION", "direct")
	addr, done := postgresQueryPeer(t, func(peer *pgproto3.Backend, step int, sql string) bool {
		if step == 1 {
			postgresCommand(peer, "SELECT 0", 'T')
		} else {
			postgresCommand(peer, sql, 'T')
		}
		return peer.Flush() == nil
	})
	out := &QueryResult{}
	if err := queryPostgres(context.Background(), addr, map[string]string{"POSTGRES_USER": "managed-user", "POSTGRES_DB": "managed-db"}, &agentpb.DatabaseQuery{Sql: "SELECT 1"}, out); err != nil {
		t.Fatal(err)
	}
	if got := <-done; !reflect.DeepEqual(got, []string{"BEGIN READ ONLY", "SELECT 1", "ROLLBACK"}) {
		t.Fatalf("statements = %q", got)
	}
}

func TestPostgresQueryFailureClosesWithoutCommit(t *testing.T) {
	for _, mode := range []string{"result limit", "wire limit", "cancel rows", "cancel drain"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			addr, done := postgresQueryPeer(t, func(peer *pgproto3.Backend, step int, sql string) bool {
				if step == 0 {
					postgresCommand(peer, "BEGIN", 'T')
					return peer.Flush() == nil
				}
				if step != 1 {
					t.Errorf("unexpected statement after failure: %s", sql)
					return false
				}
				peer.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("n"), DataTypeOID: 25}}})
				switch mode {
				case "result limit":
					peer.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(strings.Repeat("x", maxOutput))}})
				case "wire limit":
					// Draining truncated rows must still enforce the inbound budget.
					for range QueryMaxRows + 1 {
						peer.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("x")}})
					}
					for range 300 {
						peer.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(strings.Repeat("x", 4096))}})
					}
				case "cancel drain":
					for range QueryMaxRows + 1 {
						peer.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("x")}})
					}
				}
				if err := peer.Flush(); err != nil {
					return false
				}
				if strings.HasPrefix(mode, "cancel") {
					cancel()
				}
				// Never send CommandComplete/ReadyForQuery: a result-limit error
				// must close promptly rather than block in ResultReader.Close.
				return true
			})
			start := time.Now()
			err := queryPostgres(ctx, addr, map[string]string{"POSTGRES_USER": "managed-user", "POSTGRES_DB": "managed-db"}, &agentpb.DatabaseQuery{Sql: "UPDATE data SET n=1 RETURNING n", Write: true}, &QueryResult{})
			if err == nil {
				t.Fatal("expected failure")
			}
			if time.Since(start) > 2*time.Second {
				t.Fatalf("failure blocked: %v", err)
			}
			if statements := <-done; len(statements) != 2 {
				t.Fatalf("unexpected statements: %q", statements)
			}
		})
	}
}

func TestQueryJSONBudget(t *testing.T) {
	out := &QueryResult{DatabaseQueryResult: core.DatabaseQueryResult{Columns: []string{"<column>\"\n "}, Rows: [][]*string{}, Mode: "write"}}
	for _, values := range [][]any{{nil, "<&>\"\n ", []byte{0xff}}, {"second", ""}} {
		if err := appendQueryRow(out, values); err != nil {
			t.Fatal(err)
		}
		check := *out
		check.AffectedRows, check.DurationMS = -1<<63, -1<<63
		raw, err := json.Marshal(check)
		if err != nil || len(raw) != out.jsonBytes {
			t.Fatalf("budget=%d actual=%d err=%v", out.jsonBytes, len(raw), err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != 6 {
			t.Fatalf("internal budget leaked: %s", raw)
		}
	}
	// Exactly fill the reserved envelope, including the next row's comma,
	// brackets and string quotes, then reject a row that exceeds it by one byte.
	remaining := maxOutput - out.jsonBytes
	if err := appendQueryRow(out, []any{strings.Repeat("x", remaining-5)}); err != nil {
		t.Fatal(err)
	}
	if out.jsonBytes != maxOutput {
		t.Fatalf("budget=%d", out.jsonBytes)
	}
	if err := appendQueryRow(out, []any{}); err == nil {
		t.Fatal("accepted excess row")
	}
	for _, delta := range []int{0, 1} {
		out := &QueryResult{DatabaseQueryResult: core.DatabaseQueryResult{Columns: []string{"c"}, Rows: [][]*string{}, Mode: "read"}}
		if err := initQueryBudget(out); err != nil {
			t.Fatal(err)
		}
		err := appendQueryRow(out, []any{strings.Repeat("x", maxOutput-out.jsonBytes-4+delta)})
		if (err != nil) != (delta == 1) {
			t.Fatalf("delta=%d err=%v", delta, err)
		}
	}
	out = &QueryResult{DatabaseQueryResult: core.DatabaseQueryResult{Columns: []string{strings.Repeat("<", maxOutput/6)}, Rows: [][]*string{}}}
	if initQueryBudget(out) == nil {
		t.Fatal("escaped columns escaped budget")
	}
}

type mysqlTestColumn struct {
	name    string
	kind    byte
	charset uint16
	flags   uint16
	value   []byte
}

// Speak the real MySQL protocol so charset/flags classification and errors in
// the driver's Close drain are exercised, rather than imitated by a SQL mock.
func mysqlQueryPeer(t *testing.T, columns []mysqlTestColumn, count int, failDrain bool) (string, <-chan []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	done := make(chan []string, 1)
	go func() {
		var commands []string
		defer func() { done <- commands }()
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		write := func(seq byte, p []byte) error {
			_, err := c.Write(append([]byte{byte(len(p)), byte(len(p) >> 8), byte(len(p) >> 16), seq}, p...))
			return err
		}
		read := func() ([]byte, error) {
			var h [4]byte
			if _, err := io.ReadFull(c, h[:]); err != nil {
				return nil, err
			}
			p := make([]byte, int(h[0])|int(h[1])<<8|int(h[2])<<16)
			_, err := io.ReadFull(c, p)
			return p, err
		}
		caps := uint32(1<<0 | 1<<2 | 1<<9 | 1<<13 | 1<<15 | 1<<19)
		hello := append([]byte{10}, []byte("8.0.36\x00")...)
		hello = binary.LittleEndian.AppendUint32(hello, 1)
		hello = append(hello, []byte("12345678\x00")...)
		hello = binary.LittleEndian.AppendUint16(hello, uint16(caps))
		hello = append(hello, 45, 2, 0)
		hello = binary.LittleEndian.AppendUint16(hello, uint16(caps>>16))
		hello = append(hello, 21)
		hello = append(hello, make([]byte, 10)...)
		hello = append(hello, []byte("abcdefghijkl\x00mysql_native_password\x00")...)
		if write(0, hello) != nil {
			return
		}
		if _, err = read(); err != nil {
			return
		}
		ok := []byte{0, 0, 0, 2, 0, 0, 0}
		if write(2, ok) != nil {
			return
		}
		colPacket := func(col mysqlTestColumn) []byte {
			var p []byte
			for _, s := range []string{"def", "", "", "", col.name, ""} {
				p = append(p, byte(len(s)))
				p = append(p, s...)
			}
			p = append(p, 12)
			p = binary.LittleEndian.AppendUint16(p, col.charset)
			p = binary.LittleEndian.AppendUint32(p, 255)
			p = append(p, col.kind)
			p = binary.LittleEndian.AppendUint16(p, col.flags)
			return append(p, 0, 0, 0)
		}
		eof := []byte{0xfe, 0, 0, 2, 0}
		for {
			p, err := read()
			if err != nil || len(p) == 0 {
				return
			}
			switch p[0] {
			case 1:
				return
			case 3:
				commands = append(commands, string(p[1:]))
				if write(1, ok) != nil {
					return
				}
			case 22:
				commands = append(commands, string(p[1:]))
				prep := []byte{0, 1, 0, 0, 0, byte(len(columns)), 0, 0, 0, 0, 0, 0}
				if write(1, prep) != nil {
					return
				}
				seq := byte(2)
				for _, col := range columns {
					if write(seq, colPacket(col)) != nil {
						return
					}
					seq++
				}
				if write(seq, eof) != nil {
					return
				}
			case 23:
				seq := byte(1)
				if write(seq, []byte{byte(len(columns))}) != nil {
					return
				}
				seq++
				for _, col := range columns {
					if write(seq, colPacket(col)) != nil {
						return
					}
					seq++
				}
				if write(seq, eof) != nil {
					return
				}
				seq++
				for range count {
					row := make([]byte, 1+(len(columns)+9)/8)
					for i, col := range columns {
						if col.value == nil {
							row[1+(i+2)/8] |= 1 << ((i + 2) % 8)
							continue
						}
						row = append(row, byte(len(col.value)))
						row = append(row, col.value...)
					}
					if write(seq, row) != nil {
						return
					}
					seq++
				}
				if failDrain {
					if write(seq, append([]byte{0xff, 0x28, 0x04, '#', 'H', 'Y', '0', '0', '0'}, []byte("deferred failure")...)) != nil {
						return
					}
				} else if write(seq, eof) != nil {
					return
				}
			case 25: // Statement close has no response.
			default:
				t.Errorf("unexpected MySQL command %d", p[0])
				return
			}
		}
	}()
	return ln.Addr().String(), done
}

func TestMySQLTruncatedDrainError(t *testing.T) {
	for _, write := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("write=%v/fail=%v", write, fail), func(t *testing.T) {
				addr, done := mysqlQueryPeer(t, []mysqlTestColumn{{name: "v", kind: 253, charset: 45, value: []byte("ok")}}, QueryMaxRows+2, fail)
				out := &QueryResult{DatabaseQueryResult: core.DatabaseQueryResult{Mode: "read"}}
				if write {
					out.Mode = "write"
				}
				err := queryMySQL(context.Background(), addr, nil, &agentpb.DatabaseQuery{Sql: "SELECT v", Write: write}, out)
				// A read never drains the rows past the limit, so an error there is not seen.
				if (err != nil) != (fail && write) {
					t.Fatalf("err=%v fail=%v", err, fail)
				}
				commands := <-done
				committed := false
				for _, command := range commands {
					if command == "COMMIT" {
						committed = true
					}
				}
				if committed != (write && !fail) {
					t.Fatalf("commands=%q", commands)
				}
				if !out.Truncated || len(out.Rows) != QueryMaxRows {
					t.Fatalf("rows=%d truncated=%v", len(out.Rows), out.Truncated)
				}
			})
		}
	}
}

func TestMySQLBinaryColumnEncoding(t *testing.T) {
	var columns []mysqlTestColumn
	var wants []*string
	for _, kind := range []byte{15, 253, 254, 249, 250, 251, 252} {
		for _, charset := range []uint16{63, 45, 46} {
			value := []byte("文本<&>")
			want := string(value)
			if charset == 63 {
				value = []byte{0, 0xff, 0x80, 'a'}
				want = "0x" + hex.EncodeToString(value)
			}
			columns = append(columns, mysqlTestColumn{name: "v", kind: kind, charset: charset, flags: 128, value: value})
			wants = append(wants, &want)
		}
	}
	columns = append(columns, mysqlTestColumn{name: "null", kind: 252, charset: 63}, mysqlTestColumn{name: "empty", kind: 252, charset: 63, value: []byte{}})
	empty := "0x"
	wants = append(wants, nil, &empty)
	addr, done := mysqlQueryPeer(t, columns, 1, false)
	out := &QueryResult{}
	if err := queryMySQL(context.Background(), addr, nil, &agentpb.DatabaseQuery{Sql: "SELECT v"}, out); err != nil {
		t.Fatal(err)
	}
	<-done
	if !reflect.DeepEqual(out.Rows, [][]*string{wants}) {
		t.Fatalf("got=%v want=%v", out.Rows, wants)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var decoded QueryResult
	if err = json.Unmarshal(raw, &decoded); err != nil || !reflect.DeepEqual(decoded.Rows, out.Rows) {
		t.Fatalf("JSON roundtrip lost data: %s %v", raw, err)
	}
	for i, col := range columns {
		if col.charset == 63 && col.value != nil {
			value, err := hex.DecodeString(strings.TrimPrefix(*decoded.Rows[0][i], "0x"))
			if err != nil || !bytes.Equal(value, col.value) {
				t.Fatalf("binary roundtrip failed: %x %v", value, err)
			}
		}
	}
}

func TestLibSQLQueryTruncates(t *testing.T) {
	rows := make([][]map[string]string, QueryMaxRows+100)
	for i := range rows {
		rows[i] = []map[string]string{{"type": "integer", "value": "1"}}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{"type": "ok", "response": map[string]any{"result": map[string]any{"cols": []any{map[string]string{"name": "n"}}, "rows": rows}}}}})
	}))
	defer srv.Close()
	out := &QueryResult{}
	if err := queryLibSQL(context.Background(), strings.TrimPrefix(srv.URL, "http://"), &agentpb.DatabaseQuery{Sql: "SELECT n"}, out); err != nil {
		t.Fatal(err)
	}
	if !out.Truncated || len(out.Rows) != QueryMaxRows {
		t.Fatalf("rows=%d truncated=%v", len(out.Rows), out.Truncated)
	}
}

func TestQueryPreExecutionErrors(t *testing.T) {
	r := &Runner{} // No Docker client: these paths must not inspect or execute.
	for _, tc := range []struct{ sql, code string }{{"DROP TABLE secret", "invalid"}, {"SELECT 1", "busy"}} {
		r.active.Store("ctr", true)
		res, err := r.Query(context.Background(), &agentpb.DatabaseQuery{ContainerId: "ctr", Sql: tc.sql, Write: true})
		if err != nil || res.GetErrorCode() != tc.code {
			t.Fatalf("result=%v err=%v", res, err)
		}
	}
}
