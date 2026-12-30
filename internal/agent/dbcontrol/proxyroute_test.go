package dbcontrol

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// routeProxy is a PgBouncer container: its files, what the process has loaded, and the members
// its connections reach.
type routeProxy struct {
	file, applied string            // berth-primary.ini and its marker
	loaded        string            // the member the running process sends "*" to
	pools         map[string]string // auto database -> host, listed once a client used it
	role          map[string]string // member -> "f" (writable) or "t"; missing: unreachable
	pid1          string
	failReload    int
	stuckReload   bool // RELOAD succeeds and changes nothing
	failWrite     int
	missing       string // a database the server does not have
	full          string // a database whose pool is full: its clients wait
	log           []string
}

func (p *routeProxy) exec(_ context.Context, s step) ([]byte, error) {
	a := strings.Join(s.argv, " ")
	host := func(ini string) string {
		_, h, _ := strings.Cut(ini, "host=")
		h, _, _ = strings.Cut(h, " ")
		return h
	}
	switch {
	case a == "cat "+pgbouncerPrimaryFile:
		return []byte(p.file), nil
	case a == "cat "+pgbouncerPrimaryAppliedFile:
		return []byte(p.applied), nil
	case a == "cat /proc/1/comm":
		return []byte(p.pid1 + "\n"), nil
	case a == "rm -f "+pgbouncerPrimaryAppliedFile:
		p.applied = ""
	case strings.HasPrefix(a, "dd of="+pgbouncerPrimaryAppliedFile):
		p.applied = s.stdin
	case strings.HasPrefix(a, "dd of="+pgbouncerPrimaryFile):
		p.log = append(p.log, "write")
		if p.failWrite > 0 {
			p.failWrite--
			p.file = "* = ho" // interrupted half way
			return nil, errors.New("timed out")
		}
		p.file = s.stdin
	case strings.HasSuffix(a, "-c RELOAD"):
		p.log = append(p.log, "RELOAD")
		if p.failReload > 0 {
			p.failReload--
			return nil, errors.New("client exited with status 2")
		}
		if !p.stuckReload {
			p.loaded = host(p.file)
			for db := range p.pools {
				p.pools[db] = p.loaded
			}
		}
	case strings.Contains(a, "SHOW DATABASES"):
		p.log = append(p.log, "show")
		var b strings.Builder
		b.WriteString("name,host,port,database\napp_ro,db--m1,5432,app\npgbouncer,,6432,pgbouncer\n")
		for db, h := range p.pools {
			fmt.Fprintf(&b, "%s,%s,5432,%s\n", db, h, db)
		}
		return []byte(b.String()), nil
	case strings.Contains(a, "pg_is_in_recovery"):
		db := s.argv[slices.Index(s.argv, "-d")+1]
		p.log = append(p.log, "probe "+db)
		if p.pools == nil {
			p.pools = map[string]string{}
		}
		if p.pools[db] == "" {
			p.pools[db] = p.loaded
		}
		if db == p.missing {
			if !s.tolerate(`FATAL:  database "` + db + `" does not exist`) {
				return nil, errors.New("client exited with status 2")
			}
			return nil, nil
		}
		if db == p.full {
			return nil, errors.New("timed out")
		}
		role := p.role[p.pools[db]]
		if role == "" {
			return nil, errors.New("client exited with status 2")
		}
		return []byte(role + "\n"), nil
	default:
		return nil, fmt.Errorf("unexpected step %q", a)
	}
	return nil, nil
}

func (p *routeProxy) ran(s string) (n int) {
	for _, l := range p.log {
		if strings.HasPrefix(l, s) {
			n++
		}
	}
	return n
}

func routeQ(target string) *agentpb.DatabaseControl {
	return &agentpb.DatabaseControl{Kind: "postgres", Op: "proxy_route", Target: target, Members: []string{"db--m1", "db--m2"}}
}

func ini(host string) string { return "* = host=" + host + " port=5432\n" }

var routeEnv = map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": "secret-pw", "POSTGRES_DB": "app"}

