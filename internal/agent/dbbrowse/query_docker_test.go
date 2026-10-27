//go:build docker

package dbbrowse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// These tests require explicit, already-cached official PostgreSQL/MySQL images.
// ContainerCreate never pulls; only each test's new container and its anonymous
// volumes are removed. No application containers, named volumes or host mounts.
func TestDockerPostgresQuery(t *testing.T) {
	testDockerSQLQuery(t, "postgres", "BERTH_TEST_POSTGRES_IMAGE", "5432/tcp", []string{
		"POSTGRES_USER=app", "POSTGRES_PASSWORD=query-fixture", "POSTGRES_DB=app",
	})
}

func TestDockerMySQLQuery(t *testing.T) {
	testDockerSQLQuery(t, "mysql", "BERTH_TEST_MYSQL_IMAGE", "3306/tcp", []string{
		"MYSQL_USER=app", "MYSQL_PASSWORD=query-fixture", "MYSQL_DATABASE=app", "MYSQL_ROOT_PASSWORD=query-root-fixture",
	})
}

func testDockerSQLQuery(t *testing.T, kind, imageEnv, portName string, env []string) {
	t.Helper()
	image := os.Getenv(imageEnv)
	if image == "" {
		t.Skipf("set %s to an already-cached %s image", imageEnv, kind)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if _, err = cli.ImageInspect(ctx, image); err != nil {
		t.Fatalf("explicit test image must already be cached (no pull attempted): %v", err)
	}
	port := network.MustParsePort(portName)
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image: image, Env: env,
			Labels:       map[string]string{"berth.org": "query-test-org", "berth.service": "query-test-service", "berth.env": "query-test-env", "berth.instance": "query-test-instance"},
			ExposedPorts: network.PortSet{port: {}},
		},
		HostConfig: &container.HostConfig{
			Resources:    container.Resources{Memory: 1 << 30, NanoCPUs: 1000000000},
			PortBindings: network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: ""}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := cli.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
			t.Error(err)
		}
	}()
	if _, err = cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := cli.ContainerInspect(ctx, created.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	addr, err := backend(ins.Container, portName)
	if err != nil {
		t.Fatal(err)
	}
	credentials := make(map[string]string)
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		credentials[key] = value
	}
	native := queryPostgres
	if kind == "mysql" {
		native = queryMySQL
	}
	// Probe over the published TCP binding: MySQL's initialization server may
	// accept socket connections before the final server is ready for the agent.
	ready, stop := context.WithTimeout(ctx, 90*time.Second)
	defer stop()
	for {
		err = native(ready, addr, credentials, &agentpb.DatabaseQuery{Sql: "SELECT 1"}, &QueryResult{})
		if err == nil {
			break
		}
		select {
		case <-ready.Done():
			t.Fatalf("database did not become ready: %v", err)
		case <-time.After(250 * time.Millisecond):
		}
	}
	runner := &Runner{Docker: cli}
	request := func(sql string, write bool) *agentpb.DatabaseQuery {
		return &agentpb.DatabaseQuery{ContainerId: created.ID, InstanceId: "query-test-instance", OrgId: "query-test-org", ServiceId: "query-test-service", EnvironmentId: "query-test-env", Kind: kind, Sql: sql, Write: write}
	}
	run := func(t *testing.T, sql string, write bool) QueryResult {
		t.Helper()
		got, err := runner.Query(ctx, request(sql, write))
		if err != nil || got == nil || got.ErrorCode != "" {
			t.Fatalf("query failed: response=%v error=%v", got, err)
		}
		if len(got.Json) > maxOutput {
			t.Fatalf("response exceeded byte bound: %d", len(got.Json))
		}
		var result QueryResult
		if err := json.Unmarshal(got.Json, &result); err != nil {
			t.Fatal(err)
		}
		wantMode := "read"
		if write {
			wantMode = "write"
		}
		if result.Mode != wantMode || result.Columns == nil || result.Rows == nil {
			t.Fatalf("invalid result envelope: %+v", result)
		}
		return result
	}
	// DDL is fixture setup only, outside the workbench's supported SQL subset.
	// Client argv contains no credentials; passwords travel in the exec env.
	ddl := "CREATE TABLE query_fixture (id INTEGER PRIMARY KEY, label TEXT, payload BYTEA)"
	argv := []string{"psql", "-X", "-v", "ON_ERROR_STOP=1", "-U", "app", "-d", "app", "-c", ddl}
	execEnv := []string{"PGPASSWORD=query-fixture"}
	binaryLiteral, binaryDisplay := "decode('00ff41', 'hex')", `\x00ff41`
	if kind == "mysql" {
		ddl = "CREATE TABLE query_fixture (id INTEGER PRIMARY KEY, label MEDIUMTEXT, payload BLOB) ENGINE=InnoDB"
		argv = []string{"mysql", "-u", "app", "-D", "app", "-e", ddl}
		execEnv = []string{"MYSQL_PWD=query-fixture"}
		binaryLiteral, binaryDisplay = "X'00ff41'", "0x00ff41"
	}
	if _, err := runner.exec(ctx, created.ID, argv, execEnv); err != nil {
		t.Fatalf("create fixture: %v", err)
	}

	t.Run("confirmed_parameterless_write_commits", func(t *testing.T) {
		// Write=true is the agent-side contract after panel owner confirmation.
		got := run(t, "INSERT INTO query_fixture (id, label, payload) VALUES (1, 'hello', "+binaryLiteral+")", true)
		if got.AffectedRows != 1 || got.Truncated || len(got.Rows) != 0 {
			t.Fatalf("insert result: %+v", got)
		}
		got = run(t, "SELECT label FROM query_fixture WHERE id = 1", false)
		assertDockerQueryRows(t, got, []string{"label"}, [][]*string{{dockerQueryString("hello")}})
	})
	if t.Failed() {
		return
	}
	t.Run("select_binary_null_and_exact_integer", func(t *testing.T) {
		got := run(t, "SELECT label, payload, NULL AS missing, 9007199254740993 AS exact_integer FROM query_fixture WHERE id = 1", false)
		assertDockerQueryRows(t, got, []string{"label", "payload", "missing", "exact_integer"}, [][]*string{{dockerQueryString("hello"), dockerQueryString(binaryDisplay), nil, dockerQueryString("9007199254740993")}})
		if got.AffectedRows != 0 || got.Truncated {
			t.Fatalf("read metadata: %+v", got)
		}
	})
	t.Run("read_only_rejection", func(t *testing.T) {
		statement := "UPDATE query_fixture SET label = 'forbidden' WHERE id = 1"
		got, err := runner.Query(ctx, request(statement, false))
		if err != nil || got == nil || got.ErrorCode != "invalid" {
			t.Fatalf("validator accepted read-mode DML: %v %v", got, err)
		}
		// Bypass ValidateQuery to prove the actual database transaction rejects it.
		err = native(ctx, addr, credentials, request(statement, false), &QueryResult{})
		if kind == "postgres" {
			var dbErr *pgconn.PgError
			if !errors.As(err, &dbErr) || dbErr.Code != "25006" {
				t.Fatalf("expected PostgreSQL read_only_sql_transaction, got %v", err)
			}
		} else {
			var dbErr *mysql.MySQLError
			if !errors.As(err, &dbErr) || dbErr.Number != 1792 {
				t.Fatalf("expected MySQL ER_CANT_EXECUTE_IN_READ_ONLY_TRANSACTION, got %v", err)
			}
		}
		assertDockerQueryRows(t, run(t, "SELECT label FROM query_fixture WHERE id = 1", false), []string{"label"}, [][]*string{{dockerQueryString("hello")}})
	})
	t.Run("row_limit", func(t *testing.T) {
		values := make([]string, QueryMaxRows)
		for i := range values {
			values[i] = fmt.Sprintf("(%d, 'bounded')", i+2)
		}
		got := run(t, "INSERT INTO query_fixture (id, label) VALUES "+strings.Join(values, ","), true)
		if got.AffectedRows != QueryMaxRows {
			t.Fatalf("seed affected rows: %d", got.AffectedRows)
		}
		got = run(t, "SELECT id FROM query_fixture ORDER BY id", false)
		if len(got.Rows) != QueryMaxRows || !got.Truncated || got.AffectedRows != 0 {
			t.Fatalf("row bound: rows=%d truncated=%v affected=%d", len(got.Rows), got.Truncated, got.AffectedRows)
		}
		for i, row := range got.Rows {
			if len(row) != 1 || row[0] == nil || *row[0] != fmt.Sprint(i+1) {
				t.Fatalf("unexpected row %d: %v", i, row)
			}
		}
	})
	t.Run("byte_limit", func(t *testing.T) {
		// Grow fixture data in write mode; the read itself remains within the
		// validator's allowlist and exercises the driver's actual result path.
		run(t, fmt.Sprintf("UPDATE query_fixture SET label = REPEAT('x', %d) WHERE id = 1", maxOutput), true)
		got, err := runner.Query(ctx, request("SELECT label FROM query_fixture WHERE id = 1", false))
		if err != nil || got == nil || got.ErrorCode != "query_failed" || len(got.Json) != 0 {
			t.Fatalf("oversized result was not rejected: %v %v", got, err)
		}
		assertDockerQueryRows(t, run(t, "SELECT id FROM query_fixture WHERE id = 1", false), []string{"id"}, [][]*string{{dockerQueryString("1")}})
	})
}

func dockerQueryString(s string) *string { return &s }

func assertDockerQueryRows(t *testing.T, got QueryResult, columns []string, rows [][]*string) {
	t.Helper()
	if !reflect.DeepEqual(got.Columns, columns) || !reflect.DeepEqual(got.Rows, rows) {
		t.Fatalf("unexpected query result: columns=%v rows=%v; want columns=%v rows=%v", got.Columns, got.Rows, columns, rows)
	}
}
