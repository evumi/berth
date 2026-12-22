package dbbrowse

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/moby/moby/client"
)

// fakeDBRunner is a Runner whose Docker API reports a scoped database container with
// the given backend, so Query reaches the wire peer the same way it does in production.
func fakeDBRunner(t *testing.T, port string, env []string, addr string) *Runner {
	t.Helper()
	host, hostPort, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	cli, err := client.New(client.WithHost("http://docker.invalid"), client.WithAPIVersion("1.52"), client.WithHTTPClient(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		labels := map[string]string{"berth.org": "o", "berth.service": "s", "berth.env": "e", "berth.instance": "i"}
		b, _ := json.Marshal(map[string]any{
			"Id":              "ctr",
			"Config":          map[string]any{"Labels": labels, "Env": env},
			"State":           map[string]any{"Running": true},
			"NetworkSettings": map[string]any{"Ports": map[string]any{port: []map[string]string{{"HostIp": host, "HostPort": hostPort}}}},
		})
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(b))}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return &Runner{Docker: cli}
}

func queryAs(r *Runner, kind, sql string, write bool) (*agentpb.DatabaseQueryResult, error) {
	return r.Query(context.Background(), &agentpb.DatabaseQuery{ContainerId: "ctr", OrgId: "o", ServiceId: "s", EnvironmentId: "e", InstanceId: "i", Kind: kind, Sql: sql, Write: write})
}

// hugeDataRow announces a DataRow of n body bytes and sends only a few of them, as a peer
// would when a single value is far larger than anything the agent can return.
type hugeDataRow struct{ n int }

func (hugeDataRow) Backend()            {}
func (hugeDataRow) Decode([]byte) error { return nil }
func (m hugeDataRow) Encode(dst []byte) ([]byte, error) {
	dst = append(dst, 'D')
	dst = binary.BigEndian.AppendUint32(dst, uint32(m.n+4))
	return append(dst, 0, 1, 0, 0), nil
}

var _ pgproto3.BackendMessage = hugeDataRow{}

func TestPostgresReadKeepsRowsWhenResultIsTooLarge(t *testing.T) {
	big := strings.Repeat("x", 4096)
	for _, tc := range []struct {
		name     string
		send     func(*pgproto3.Backend)
		wantRows int // 0: the failure code is expected instead
	}{
		{"rows beyond the byte budget", func(p *pgproto3.Backend) {
			for range 300 {
				p.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(big)}})
			}
		}, -1},
		{"rows beyond the limit then more than the wire budget", func(p *pgproto3.Backend) {
			for range QueryMaxRows + 1 {
				p.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("x")}})
			}
			for range 300 {
				p.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(big)}})
			}
		}, QueryMaxRows},
		{"one value over the message limit after small rows", func(p *pgproto3.Backend) {
			for range 3 {
				p.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("x")}})
			}
			p.Send(hugeDataRow{n: maxOutput + 1})
		}, 3},
		{"first value over the message limit", func(p *pgproto3.Backend) {
			p.Send(hugeDataRow{n: maxOutput + 1})
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, done := postgresQueryPeer(t, func(peer *pgproto3.Backend, step int, sql string) bool {
				if step == 0 {
					postgresCommand(peer, "BEGIN", 'T')
					return peer.Flush() == nil
				}
				peer.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("n"), DataTypeOID: 25}}})
				tc.send(peer)
				_ = peer.Flush()
				// No CommandComplete: the agent must not wait for the rest of the result.
				return false
			})
			r := fakeDBRunner(t, "5432/tcp", []string{"POSTGRES_USER=managed-user", "POSTGRES_DB=managed-db"}, addr)
			res, err := queryAs(r, "postgres", "SELECT n FROM events", false)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantRows == 0 {
				if res.GetErrorCode() != "result_too_large" {
					t.Fatalf("code = %q, want result_too_large", res.GetErrorCode())
				}
				<-done
				return
			}
			if res.GetErrorCode() != "" {
				t.Fatalf("code = %q, rows in hand were dropped", res.GetErrorCode())
			}
			var out core.DatabaseQueryResult
			if err := json.Unmarshal(res.GetJson(), &out); err != nil {
				t.Fatal(err)
			}
			if !out.Truncated || len(out.Rows) == 0 || (tc.wantRows > 0 && len(out.Rows) != tc.wantRows) {
				t.Fatalf("rows=%d truncated=%v", len(out.Rows), out.Truncated)
			}
			<-done
		})
	}
}