// The file system of a gVisor container is rebuilt at a restart: the start script wrote the
// member of the container's creation again, which is gone.
func TestProxyRouteRepairsARebuiltFile(t *testing.T) {
	p := &routeProxy{file: ini("db--m0"), loaded: "db--m0", pid1: "sh", pools: map[string]string{"app": "db--m0"}, role: map[string]string{"db--m1": "f"}}
	res, err := proxyRoute(context.Background(), routeQ("db--m1"), routeEnv, p.exec)
	if err != nil || !res.GetReady() || res.GetPosition() != "changed" {
		t.Fatalf("%+v %v", res, err)
	}
	if p.file != ini("db--m1") || p.loaded != "db--m1" || p.ran("probe postgres") == 0 || p.ran("probe app") == 0 {
		t.Fatalf("file %q loaded %q ran %q", p.file, p.loaded, p.log)
	}
	// Nothing changed since: verified again, and nothing written or reloaded.
	p.log = nil
	res, err = proxyRoute(context.Background(), routeQ("db--m1"), routeEnv, p.exec)
	if err != nil || !res.GetReady() || res.GetPosition() != "" || p.ran("write")+p.ran("RELOAD") != 0 {
		t.Fatalf("%+v %v ran %q", res, err, p.log)
	}
}

// The file alone proves nothing: the process may run with what it loaded before.
func TestProxyRouteChecksWhatTheProcessLoaded(t *testing.T) {
	for name, pools := range map[string]map[string]string{"listed": {"app": "db--m0"}, "no pool yet": nil} {
		t.Run(name, func(t *testing.T) {
			p := &routeProxy{file: ini("db--m1"), loaded: "db--m0", pid1: "sh", pools: pools, role: map[string]string{"db--m1": "f", "db--m0": "t"}}
			res, err := proxyRoute(context.Background(), routeQ("db--m1"), routeEnv, p.exec)
			if err != nil || !res.GetReady() || p.loaded != "db--m1" || p.ran("RELOAD") != 1 {
				t.Fatalf("%+v %v loaded %q ran %q", res, err, p.loaded, p.log)
			}
		})
	}
}

// Every stage may fail, and the next call finishes the work.
func TestProxyRouteIsRetryable(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*routeProxy)
		fix  func(*routeProxy)
	}{
		{"write", func(p *routeProxy) { p.failWrite = 1 }, nil},
		{"reload", func(p *routeProxy) { p.failReload = 1 }, nil},
		{"reload without effect", func(p *routeProxy) { p.stuckReload = true }, func(p *routeProxy) { p.stuckReload = false }},
		{"primary not up yet", func(p *routeProxy) { p.role = nil }, func(p *routeProxy) { p.role = map[string]string{"db--m1": "f"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &routeProxy{file: ini("db--m0"), loaded: "db--m0", pid1: "sh", pools: map[string]string{"app": "db--m0"}, role: map[string]string{"db--m1": "f"}}
			tc.set(p)
			_, err := proxyRoute(context.Background(), routeQ("db--m1"), routeEnv, p.exec)
			if err == nil {
				t.Fatal("reported done")
			}
			if strings.Contains(err.Error(), "secret-pw") {
				t.Fatalf("password in %v", err)
			}
			if tc.fix != nil {
				tc.fix(p)
			}
			res, err := proxyRoute(context.Background(), routeQ("db--m1"), routeEnv, p.exec)
			if err != nil || !res.GetReady() || p.loaded != "db--m1" {
				t.Fatalf("second call: %+v %v ran %q", res, err, p.log)
			}
		})
	}
}

// A right route whose member does not answer, or is no primary, is an error and no reload storm.
func TestProxyRouteReportsAnUnusableRoute(t *testing.T) {
	for name, role := range map[string]map[string]string{"unreachable": nil, "a replica": {"db--m1": "t"}} {
		t.Run(name, func(t *testing.T) {
			p := &routeProxy{file: ini("db--m1"), loaded: "db--m1", pid1: "sh", pools: map[string]string{"postgres": "db--m1"}, role: role}
			if _, err := proxyRoute(context.Background(), routeQ("db--m1"), routeEnv, p.exec); err == nil {
				t.Fatal("reported usable")
			}
			if p.ran("write")+p.ran("RELOAD") != 0 {
				t.Fatalf("ran %q", p.log)
			}
		})
	}
}

