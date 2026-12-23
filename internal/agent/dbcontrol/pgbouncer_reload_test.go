package dbcontrol

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// The read file is written before PgBouncer reloads it. A reload that failed must not read as
// done on the next call just because the file already holds the entries.
func TestPostgresProxyReadRetriesAFailedReload(t *testing.T) {
	f := &fakeProxy{dbs: "app\n", failReload: 1}
	q := readQ("postgres", "db--m1")
	if _, err := proxyRead(context.Background(), q, proxyEnv, f.exec); err == nil {
		t.Fatal("a failed RELOAD was reported done")
	}
	if f.applied != "" {
		t.Fatalf("the applied marker was written for a reload that failed: %q", f.applied)
	}
	res, err := proxyRead(context.Background(), q, proxyEnv, f.exec)
	if err != nil || !res.GetReady() {
		t.Fatalf("%+v %v", res, err)
	}
	if f.ran("RELOAD") != 2 {
		t.Fatalf("the second call did not reload: RELOAD ran %d times", f.ran("RELOAD"))
	}
	if f.applied == "" {
		t.Fatal("a verified reload left no marker")
	}
	// Verified once: nothing more to do.
	before := f.ran("RELOAD")
	if _, err := proxyRead(context.Background(), q, proxyEnv, f.exec); err != nil || f.ran("RELOAD") != before {
		t.Fatalf("a verified list was reloaded again: %v", err)
	}
}

// A proxy with hundreds of databases lists more than the default 64 KiB of output.
func TestPgBouncerDatabaseListingsAllowLargeOutput(t *testing.T) {
	f := &fakeProxy{dbs: "app\n"}
	if _, err := proxyRead(context.Background(), readQ("postgres", "db--m1"), proxyEnv, f.exec); err != nil {
		t.Fatal(err)
	}
	for _, s := range f.steps {
		if strings.Contains(strings.Join(s.argv, " "), "SHOW DATABASES") && s.stdoutLimit < 8<<20 {
			t.Errorf("SHOW DATABASES after the reload is limited to %d bytes", s.stdoutLimit)
		}
	}

	var b strings.Builder
	b.WriteString("name,host,port,database,force_user,pool_size,min_pool_size,reserve_pool_size,server_lifetime,pool_mode,load_balance_hosts,max_connections,current_connections,max_client_connections,current_client_connections,paused,disabled\n")
	for i := range 700 {
		fmt.Fprintf(&b, "tenant_database_%04d_ro,db--m1,5432,tenant_database_%04d,,20,0,0,3600,transaction,,0,0,0,0,0,0\n", i, i)
	}
	if b.Len() <= maxOutput {
		t.Fatalf("the listing is only %d bytes", b.Len())
	}
	r := &Runner{api: &fakeEngine{out: b.String(), firstOnly: true}}
	res, err := r.resumePostgresSessions(context.Background(), "c1", proxyEnv)
	if err != nil || !res.GetReady() {
		t.Fatalf("resume with a large listing: %+v %v", res, err)
	}
}
