package catalog

import (
	"errors"
	"fmt"
)

// nounUse is the one-line description of each command group in `berth help`.
var nounUse = map[string]string{
	"whoami":            "Show your account and authorized organizations",
	"org":               "Organization, quota, members, invitations, audit log, notifications, regions",
	"project":           "Projects, previews settings, templates and compose imports",
	"environment":       "Environments of a project",
	"preview":           "Preview environments: approve forks, resume, share links",
	"service":           "Services: configuration, scaling, instances, terminal, metrics, domains, links, backups, placement, edge cache, geo routing",
	"static":            "List artifacts, inspect traffic, publish, patch, diff and fork snapshots",
	"deployment":        "Deployments: queue, list, inspect, roll back, cancel, logs",
	"logs":              "Stream a service's container logs",
	"variable":          "Environment variables (values are hidden unless revealed)",
	"service-file":      "Config files a service brings: written into its container before it starts (content is hidden)",
	"org-variable":      "Organization variables inherited by services (values are hidden unless revealed)",
	"config":            "Project configuration documents and their versions",
	"domain":            "Custom domains of a service",
	"database":          "Database services: connection, external access, workbench, members, imports",
	"cron":              "Scheduled jobs and their runs",
	"kv":                "Key-value browser of an environment",
	"queue":             "Queues, messages, deliveries and dead letters",
	"alarm":             "Alarms of an environment",
	"capability":        "Project capabilities (cron, kv, queues, alarms, storage, d2, analytics, otel) and the project Valkey",
	"storage":           "Object storage: buckets, objects, bindings, replicas, domains, clusters, bucket CDN cache",
	"d2":                "Project libSQL database",
	"worker":            "Project Workers: source, versions, deploy, invoke",
	"api-token":         "Project API tokens for the Cloudflare-compatible queue API",
	"github":            "GitHub App connections of an organization",
	"git":               "GitLab and Gitea connections of an organization: connect, rotate token, repositories",
	"registry":          "Image registry pull credentials",
	"https":             "Organization HTTPS certificates and DNS providers (project-scoped commands are deprecated)",
	"node":              "Nodes (platform admin): list, scheduling, drain, offline, panel endpoints, ingress, panel move",
	"platform":          "Platform settings (admin): accounts, mail, GitHub App, HTTPS, node cleanup, panel domain, WAF, OTel, edge, storage, sandboxes",
	"cloud":             "Cloud compute (platform admin): multi-cloud providers, elastic machine pools, VM lifecycle and kill switch",
	"runner":            "GitHub Actions self-hosted runners: routing profiles and job history",
	"sandbox":           "Isolated sandboxes: create, run commands, read/write files, preview ports, snapshots, publish static artifacts",
	"update":            "Panel and agent self-update (platform admin)",
	"template":          "Service templates",
	"waf":               "Project web application firewall: settings, rule presets, custom rules, exclusions, events",
	"script":            "JavaScript extensions: project scripts, bindings, webhooks, notification templates",
	"alert":             "Alert rules and incidents",
	"uptime":            "Uptime monitors",
	"log-drain":         "Organization log drains (OpenTelemetry export)",
	"otel":              "OpenTelemetry observability: overview, RED metrics, traces, service map, error tracking",
	"otel-destinations": "Organization OpenTelemetry export destinations",
	"api":               "Call any /api/v1 route",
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
	sbxP     = orgP + "/sandboxes/{sandbox}"
	nodeP    = "/nodes/{node}"
)

var envQuery = q("env", "environment", "Environment ID (default production; or BERTH_ENV)")

// needsBody refuses a request without any body field.
func needsBody(msg string) func(*invocation) error {
	return func(in *invocation) error {
		if len(in.body) == 0 {
			return errors.New(msg)
		}
		return nil
	}
}

// needsBool requires a boolean flag to be given, true or false, because the panel replaces
// the value.
func needsBool(flag string) func(*invocation) error {
	return func(in *invocation) error {
		if !in.set[flag] {
			return fmt.Errorf("--%s or --%s=false is required", flag, flag)
		}
		return nil
	}
}

// allOrIDs is the body of replay and purge: --all or --ids.
func allOrIDs(in *invocation) error {
	if in.body["all"] == nil && in.body["ids"] == nil {
		return errors.New("one of --all or --ids is required")
	}
	return nil
}

var specs = concat(coreSpecs, serviceSpecs, staticSpecs, variableSpecs, dataSpecs, queueSpecs, storageSpecs, githubSpecs, gitSpecs, platformSpecs, transferSpecs, extensionSpecs, monitorSpecs, sandboxSpecs, cloudComputeSpecs)

func concat(lists ...[]*spec) []*spec {
	var out []*spec
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}
