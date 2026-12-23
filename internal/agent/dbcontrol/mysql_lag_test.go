package dbcontrol

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// The lag is the age of the last applied transaction only while the applier is behind what the
// replica received: an idle primary made every replica "lag" once 30 s passed without a write, and
// reads then fell back to the primary. (There is no MySQL server in the unit tests; the
// statement is checked for the columns and the order that make the difference.)
func TestMySQLStatusLagIsZeroWhenTheApplierCaughtUp(t *testing.T) {
	q := strings.Join(strings.Fields(mysqlStatusSQL), " ")
	caughtUp := "IF(GTID_SUBSET(IFNULL((SELECT RECEIVED_TRANSACTION_SET FROM performance_schema.replication_connection_status LIMIT 1), ''), @@global.gtid_executed), 0, "
	age := "TIMESTAMPDIFF(SECOND, LAST_APPLIED_TRANSACTION_ORIGINAL_COMMIT_TIMESTAMP, NOW())"
	i, j := strings.Index(q, caughtUp), strings.Index(q, age)
	if i < 0 || j < 0 || i > j {
		t.Fatalf("the age of the last transaction is not guarded by the received-and-executed check:\n%s", q)
	}
	if got := strings.Count(q, "("); got != strings.Count(q, ")") {
		t.Fatalf("unbalanced parentheses in the status statement: %s", q)
	}
	res, err := parseMySQLStatus([]byte("1\tON\tON\t0\tuuid:1-5\n"))
	if err != nil || res.GetLag() != 0 || !res.GetReady() {
		t.Fatalf("%+v %v", res, err)
	}
}

// When GTID_SUBSET = 0 (the replica has received transactions not yet in gtid_executed) and
// LAST_APPLIED_TRANSACTION is empty (fresh restart or first large transaction), the SQL fallback
// must not be 0 and parseMySQLStatus must never report Ready=true or Lag=0.
func TestMySQLStatusBehindWithNoAppliedTransactionIsNotReady(t *testing.T) {
	q := strings.Join(strings.Fields(mysqlStatusSQL), " ")
	if !strings.Contains(q, "ORDER BY LAST_APPLIED_TRANSACTION_END_APPLY_TIMESTAMP DESC LIMIT 1), -1))") {
		t.Fatalf("mysqlStatusSQL must fall back to -1 (not 0) when GTID_SUBSET=0 and no transaction is applied yet:\n%s", q)
	}
	for _, tc := range []struct {
		name  string
		out   string
		ready bool
		lag   int64
	}{
		{"behind with empty LAST_APPLIED_TRANSACTION (-1)", "1\tON\tON\t-1\tuuid:1-5\n", false, -1},
		{"behind with NULL lag", "1\tON\tON\tNULL\tuuid:1-5\n", false, -1},
		{"behind with positive measured lag", "1\tON\tON\t12\tuuid:1-5\n", true, 12},
		{"caught up with 0 lag", "1\tON\tON\t0\tuuid:1-5\n", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := parseMySQLStatus([]byte(tc.out))
			if err != nil {
				t.Fatalf("parseMySQLStatus(%q): %v", tc.out, err)
			}
			if res.GetRole() != "replica" || res.GetReady() != tc.ready || res.GetLag() != tc.lag {
				t.Fatalf("got %+v, want role=replica ready=%v lag=%d", res, tc.ready, tc.lag)
			}
		})
	}
}

// The panel sends unfence after a fence that failed, before the proxies resume on the member: it
// must undo the fence's read-only flags (MySQL had no such operation, so the proxies resumed on a
// primary that refused writes).
func TestMySQLUnfenceUndoesTheFence(t *testing.T) {
	fence, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: "fence"}, env)
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: "unfence"}, env)
	if err != nil {
		t.Fatalf("mysql has no unfence: %v", err)
	}
	if len(p.steps) != 1 {
		t.Fatalf("steps %+v", p.steps)
	}
	sql := p.steps[0].stdin
	for _, flag := range []string{"super_read_only", "read_only"} {
		if !strings.Contains(fence.steps[1].stdin, "SET PERSIST "+flag+" = ON;") || !strings.Contains(sql, "SET PERSIST "+flag+" = OFF;") {
			t.Errorf("%s: the fence sets it ON (%q) but unfence does not clear it (%q)", flag, fence.steps[1].stdin, sql)
		}
	}
	if strings.Index(sql, "super_read_only") > strings.Index(sql, "SET PERSIST read_only") {
		t.Errorf("super_read_only must go first: %q", sql)
	}
	if strings.Contains(strings.Join(p.steps[0].argv, " "), secret) || p.steps[0].env[0] != "MYSQL_PWD="+secret {
		t.Errorf("the root password must travel in the environment: %+v", p.steps[0])
	}
}
