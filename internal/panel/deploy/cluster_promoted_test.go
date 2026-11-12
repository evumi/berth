package deploy

import (
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/secrets"
)

// The promoted member is recreated as the primary; a failed start is retried once, and when
// that fails too the deployment says the recorded primary must be started by deploying again.
func TestPromotedMemberRestartRetries(t *testing.T) {
	for _, fails := range []int{1, 2} {
		t.Run(map[int]string{1: "once", 2: "twice"}[fails], func(t *testing.T) {
			e := newTestEnv(t, 3)
			pgCluster(e, "svc_pg", 3)
			e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
			e.agents.reset()
			var mu sync.Mutex
			failed := 0
			e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				r := m.GetRun()
				if r == nil || r.GetEnv()[databases.EnvRole] != "primary" || r.GetEnv()[databases.EnvMember] != "1" {
					return nil, nil, false
				}
				mu.Lock()
				defer mu.Unlock()
				if failed < fails {
					failed++
					return &agentpb.CommandResult{Error: "image pull failed"}, nil, true
				}
				return nil, nil, false
			})
			d := e.queue("svc_pg", nil)
			if fails == 1 {
				e.wait(d.ID, core.DeployLive)
				if !strings.Contains(e.events(d.ID), "trying once more") || e.primaryOf("svc_pg") != 1 {
					t.Fatalf("events:\n%s", e.events(d.ID))
				}
				return
			}
			e.wait(d.ID, core.DeployFailed)
			if !strings.Contains(e.events(d.ID), "Database member 1 is the recorded primary but is not running; deploy again to start it.") || e.primaryOf("svc_pg") != 1 {
				t.Fatalf("events:\n%s", e.events(d.ID))
			}
		})
	}
}

// A PGDATA variable of a database from before the catalog is kept when it is under the data
// mount (its data is there) and replaced when it is outside; a catalog database always gets its
// own directory.
func TestPostgresMemberPGDATA(t *testing.T) {
	for _, tt := range []struct {
		name, dataDir, user, want string
		ignored                   bool
	}{
		{"legacy recipe under the mount", "", "/var/lib/postgresql/data/pgdata", "/var/lib/postgresql/data/pgdata", false},
		{"legacy without a variable", "", "", "/var/lib/postgresql/data", false},
		{"legacy outside the mount", "", "/pgdata", "/var/lib/postgresql/data", true},
		{"catalog database ignores the variable", "/var/lib/postgresql/data", "/var/lib/postgresql/data/pgdata", "/var/lib/postgresql/data", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newSQLiteEnv(t)
			pgCluster(e, "svc_pg", 1)
			svc, err := e.st.Org(e.org).Service(t.Context(), "svc_pg")
			if err != nil {
				t.Fatal(err)
			}
			svc.Source.DatabaseDataDir = tt.dataDir
			if err := e.st.Org(e.org).UpdateService(t.Context(), svc); err != nil {
				t.Fatal(err)
			}
			if tt.user != "" {
				v := &core.Variable{ID: "var_pgdata", OrgID: e.org, ProjectID: e.proj, EnvironmentID: e.env, ServiceID: "svc_pg", Key: databases.EnvPGDATA}
				if err := e.secrets.(*secrets.Box).EncryptVariable(t.Context(), v, []byte(tt.user)); err != nil {
					t.Fatal(err)
				}
				if err := e.st.Org(e.org).SetVariable(t.Context(), v); err != nil {
					t.Fatal(err)
				}
			}
			d := e.queue("svc_pg", nil)
			e.wait(d.ID, core.DeployLive)
			for _, c := range e.agents.cmds("run") {
				r := c.msg.GetRun()
				if r.GetImage() == databases.PgBouncerImage {
					continue
				}
				if got := r.GetEnv()[databases.EnvPGDATA]; got != tt.want {
					t.Fatalf("PGDATA %q, want %q", got, tt.want)
				}
			}
			if got := strings.Contains(e.events(d.ID), "The PGDATA variable is ignored"); got != tt.ignored {
				t.Fatalf("ignored event %v:\n%s", got, e.events(d.ID))
			}
		})
	}
}