func TestPostgresWriteStillFailsWhenResultIsTooLarge(t *testing.T) {
	addr, done := postgresQueryPeer(t, func(peer *pgproto3.Backend, step int, sql string) bool {
		if step == 0 {
			postgresCommand(peer, "BEGIN", 'T')
			return peer.Flush() == nil
		}
		peer.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("n"), DataTypeOID: 25}}})
		for range 300 {
			peer.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(strings.Repeat("x", 4096))}})
		}
		_ = peer.Flush()
		return false
	})
	r := fakeDBRunner(t, "5432/tcp", []string{"POSTGRES_USER=managed-user", "POSTGRES_DB=managed-db"}, addr)
	res, err := queryAs(r, "postgres", "UPDATE events SET n=1 RETURNING n", true)
	if err != nil || res.GetErrorCode() == "" || len(res.GetJson()) != 0 {
		t.Fatalf("write reported a result it could not commit: %+v %v", res, err)
	}
	for _, s := range <-done {
		if s == "COMMIT" {
			t.Fatal("committed")
		}
	}
}

func TestPostgresHugeMessageIsRefusedBeforeItIsAllocated(t *testing.T) {
	addr, done := postgresQueryPeer(t, func(peer *pgproto3.Backend, step int, sql string) bool {
		if step == 0 {
			postgresCommand(peer, "BEGIN", 'T')
			return peer.Flush() == nil
		}
		peer.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("n"), DataTypeOID: 25}}})
		peer.Send(hugeDataRow{n: 256 << 20})
		_ = peer.Flush()
		return false
	})
	r := fakeDBRunner(t, "5432/tcp", []string{"POSTGRES_USER=managed-user", "POSTGRES_DB=managed-db"}, addr)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	res, err := queryAs(r, "postgres", "SELECT repeat('x', 1000000000)", false)
	runtime.ReadMemStats(&after)
	if err != nil || res.GetErrorCode() != "result_too_large" {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 64<<20 {
		t.Fatalf("allocated %d MiB for a message of 256 MiB", got>>20)
	}
	<-done
}

func TestMySQLReadKeepsRowsWhenResultIsTooLarge(t *testing.T) {
	// 30 columns of 250 bytes: about 7.5 KB a row, so the byte budget ends the result
	// long before the row limit, and the 2.2 MB the peer has queued exceeds the wire budget.
	columns := make([]mysqlTestColumn, 30)
	for i := range columns {
		columns[i] = mysqlTestColumn{name: fmt.Sprintf("c%d", i), kind: 253, charset: 45, value: bytes.Repeat([]byte("x"), 250)}
	}
	addr, done := mysqlQueryPeer(t, columns, 300, false)
	r := fakeDBRunner(t, "3306/tcp", []string{"MYSQL_USER=u", "MYSQL_DATABASE=d"}, addr)
	res, err := queryAs(r, "mysql", "SELECT * FROM events", false)
	if err != nil || res.GetErrorCode() != "" {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	var out core.DatabaseQueryResult
	if err := json.Unmarshal(res.GetJson(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Truncated || len(out.Rows) == 0 || len(out.Rows) >= QueryMaxRows {
		t.Fatalf("rows=%d truncated=%v", len(out.Rows), out.Truncated)
	}
	<-done
}

func TestMySQLWriteStillFailsWithoutCommitWhenResultIsTooLarge(t *testing.T) {
	columns := make([]mysqlTestColumn, 30)
	for i := range columns {
		columns[i] = mysqlTestColumn{name: "c" + strconv.Itoa(i), kind: 253, charset: 45, value: bytes.Repeat([]byte("x"), 250)}
	}
	addr, done := mysqlQueryPeer(t, columns, 300, false)
	out := &QueryResult{DatabaseQueryResult: core.DatabaseQueryResult{Columns: []string{}, Rows: [][]*string{}, Mode: "write"}}
	err := queryMySQL(context.Background(), addr, nil, &agentpb.DatabaseQuery{Sql: "SELECT * FROM events", Write: true}, out)
	if err == nil || !resultTooLarge(err) {
		t.Fatalf("err = %v", err)
	}
	for _, c := range <-done {
		if c == "COMMIT" {
			t.Fatal("committed")
		}
	}
}
