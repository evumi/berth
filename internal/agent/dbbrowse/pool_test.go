package dbbrowse

import (
	"context"
	"database/sql"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/evumi/berth/internal/agentpb"
)

func TestConcurrentMySQLReadsShareOnePool(t *testing.T) {
	r := &Runner{}
	t.Cleanup(r.Close)
	for k := range 200 {
		env := map[string]string{"MYSQL_USER": "u", "MYSQL_DATABASE": "d", "MYSQL_PASSWORD": strconv.Itoa(k)}
		var got [4]*sql.DB
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for i := range got {
			wg.Go(func() {
				<-gate
				got[i], _, _ = r.getMySQLReadPool("127.0.0.1:1", env)
			})
		}
		close(gate)
		wg.Wait()
		for _, db := range got {
			if db == nil || db != got[0] {
				t.Fatalf("key %d: concurrent first reads got different pools; the replaced one is never closed", k)
			}
		}
	}
}

func managedPeer(t *testing.T) (string, <-chan []string) {
	return postgresQueryPeer(t, func(peer *pgproto3.Backend, _ int, sql string) bool {
		status := byte('T')
		if sql == "ROLLBACK" {
			status = 'I'
		}
		postgresCommand(peer, "OK", status)
		return peer.Flush() == nil
	})
}

var managedEnv = map[string]string{"POSTGRES_USER": "managed-user", "POSTGRES_DB": "managed-db", "POSTGRES_PASSWORD": "x"}

func waitSessionEnd(t *testing.T, ended <-chan []string, what string) {
	t.Helper()
	select {
	case <-ended:
	case <-time.After(3 * time.Second): // the peer itself gives up after 5 s
		t.Fatalf("the PostgreSQL session stayed open %s", what)
	}
}

func TestIdlePoolsAreClosedWithoutAnotherRead(t *testing.T) {
	addr, ended := managedPeer(t)
	r := &Runner{idleTTL: 100 * time.Millisecond}
	t.Cleanup(r.Close)
	if _, err := r.browsePostgresNative(context.Background(), &agentpb.DatabaseBrowse{Kind: "postgres"}, addr, managedEnv); err != nil {
		t.Fatal(err)
	}
	db, _, err := r.getMySQLReadPool("127.0.0.1:1", map[string]string{"MYSQL_USER": "u"})
	if err != nil {
		t.Fatal(err)
	}
	waitSessionEnd(t, ended, "after its idle time")
	deadline := time.Now().Add(3 * time.Second)
	for {
		r.poolMu.Lock()
		left, timer := len(r.pgPool)+len(r.mysqlPool), r.sweeper
		r.poolMu.Unlock()
		if left == 0 && timer == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d pools left, sweeper running: %v", left, timer != nil)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := db.Ping(); err == nil || err.Error() != "sql: database is closed" {
		t.Fatalf("the idle MySQL pool is not closed: %v", err)
	}
}

func TestClosedRunnerPoolsNothing(t *testing.T) {
	addr, ended := managedPeer(t)
	r := &Runner{}
	r.Close()
	if _, err := r.browsePostgresNative(context.Background(), &agentpb.DatabaseBrowse{Kind: "postgres"}, addr, managedEnv); err != nil {
		t.Fatal(err)
	}
	waitSessionEnd(t, ended, "although the runner is closed")
	if _, _, err := r.getMySQLReadPool("127.0.0.1:1", map[string]string{"MYSQL_USER": "u"}); err == nil {
		t.Fatal("a closed runner made a MySQL pool")
	}
}
