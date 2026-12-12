package catalog

import (
	"net/url"
	"sort"
	"strings"
)

// ParamIn is where a parameter goes in the request.
type ParamIn int

const (
	InPath ParamIn = iota
	InQuery
	InBody
	// InData is the whole JSON body (DataParam, or --data-file on the CLI).
	InData
)

func (p ParamIn) String() string { return [...]string{"path", "query", "body", "data"}[p] }

// Param is one parameter of a command, named like its CLI flag.
type Param struct {
	Name     string
	In       ParamIn
	Kind     Kind
	Required bool
	Usage    string
	// EnvDefault is the BERTH_* variable a CLI session may pin it with.
	EnvDefault string
	// BodyKey is the dotted JSON key a body parameter fills ("_." keys are drafts the
	// command's rules turn into the body).
	BodyKey string
	// File marks a CLI flag that names a file; its Args value must be a Loader.
	File bool
	// CLIOnly parameters are not offered to tool clients (File ones neither).
	CLIOnly bool
}

// Command is one "<group> <verb>" command.
type Command struct {
	Name, Use, Method, Path, Scope, Group string
	// Params lists the CLI flags in declaration order: path IDs, query, body, then data.
	// A query parameter can share its name with a path ID; both read the same value.
	Params  []Param
	Out     OutKind
	Aliases []string
	// HighRisk commands need a high-risk OAuth scope (see highRiskScopes).
	HighRisk bool
	// ReadOnly commands are GETs.
	ReadOnly bool
	// Wait commands queue a deployment the caller may follow.
	Wait bool
	// Secret commands answer with a credential and nothing else (a revealed value, a signed
	// URL); MCP never runs them, so no secret reaches a model's context.
	Secret bool
	// SecretInput commands take an access token; MCP never runs them (see secretInputs).
	SecretInput bool
	// Redact are top-level answer keys holding a one-time credential (an invitation or share
	// URL, a token secret); MCP replaces their values so the action itself still works.
	Redact []string
	// Destructive commands may remove or overwrite state; Idempotent ones can be repeated
	// with the same effect. Both become MCP tool hints (see safety.go).
	Destructive, Idempotent bool

	spec *spec
}

// Request is a built panel request, relative to /api/v1.
type Request struct {
	Method, Path string
	Query        url.Values
	Body         []byte
	Out          OutKind
	// CommandName is empty for raw API requests, even when the route matches
	// a command for access checks. Only named commands reshape JSON results.
	CommandName string
}

// URL is the path with its encoded query.
func (r *Request) URL() string {
	if len(r.Query) == 0 {
		return r.Path
	}
	return r.Path + "?" + r.Query.Encode()
}

// highRiskScopes mirrors the HighRisk entries of internal/panel/oauth/scopes.go Catalog. The
// cli module cannot import the panel; a panel test keeps the two lists equal.
var highRiskScopes = map[string]bool{
	"secrets:reveal":  true,
	"databases:read":  true,
	"databases:query": true,
	"sandboxes:write": true,
	"terminal":        true,
	"platform:admin":  true,
}

