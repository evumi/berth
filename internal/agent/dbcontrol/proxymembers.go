package dbcontrol

import (
	"errors"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
)

// planProxySQLMembers (proxy_members) reports in Position, comma-separated, which of the
// request's members ProxySQL has parked: OFFLINE_HARD, or absent, as reading the runtime's table
// forgets an idle OFFLINE_HARD server. A restart parks every member added after the container's
// creation (proxysql --initial with BERTH_MYSQL_MEMBERS), and the read_only monitor does not look
// at a parked server, so the panel resumes them (deploy/proxymembers.go). A paused member
// (OFFLINE_SOFT) is a switchover's, so it is reported apart, in Paused: only the panel knows
// whether one is going on. It changes nothing.
func planProxySQLMembers(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	if len(q.GetMembers()) == 0 {
		return nil, errors.New("proxy_members needs at least one member")
	}
	return &op{
		steps: []step{proxysqlAdmin(env, "SELECT DISTINCT hostname, status FROM runtime_mysql_servers WHERE hostgroup_id IN (10, 20) AND status <> 'OFFLINE_HARD';\n")},
		parse: func(out []byte) (*agentpb.DatabaseControlResult, error) {
			have, soft := map[string]bool{}, map[string]bool{}
			for l := range strings.Lines(string(out)) {
				if f := strings.Fields(l); len(f) == 2 {
					have[f[0]] = true
					soft[f[0]] = soft[f[0]] || f[1] == "OFFLINE_SOFT"
				}
			}
			var parked, paused []string
			for _, m := range q.GetMembers() {
				if !have[m] {
					parked = append(parked, m)
				} else if soft[m] {
					paused = append(paused, m)
				}
			}
			return &agentpb.DatabaseControlResult{Ready: len(parked) == 0, Position: strings.Join(parked, ","), Paused: paused}, nil
		},
	}, nil
}
