package catalog

import "errors"

// nounUse is the one-line description of each command group in `berth help`.
var nounUse = map[string]string{
	"whoami":       "Show your account and authorized organizations",
	"org":          "Organization, quota, members, invitations, audit log, notifications",
	"project":      "Projects, previews settings, templates and compose imports",
	"environment":  "Environments of a project",
	"preview":      "Preview environments: approve forks, resume, share links",
	"service":      "Services: configuration, scaling, instances, terminal, metrics, domains, links, backups",
	"deployment":   "Deployments: queue, list, inspect, roll back, cancel, logs",
	"logs":         "Stream a service's container logs",
	"variable":     "Environment variables (values are hidden unless revealed)",
	"org-variable": "Organization variables inherited by services (values are hidden unless revealed)",
	"config":       "Project configuration documents and their versions",
	"domain":       "Custom domains of a service",
	"database":     "Database services: connection, external access, workbench, members",
	"cron":         "Scheduled jobs and their runs",
	"kv":           "Key-value browser of an environment",
	"queue":        "Queues, messages, deliveries and dead letters",
	"alarm":        "Alarms of an environment",
	"capability":   "Project capabilities (cron, kv, queues, alarms, storage, d2)",
	"storage":      "Object storage: buckets, objects, bindings, replicas, domains",
	"d2":           "Project libSQL database",
	"worker":       "Project Workers: source, versions, deploy, invoke",
	"api-token":    "Project API tokens for the Cloudflare-compatible queue API",
	"github":       "GitHub App connections of an organization",
	"registry":     "Image registry pull credentials",
	"https":        "Organization HTTPS certificates and DNS providers (project-scoped commands are deprecated)",
	"node":         "Nodes (platform admin): list, scheduling, drain, offline, panel endpoints",
	"platform":     "Platform settings (admin): accounts, mail, GitHub App, HTTPS, node cleanup, panel domain",
	"update":       "Panel and agent self-update (platform admin)",
	"template":     "Service templates",
	"api":          "Call any /api/v1 route",
}

func q(flag, name, usage string) qparam { return qparam{flag, name, usage} }

func str(flag, key, usage string) field { return field{flag: flag, key: key, usage: usage} }
func req(flag, key, usage string) field {
	return field{flag: flag, key: key, usage: usage, required: true}
}
func num(flag, key, usage string) field {
	return field{flag: flag, key: key, usage: usage, kind: KindInt}
}
func boolean(flag, key, usage string) field {
	return field{flag: flag, key: key, usage: usage, kind: KindBool}
}
func raw(flag, key, usage string) field {
	return field{flag: flag, key: key, usage: usage, kind: KindJSON}
}
func list(flag, key, usage string) field {
	return field{flag: flag, key: key, usage: usage, kind: KindList}
}

// file is a CLI flag naming a file whose content the CLI reads; other clients pass the value
// through the matching value parameter instead.
func file(flag, key, usage string) field {
	return field{flag: flag, key: key, usage: usage, file: true}
}

const (
	orgP     = "/orgs/{org}"
	projP    = orgP + "/projects/{project}"
	envP     = orgP + "/environments/{env}"
	svcP     = orgP + "/services/{service}"
	depP     = orgP + "/deployments/{deployment}"
	penvP    = projP + "/environments/{env}"
	queueP   = penvP + "/queues/{queue}"
	alarmP   = penvP + "/alarms"
	storageP = projP + "/storage"
	nodeP    = "/nodes/{node}"
)

var envQuery = q("env", "environment", "Environment ID (default production; or BERTH_ENV)")

// allOrIDs is the body of replay and purge: --all or --ids.
func allOrIDs(in *invocation) error {
	if in.body["all"] == nil && in.body["ids"] == nil {
		return errors.New("one of --all or --ids is required")
	}
	return nil
}

var specs = concat(coreSpecs, serviceSpecs, variableSpecs, dataSpecs, queueSpecs, storageSpecs, githubSpecs, platformSpecs, transferSpecs)

func concat(lists ...[]*spec) []*spec {
	var out []*spec
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}
