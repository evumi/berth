package dbcontrol

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// POSTGRES_USER may hold "-" and "." (the panel accepts them), and a database "my-app" has a read
// URL; neither may be refused by the agent. Anything that could end a value or a line stays out.
func TestFollowAcceptsWhatThePanelAcceptsAsAUser(t *testing.T) {
	for _, tc := range []struct {
		user string
		ok   bool
	}{
		{"app", true}, {"my-app", true}, {"my.app-user_1", true},
		{"", false}, {"a b", false}, {"a'b", false}, {`a\b`, false}, {"a=b", false}, {"a;b", false}, {"a\nb", false}, {"a\"b", false},
		{strings.Repeat("a", 256), false},
	} {
		e := map[string]string{"POSTGRES_USER": tc.user, "POSTGRES_PASSWORD": secret, "POSTGRES_DB": "app", "BERTH_MEMBER": "1"}
		p, err := plan(&agentpb.DatabaseControl{Kind: "postgres", Op: "follow", Target: "db--m0"}, e)
		if (err == nil) != tc.ok {
			t.Errorf("user %q: err = %v, want ok %v", tc.user, err, tc.ok)
			continue
		}
		if err == nil {
			// The conninfo travels as a psql variable, never inside the SQL text.
			if !slices.Contains(p.steps[0].argv, "conninfo=host=db--m0 port=5432 user="+tc.user+" application_name=m1") || strings.Contains(p.steps[0].stdin, tc.user) {
				t.Errorf("user %q: %q / %q", tc.user, p.steps[0].argv, p.steps[0].stdin)
			}
		}
	}
}

func TestConnValueQuotesWhatIsNotAPlainWord(t *testing.T) {
	for in, want := range map[string]string{"my-app": "my-app", "a.b_c": "a.b_c", "a b": `'a b'`, `a'b`: `'a\'b'`, `a\b`: `'a\\b'`, "": "''"} {
		if got := connValue(in); got != want {
			t.Errorf("connValue(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestReadEntriesForNamesWithDashesAndDots(t *testing.T) {
	got := pgReadEntries([]string{"my-app", "shop.v2", "app", "bad name", "bad'q", "a=b", "a;b", "x\ny"}, []string{"db--m1"})
	want := "app_ro = host=db--m1 port=5432 dbname=app\n" +
		"my-app_ro = host=db--m1 port=5432 dbname=my-app\n" +
		"shop.v2_ro = host=db--m1 port=5432 dbname=shop.v2\n"
	if got != want {
		t.Fatalf("entries:\n%s\nwant:\n%s", got, want)
	}
	// The list the panel passes in Position and the one read on a member keep such names too.
	q := readQ("postgres", "db--m1")
	q.Position = "my-app\nshop.v2"
	if err := validate(q); err != nil {
		t.Fatalf("a database list with dashes and dots: %v", err)
	}
	for _, bad := range []string{"a b", "a=b", "a;b", "a'b", "a,b", "a#b"} {
		q.Position = "app\n" + bad
		if validate(q) == nil {
			t.Errorf("database name %q validated", bad)
		}
	}
	r, err := parsePgDatabases([]byte("app\nmy-app\nshop.v2\nbad name\n"))
	if err != nil || r.GetPosition() != "app\nmy-app\nshop.v2" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestMySQLReadUserForNamesWithDashesAndDots(t *testing.T) {
	e := map[string]string{"MYSQL_USER": "my-user", "MYSQL_PASSWORD": secret, "MYSQL_DATABASE": "my.db-1", "MYSQL_ROOT_PASSWORD": secret + "root"}
	f := &fakeProxy{user: "0"}
	if _, err := proxyRead(context.Background(), readQ("mysql", "db--m1"), e, f.exec); err != nil {
		t.Fatal(err)
	}
	if f.ran("GRANT SELECT ON `my.db-1`.* TO 'my-user_ro'@'%'") != 1 {
		t.Fatalf("grant not written for the dashed names: %+v", f.steps)
	}
	if got := sqlIdent("a`b"); got != "`a``b`" {
		t.Fatalf("sqlIdent = %s", got)
	}
	for _, bad := range []string{"a`b", "a b", "a'b", "a;b", ""} {
		e["MYSQL_DATABASE"] = bad
		if bad == "" {
			continue // an empty name means the default "app"
		}
		if _, err := proxyRead(context.Background(), readQ("mysql", "db--m1"), e, f.exec); err == nil {
			t.Errorf("MySQL database %q reached SQL", bad)
		}
	}
}
