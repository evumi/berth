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
// (OFFLINE_SOFT) is a switchover's: it is reported only to a panel that asks for it (position
// "paused") and knows that none is going on. It changes nothing.
func planProxySQLMembers(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	if len(q.GetMembers()) == 0 {
		return nil, errors.New("proxy_members needs at least one member")
	}
	off := "'OFFLINE_HARD'"
	if q.GetPosition() == "paused" {
		off += ", 'OFFLINE_SOFT'"
	}
	return &op{
		steps: []step{proxysqlAdmin(env, "SELECT DISTINCT hostname FROM runtime_mysql_servers WHERE hostgroup_id IN (10, 20) AND status NOT IN ("+off+");\n")},
		parse: func(out []byte) (*agentpb.DatabaseControlResult, error) {
			have := map[string]bool{}
			for h := range strings.FieldsSeq(string(out)) {
				have[h] = true
			}
			var parked []string
			for _, m := range q.GetMembers() {
				if !have[m] {
					parked = append(parked, m)
				}
			}
			return &agentpb.DatabaseControlResult{Ready: len(parked) == 0, Position: strings.Join(parked, ",")}, nil
		},
	}, nil
}