// HighRiskScopes lists the mirrored high-risk scopes, sorted.
func HighRiskScopes() []string {
	out := make([]string, 0, len(highRiskScopes))
	for s := range highRiskScopes {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// loginScopes mirrors the panel's default scopes (oauth.Catalog entries with Default), which
// the one-click consent grants; TestCatalogMatchesBearerScopes keeps them in step.
var loginScopes = []string{"account:read", "org:read", "projects:read", "projects:write", "services:read", "services:write", "deploy", "logs:read", "previews:access", "variables:read", "variables:write", "capabilities:read"}

// LoginScopes is what berth login asks for by default: the OIDC scopes for a refreshable
// sign-in plus the panel's default scopes. Anything else is asked for with --scopes and
// ticked on the consent page.
func LoginScopes() []string {
	return append([]string{"openid", "offline_access"}, loginScopes...)
}

var (
	commands []Command
	byName   = map[string]int{}
	aliases  = map[string]int{}
)

func init() {
	for _, s := range specs {
		if _, dup := byName[s.name]; dup {
			panic("duplicate command " + s.name)
		}
		byName[s.name] = len(commands)
		for _, a := range s.aliases {
			aliases[a] = len(commands)
		}
		commands = append(commands, newCommand(s))
	}
}

func newCommand(s *spec) Command {
	c := Command{
		Name: s.name, Use: s.use, Method: s.method, Path: s.path, Scope: s.scope,
		Group: strings.SplitN(s.name, " ", 2)[0], Out: s.out, Aliases: s.aliases,
		HighRisk: highRiskScopes[s.scope], ReadOnly: s.method == "GET", Wait: s.wait, spec: s,
		Secret: secretAnswers[s.name], SecretInput: secretInputs[s.name], Redact: oneTimeCredentials[s.name],
		Destructive: isDestructive(s), Idempotent: s.method != "POST" && s.name != "static patch",
	}
	envDefault := func(name string, k Kind) string {
		if k != KindString {
			return ""
		}
		return envDefaults[name]
	}
	for _, p := range s.placeholders() {
		u := flagUsage[p]
		if u == "" {
			u = strings.ReplaceAll(p, "_", " ")
		}
		c.Params = append(c.Params, Param{Name: p, In: InPath, Required: true, Usage: u, EnvDefault: envDefault(p, KindString)})
	}
	for _, q := range s.query {
		c.Params = append(c.Params, Param{Name: q.flag, In: InQuery, Usage: q.usage, EnvDefault: envDefault(q.flag, KindString), BodyKey: q.name})
	}
	for _, f := range s.body {
		c.Params = append(c.Params, Param{Name: f.flag, In: InBody, Kind: f.kind, Required: f.required, Usage: f.usage,
			EnvDefault: envDefault(f.flag, f.kind), BodyKey: f.key, File: f.file, CLIOnly: f.cliOnly || f.file})
	}
	if s.dataFile || s.rawBody {
		c.Params = append(c.Params, Param{Name: DataFileFlag, In: InData, Kind: KindJSON, File: true, CLIOnly: false,
			Usage: "Read a JSON request body from a file (or - for stdin); body flags are merged on top"})
	}
	return c
}

// All returns every command in table order.
func All() []Command { return append([]Command(nil), commands...) }

// Lookup finds a command by name ("service get") or alias ("deploy", "service ssh").
func Lookup(name string) (Command, bool) {
	if i, ok := byName[name]; ok {
		return commands[i], true
	}
	if i, ok := aliases[name]; ok {
		return commands[i], true
	}
	return Command{}, false
}

// RawBody reports whether the data parameter is sent as given rather than as an object.
func (c Command) RawBody() bool { return c.spec.rawBody && !c.spec.dataFile }

// ToolParams are the parameters a non-CLI client passes: file flags give way to their direct
// values (--value-file to value, --data-file to data) and a name shared by a path ID and a
// query parameter appears once.
func (c Command) ToolParams() []Param {
	var out []Param
	seen := map[string]bool{}
	for _, p := range c.Params {
		if p.CLIOnly {
			continue
		}
		if p.In == InData {
			p.Name, p.File = DataParam, false
			if c.RawBody() {
				p.Usage = "The JSON request body"
			} else {
				p.Usage = "JSON object request body; other parameters are merged on top"
			}
		}
		if seen[p.Name] {
			continue
		}
		seen[p.Name] = true
		out = append(out, p)
	}
	return out
}

// Group is a command group with its description.
type Group struct {
	Name, Use string
	Commands  int
}

// Groups lists the command groups by name.
func Groups() []Group {
	counts := map[string]int{}
	for _, c := range commands {
		counts[c.Group]++
	}
	out := make([]Group, 0, len(counts))
	for n, k := range counts {
		out = append(out, Group{Name: n, Use: nounUse[n], Commands: k})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// MatchRoute finds the command for a concrete /api/v1-relative path (escaped as sent, query
// ignored). A literal segment beats a placeholder, so /nodes/resources is not /nodes/{node}.
func MatchRoute(method, path string) (Command, bool) {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	got := routeSegments(path)
	// Both sandbox publication routes need the same high-risk checks, even
	// on raw requests from a local client that can reach uncatalogued paths.
	if method == "POST" && len(got) == 7 && got[0] == "orgs" && got[1] != "" && got[2] == "projects" &&
		got[3] != "" && got[4] == "sandboxes" && got[5] != "" && got[6] == "publish-static" {
		return Lookup("sandbox publish-static")
	}
	best, bestScore := -1, -1
	for i, c := range commands {
		if c.Method != method {
			continue
		}
		want := routeSegments(c.Path)
		// The static file endpoint consumes a validated relative path (chi wildcard).
		if len(got) < len(want) || len(got) > len(want) && c.spec.tail == "" {
			continue
		}
		score := 0
		ok := true
		for j, w := range want {
			if strings.HasPrefix(w, "{") {
				if got[j] == "" {
					ok = false
					break
				}
				continue
			}
			if w != got[j] {
				ok = false
				break
			}
			score++
		}
		if ok && score > bestScore {
			best, bestScore = i, score
		}
	}
	if best < 0 {
		return Command{}, false
	}
	return commands[best], true
}

// routeSegments splits a path; a trailing slash does not count (chi mounts "/x/" and "/x").
func routeSegments(p string) []string {
	p = strings.TrimSuffix(p, "/")
	return strings.Split(strings.TrimPrefix(p, "/"), "/")
}
