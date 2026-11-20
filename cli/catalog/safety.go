package catalog

import "fmt"

// secretAnswers are commands whose whole answer is a credential. They stay with the CLI,
// where the value goes to a terminal instead of a model (CLAUDE.md hard rule 3, issue #124).
var secretAnswers = map[string]bool{
	"variable reveal":     true,
	"org-variable reveal": true,
	"database reveal":     true,
	"storage presign":     true,
}

// oneTimeCredentials are the answer keys of commands that also hand out a credential shown
// once. Over MCP those values are replaced; the CLI prints them as before.
var oneTimeCredentials = map[string][]string{
	"api-token create":        {"secret"},
	"org invite":              {"url"},
	"org invite-renew":        {"url"},
	"preview share":           {"url"},
	"node join-token":         {"token", "command"},
	"platform reset-password": {"url"},
}

// destructivePosts are POST commands that remove, overwrite or invalidate state; every other
// POST only adds (creates, queues, checks, sends).
var destructivePosts = map[string]bool{
	"org invite-renew":             true, // invalidates the old link
	"org import":                   true, // --conflict overwrite replaces existing objects
	"org-variable set":             true, // create or replace
	"variable copy":                true, // overwrites keys in the target
	"config rollback":              true,
	"config rotate-token":          true,
	"deployment rollback":          true,
	"deployment cancel":            true,
	"deployment reject":            true, // cancels the held release
	"service scale-now":            true, // a lower count stops instances
	"service pause":                true, // takes the service offline
	"domain dns-auto":              true, // writes or deletes records in the organization's DNS zone
	"cron run-cancel":              true,
	"queue dlq-purge":              true,
	"alarm dead-purge":             true,
	"capability reset-preview":     true,
	"storage delete":               true,
	"database query":               true, // --mode write
	"d2 query":                     true,
	"node drain":                   true,
	"node offline":                 true,
	"platform reset-password":      true, // invalidates earlier links
	"platform panel-domain-switch": true,
	"update upgrade":               true,
	"update agents":                true,
}

// isDestructive: reads never are; PUT, PATCH and DELETE replace or remove what is there; a
// POST only when it is listed.
func isDestructive(s *spec) bool {
	switch s.method {
	case "GET":
		return false
	case "POST":
		return destructivePosts[s.name]
	}
	return true
}

func init() {
	for _, m := range []map[string]bool{secretAnswers, destructivePosts} {
		for name := range m {
			if _, ok := byName[name]; !ok {
				panic(fmt.Sprintf("catalog safety table names unknown command %q", name))
			}
		}
	}
	for name := range oneTimeCredentials {
		if _, ok := byName[name]; !ok {
			panic(fmt.Sprintf("catalog safety table names unknown command %q", name))
		}
	}
}