// PgBouncer as PID 1 (older scripts) keeps every client exec as a zombie: once verified, only
// its files are read. A rebuilt file system has no marker, so it is checked in full again.
func TestProxyRouteSparesAProxyThatDoesNotReap(t *testing.T) {
	p := &routeProxy{file: ini("db--m1"), loaded: "db--m1", pid1: "pgbouncer", role: map[string]string{"db--m1": "f"}}
	for range 3 {
		if _, err := proxyRoute(context.Background(), routeQ("db--m1"), routeEnv, p.exec); err != nil {
			t.Fatal(err)
		}
	}
	if p.ran("probe postgres") != 1 {
		t.Fatalf("ran %q", p.log)
	}
	p.applied, p.file, p.loaded, p.pools = "", ini("db--m0"), "db--m0", nil
	if _, err := proxyRoute(context.Background(), routeQ("db--m1"), routeEnv, p.exec); err != nil || p.loaded != "db--m1" {
		t.Fatalf("%v loaded %q", err, p.loaded)
	}
}

// The panel's frequent check reads two files, until one of them is gone.
func TestProxyRouteQuickRunsNoClient(t *testing.T) {
	p := &routeProxy{file: ini("db--m1"), loaded: "db--m1", pid1: "sh", role: map[string]string{"db--m1": "f"}}
	q := routeQ("db--m1")
	q.Position = proxyRouteQuick
	if err := validate(q); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := proxyRoute(context.Background(), q, routeEnv, p.exec); err != nil {
			t.Fatal(err)
		}
	}
	if p.ran("probe postgres") != 1 || p.ran("RELOAD") != 0 {
		t.Fatalf("ran %q", p.log)
	}
	p.applied, p.file, p.loaded, p.pools = "", ini("db--m0"), "db--m0", nil
	res, err := proxyRoute(context.Background(), q, routeEnv, p.exec)
	if err != nil || res.GetPosition() != "changed" || p.loaded != "db--m1" {
		t.Fatalf("%+v %v loaded %q", res, err, p.loaded)
	}
}

// One database that proves the route is enough: the other may be dropped, or its pool full.
func TestProxyRouteNeedsOneWritableDatabase(t *testing.T) {
	for _, tc := range []struct {
		name          string
		missing, full string
		db            string
		ok            bool
	}{
		{"application database dropped", "app", "", "app", true},
		{"postgres dropped", "postgres", "", "app", true},
		{"application pool full", "", "app", "app", true},
		{"nothing answers", "", "postgres", "app", false},
		{"only postgres, dropped", "postgres", "", "postgres", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &routeProxy{file: ini("db--m1"), loaded: "db--m1", pid1: "sh", missing: tc.missing, full: tc.full, role: map[string]string{"db--m1": "f"}}
			env := map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": "secret-pw", "POSTGRES_DB": tc.db}
			if _, err := proxyRoute(context.Background(), routeQ("db--m1"), env, p.exec); (err == nil) != tc.ok {
				t.Fatalf("err %v, want ok %v", err, tc.ok)
			}
			if p.ran("RELOAD") != 0 {
				t.Fatalf("ran %q", p.log)
			}
		})
	}
	// A full pool on a wrong route is still a wrong route.
	p := &routeProxy{file: ini("db--m1"), loaded: "db--m0", pid1: "sh", full: "app", pools: map[string]string{"app": "db--m0"}, role: map[string]string{"db--m1": "f"}}
	if res, err := proxyRoute(context.Background(), routeQ("db--m1"), routeEnv, p.exec); err != nil || res.GetPosition() != "changed" {
		t.Fatalf("%+v %v", res, err)
	}
	// A database named like a read entry is not asked: berth-read.ini may own the name.
	p = &routeProxy{file: ini("db--m1"), loaded: "db--m1", pid1: "sh", role: map[string]string{"db--m1": "f"}}
	env := map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": "secret-pw", "POSTGRES_DB": "app_ro"}
	if _, err := proxyRoute(context.Background(), routeQ("db--m1"), env, p.exec); err != nil || p.ran("probe app_ro") != 0 {
		t.Fatalf("%v ran %q", err, p.log)
	}
}

func TestProxyRouteRefusesATargetOutsideTheCluster(t *testing.T) {
	p := &routeProxy{}
	for _, target := range []string{"", "other--m1"} {
		if _, err := proxyRoute(context.Background(), routeQ(target), routeEnv, p.exec); err == nil {
			t.Fatalf("accepted %q", target)
		}
	}
	q := routeQ("db--m1")
	q.Kind = "mysql"
	if _, err := proxyRoute(context.Background(), q, routeEnv, p.exec); err == nil || readOnlyOp("proxy_route") {
		t.Fatal("mysql accepted, or the op takes no lock")
	}
}
