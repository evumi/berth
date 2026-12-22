package dbcontrol

import (
	"strings"
	"testing"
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
