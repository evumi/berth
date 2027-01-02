//go:build docker

package dbbrowse

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// selectFixture is one throwaway database container. Like the other tests here it needs an
// explicit, already-cached image, and removes only the container it created.
type selectFixture struct {
	t   *testing.T
	ctx context.Context
	id  string
	r   *Runner
	// viaExec browses with the client inside the container, the fallback for an unreachable port.
	viaExec *Runner
	kind    string
}

func newSelectFixture(t *testing.T, kind, imageEnv, portName, process string, env []string) *selectFixture {
	t.Helper()
	image := os.Getenv(imageEnv)
	if image == "" {
		t.Skipf("set %s to an already-cached %s image", imageEnv, kind)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	port := network.MustParsePort(portName)
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image: image, Env: env,
			Labels:       map[string]string{"berth.org": "o", "berth.service": "s", "berth.env": "e", "berth.instance": "i"},
			ExposedPorts: network.PortSet{port: {}},
		},
		HostConfig: &container.HostConfig{
			Resources:    container.Resources{Memory: 1 << 30},
			PortBindings: network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: ""}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := cli.ContainerRemove(ctx, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
			t.Error(err)
		}
	})
	if _, err := cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	f := &selectFixture{t: t, ctx: ctx, id: created.ID, kind: kind, r: &Runner{Docker: cli}, viaExec: &Runner{Docker: cli, api: cli}}
	t.Cleanup(f.r.Close)
	// The entrypoint sets users up in a temporary server first; the real one replaces process 1.
	for {
		if out, err := f.r.exec(ctx, f.id, []string{"cat", "/proc/1/comm"}, nil); err == nil && strings.TrimSpace(string(out)) == process {
			return f
		}
		if ctx.Err() != nil {
			t.Fatal("the database did not start")
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// setup runs argv in the container until the server answers.
func (f *selectFixture) setup(argv, env []string) {
	f.t.Helper()
	var err error
	for range 60 {
		if _, err = f.r.exec(f.ctx, f.id, argv, env); err == nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	f.t.Fatal(err)
}

// browse returns what both ways of browsing give, which must be the same.
func (f *selectFixture) browse(database, collection string, list bool) (Result, error) {
	f.t.Helper()
	var results [2]Result
	var errs [2]error
	for i, r := range []*Runner{f.r, f.viaExec} {
		res, err := r.Browse(f.ctx, &agentpb.DatabaseBrowse{ContainerId: f.id, InstanceId: "i", OrgId: "o", ServiceId: "s", EnvironmentId: "e",
			Kind: f.kind, Database: database, Collection: collection, ListDatabases: list})
		if errs[i] = err; err == nil {
			if err := json.Unmarshal(res.GetJson(), &results[i]); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	if (errs[0] == nil) != (errs[1] == nil) || fmt.Sprint(results[0]) != fmt.Sprint(results[1]) {
		f.t.Fatalf("%q/%q: native %+v (%v), exec %+v (%v)", database, collection, results[0], errs[0], results[1], errs[1])
	}
	return results[0], errs[0]
}

func (f *selectFixture) wantRows(database, collection string, list bool, want string) Result {
	f.t.Helper()
	got, err := f.browse(database, collection, list)
	if err != nil || fmt.Sprint(got.Rows) != want {
		f.t.Fatalf("%q/%q: %+v %v, want %s", database, collection, got, err, want)
	}
	return got
}

func TestDockerMySQLDatabaseSelection(t *testing.T) {
	f := newSelectFixture(t, "mysql", "BERTH_TEST_MYSQL_IMAGE", "3306/tcp", "mysqld", []string{
		"MYSQL_USER=app", "MYSQL_PASSWORD=query-fixture", "MYSQL_DATABASE=app", "MYSQL_ROOT_PASSWORD=query-root-fixture",
	})
	const odd = `it's "x"`
	f.setup([]string{"mysql", "--user=root", "--execute", "CREATE DATABASE IF NOT EXISTS reports; CREATE DATABASE IF NOT EXISTS `" + odd + "`; CREATE DATABASE IF NOT EXISTS secret;" +
		"GRANT ALL ON reports.* TO app; GRANT ALL ON `" + odd + "`.* TO app;" +
		"CREATE TABLE IF NOT EXISTS app.users (n INT); CREATE TABLE IF NOT EXISTS reports.daily (n INT); CREATE TABLE IF NOT EXISTS `" + odd + "`.odd (n INT); CREATE TABLE IF NOT EXISTS secret.hidden (n INT);" +
		"DELETE FROM reports.daily; INSERT INTO reports.daily VALUES (7)"}, []string{"MYSQL_PWD=query-root-fixture"})

	// Only what the application user was granted.
	if got := f.wantRows("", "", true, `[[app] [it's "x"] [reports]]`); got.Default != "app" || got.More {
		t.Fatalf("%+v", got)
	}
	f.wantRows("", "", false, "[[users]]")
	f.wantRows("reports", "", false, "[[daily]]")
	f.wantRows("reports", "daily", false, "[[7]]")
	f.wantRows(odd, "", false, "[[odd]]")
	for _, name := range []string{"secret", "missing"} {
		if got, err := f.browse(name, "", false); err == nil {
			t.Fatalf("browsed %s: %+v", name, got)
		}
	}

	query := func(database, sql string, write bool) *agentpb.DatabaseQueryResult {
		t.Helper()
		res, err := f.r.Query(f.ctx, &agentpb.DatabaseQuery{ContainerId: f.id, InstanceId: "i", OrgId: "o", ServiceId: "s", EnvironmentId: "e", Kind: "mysql", Database: database, Sql: sql, Write: write})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := query("reports", "INSERT INTO daily VALUES (8)", true); res.GetErrorCode() != "" {
		t.Fatalf("write: %s", res.GetErrorCode())
	}
	if res := query("reports", "SELECT n FROM daily ORDER BY n", false); !strings.Contains(string(res.GetJson()), `"rows":[["7"],["8"]]`) {
		t.Fatalf("read: %s %s", res.GetErrorCode(), res.GetJson())
	}
	if res := query("", "SELECT n FROM daily", false); res.GetErrorCode() != "query_error" {
		t.Fatalf("the default database has the other one's table: %s %s", res.GetErrorCode(), res.GetJson())
	}
	for _, name := range []string{"secret", "missing"} {
		// A refused connection cannot have committed, so a write must not look unconfirmed.
		if res := query(name, "INSERT INTO hidden VALUES (1)", true); res.GetErrorCode() != "permission_denied" {
			t.Fatalf("write to %s: %q", name, res.GetErrorCode())
		}
	}
}

func TestDockerMongoDatabaseSelection(t *testing.T) {
	f := newSelectFixture(t, "mongodb", "BERTH_TEST_MONGO_IMAGE", "27017/tcp", "mongod", []string{
		"MONGO_INITDB_ROOT_USERNAME=root", "MONGO_INITDB_ROOT_PASSWORD=query-fixture", "MONGO_INITDB_DATABASE=shop",
	})
	f.setup([]string{"mongosh", "--quiet", "--nodb", "--eval", `const c=new Mongo("mongodb://127.0.0.1:27017");c.getDB("admin").auth(process.env.MONGO_INITDB_ROOT_USERNAME,process.env.MONGO_INITDB_ROOT_PASSWORD);` +
		`for(const [d,n] of [["shop","orders"],["reports-2027","daily"]]){const x=c.getDB(d).getCollection(n);x.deleteMany({});x.insertOne({_id:d});}`}, nil)

	if got := f.wantRows("", "", true, "[[reports-2027] [shop]]"); got.Default != "shop" || got.More {
		t.Fatalf("%+v", got)
	}
	f.wantRows("", "", false, "[[orders]]")
	f.wantRows("reports-2027", "", false, "[[daily]]")
	f.wantRows("reports-2027", "daily", false, `[[{"_id":"reports-2027"}]]`)
	f.wantRows("missing", "", false, "[]")
	for _, name := range []string{"admin", "Config", "local", "bad name"} {
		if got, err := f.browse(name, "system.users", false); err == nil && len(got.Rows) > 0 {
			t.Fatalf("browsed %s: %+v", name, got)
		}
	}
}
