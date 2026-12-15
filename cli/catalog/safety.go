package catalog

import "fmt"

// secretAnswers are commands whose whole answer is a credential. They stay with the CLI,
// where the value goes to a terminal instead of a model (CLAUDE.md hard rule 3, issue #124).
var secretAnswers = map[string]bool{
	"variable reveal":         true,
	"org-variable reveal":     true,
	"database reveal":         true,
	"storage presign":         true,
	"service backup-download": true,
}

// secretInputs are commands that take an access token, or share a route with one that does
// (git rename is the same PATCH as git rotate, and a raw MCP call cannot tell them apart).
// MCP never runs them, so a token never sits in a model's context; the CLI reads it from a
// hidden prompt, stdin or the environment.
var secretInputs = map[string]bool{
	"git connect":               true,
	"git rotate":                true,
	"git rename":                true,
	"org backup-target-set":     true,
	"org backup-encryption-set": true,
	"cloud provider-create":     true,
	"cloud provider-update":     true,
}

// oneTimeCredentials are the answer keys of commands that also hand out a credential shown
// once. Over MCP those values are replaced; the CLI prints them as before.
var oneTimeCredentials = map[string][]string{
	"api-token create":           {"secret"},
	"org machine-token-create":   {"secret"},
	"service deploy-hook-create": {"token", "url"},
	"org invite":                 {"url"},
	"org invite-renew":           {"url"},
	"preview share":              {"url"},
	"node join-token":            {"token", "command"},
	"platform reset-password":    {"url"},
	"sandbox port-expose":        {"access_token"},
	"sandbox token-create":       {"token"},
	"otel sentry-dsn":            {"dsn"},
	"otel sentry-dsn-create":     {"dsn"},
}

// destructivePosts are POST commands that remove, overwrite or invalidate state; every other
// POST only adds (creates, queues, checks, sends).
var destructivePosts = map[string]bool{
	"org invite-renew":             true, // invalidates the old link
	"org import":                   true, // --conflict overwrite replaces existing objects
	"org-variable set":             true, // create or replace
	"variable copy":                true, // overwrites keys in the target
	"project dependency-add":       true, // --env-key overwrites an existing variable across environments
	"config rollback":              true,
	"config rotate-token":          true,
	"static publish-files":         true, // replaces the published site
	"deployment rollback":          true,
	"deployment cancel":            true,
	"deployment reject":            true, // cancels the held release
	"service scale-now":            true, // a lower count stops instances
	"service pause":                true, // takes the service offline
	"service sleep":                true, // scales production containers down to zero until next request
	"otel sentry-dsn-create":       true, // rotates any existing Sentry public key
	"domain dns-auto":              true, // writes or deletes records in the organization's DNS zone
	"cron run-cancel":              true,
	"queue dlq-purge":              true,
	"alarm dead-purge":             true,
	"capability reset-preview":     true,
	"storage delete":               true,
	"storage member-remove":        true, // drains the member, then deletes its service and volumes
	"storage member-replace":       true, // the old member's data is rebuilt from the other copies
	"storage migrate-cancel":       true, // deletes the members the migration created
	"storage archive-rollback":     true, // switches the live storage back; the cluster becomes the archive
	"storage bucket-cache-purge":   true, // every ingress node drops the bucket's cached objects
	"database query":               true, // --mode write
	"d2 query":                     true,
	"node drain":                   true,
	"node offline":                 true,
	"platform reset-password":      true, // invalidates earlier links
	"platform panel-domain-switch": true,
	"service node-migrate":         true, // stops the service while its volumes move
	"service migrate-backend":      true, // recreates instances; --confirm restarts a stateful one
	"service cache-purge":          true,
	"database import-start":        true, // writes the dump into the database
	"database import-cancel":       true,
	"node ingress-migrate":         true, // runs migrate-backend for every blocking service
	"node panel-move-switch":       true, // retires this panel
	"node panel-move-cancel":       true,
	"node panel-move-complete":     true, // forgets the finished move
	"platform storage-cleanup":     true,
	"update upgrade":               true,
	"update agents":                true,
	"service backup-restore":       true,
	"sandbox publish-static":       true, // may replace an existing artifact
	"sandbox exec":                 true, // executes arbitrary commands inside the sandbox
	"sandbox kill":                 true, // immediately terminates and destroys the sandbox container
	"sandbox stop":                 true, // stops the running sandbox container
	"sandbox pause":                true, // suspends the running sandbox container
	"sandbox revert":               true, // overwrites /home/user with a workspace snapshot
	"sandbox token-revoke":         true, // invalidates active sandbox data-plane tokens
	"sandbox proc-start":           true, // executes arbitrary background commands inside the sandbox
	"sandbox code-run":             true, // executes arbitrary code inside the sandbox interpreter
	"cloud machine-drain":          true, // cordons and migrates workloads off an elastic cloud VM
	"runner job-cancel":            true, // stops an active GitHub Actions runner job and releases its lease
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
	for _, m := range []map[string]bool{secretAnswers, secretInputs, destructivePosts} {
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
