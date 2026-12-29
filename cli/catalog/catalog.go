package catalog

import (
	"net/url"
	"sort"
	"strings"
	"sync"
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

	toolParams   []Param
	searchTokens []string
	useLower     string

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
	s.cachedPlaceholders = scanPlaceholders(s.path)
	if s.cachedPlaceholders == nil {
		s.cachedPlaceholders = []string{}
	}
	c := Command{
		Name: s.name, Use: s.use, Method: s.method, Path: s.path, Scope: s.scope,
		Group: strings.SplitN(s.name, " ", 2)[0], Out: s.out, Aliases: s.aliases,
		HighRisk: highRiskScopes[s.scope], ReadOnly: s.method == "GET", Wait: s.wait, spec: s,
		Secret: secretAnswers[s.name], SecretInput: secretInputs[s.name], Redact: oneTimeCredentials[s.name],
		Destructive: isDestructive(s), Idempotent: s.method != "POST" && s.name != "static patch",
		useLower: strings.ToLower(s.use),
	}
	envDefault := func(name string, k Kind) string {
		if k != KindString {
			return ""
		}
		return envDefaults[name]
	}
	for _, p := range s.cachedPlaceholders {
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
	c.toolParams = computeToolParams(c)
	c.searchTokens = computeSearchTokens(c.Name, c.Aliases)
	return c
}

func computeToolParams(c Command) []Param {
	var out []Param
	seen := make(map[string]bool, len(c.Params))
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

func computeSearchTokens(name string, aliases []string) []string {
	var out []string
	out = appendLowerWords(out, name)
	for _, a := range aliases {
		out = appendLowerWords(out, a)
	}
	return out
}

// appendLowerWords appends lowercase ASCII [a-z0-9]+ runs from s to dst.
func appendLowerWords(dst []string, s string) []string {
	i := 0
	for i < len(s) {
		for i < len(s) && !isWordASCII(s[i]) {
			i++
		}
		start := i
		hasUpper := false
		for i < len(s) && isWordASCII(s[i]) {
			if s[i] >= 'A' && s[i] <= 'Z' {
				hasUpper = true
			}
			i++
		}
		if i > start {
			if hasUpper {
				dst = append(dst, strings.ToLower(s[start:i]))
			} else {
				dst = append(dst, s[start:i])
			}
		}
	}
	return dst
}

func isWordASCII(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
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
	if c.toolParams != nil {
		return c.toolParams
	}
	return computeToolParams(c)
}

// SearchTokens returns the precomputed normalized [a-z0-9]+ tokens from the command name and aliases.
func (c Command) SearchTokens() []string { return c.searchTokens }

// UseLower returns the precomputed lowercased command description.
func (c Command) UseLower() string { return c.useLower }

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

type routeNode struct {
	literals map[string]*routeNode
	param    *routeNode
	cmdIdx   int
	tailIdx  int
}

func newRouteNode() *routeNode {
	return &routeNode{cmdIdx: -1, tailIdx: -1}
}

var (
	routeTrieOnce sync.Once
	routeTries    map[string]*routeNode
)

func buildRouteTrie() {
	tries := make(map[string]*routeNode, 6)
	insert := func(method, path string, cmdIdx int, hasTail bool, overwrite bool) {
		root := tries[method]
		if root == nil {
			root = newRouteNode()
			tries[method] = root
		}
		cur := root
		rest := strings.TrimPrefix(strings.TrimSuffix(path, "/"), "/")
		for {
			var seg string
			idx := strings.IndexByte(rest, '/')
			if idx >= 0 {
				seg = rest[:idx]
				rest = rest[idx+1:]
			} else {
				seg = rest
			}
			if strings.HasPrefix(seg, "{") {
				if cur.param == nil {
					cur.param = newRouteNode()
				}
				cur = cur.param
			} else {
				if cur.literals == nil {
					cur.literals = map[string]*routeNode{}
				}
				next := cur.literals[seg]
				if next == nil {
					next = newRouteNode()
					cur.literals[seg] = next
				}
				cur = next
			}
			if idx < 0 {
				break
			}
		}
		if overwrite || cur.cmdIdx < 0 {
			cur.cmdIdx = cmdIdx
		}
		if hasTail && (overwrite || cur.tailIdx < 0) {
			cur.tailIdx = cmdIdx
		}
	}
	for i, c := range commands {
		insert(c.Method, c.Path, i, c.spec.tail != "", false)
	}
	// Both sandbox publication routes need the same high-risk checks, even
	// on raw requests from a local client that can reach uncatalogued paths.
	if idx, ok := byName["sandbox publish-static"]; ok {
		insert("POST", "/orgs/{org}/projects/{project}/sandboxes/{sandbox}/publish-static", idx, false, true)
	}
	routeTries = tries
}

func matchRouteTrie(n *routeNode, rest string, score int, bestIdx, bestScore *int) {
	var seg, tail string
	hasMore := false
	if idx := strings.IndexByte(rest, '/'); idx >= 0 {
		seg = rest[:idx]
		tail = rest[idx+1:]
		hasMore = true
	} else {
		seg = rest
	}
	if child := n.literals[seg]; child != nil {
		nextScore := score + 1
		if !hasMore {
			if child.cmdIdx >= 0 && (nextScore > *bestScore || (nextScore == *bestScore && child.cmdIdx < *bestIdx)) {
				*bestIdx = child.cmdIdx
				*bestScore = nextScore
			}
		} else {
			if child.tailIdx >= 0 && (nextScore > *bestScore || (nextScore == *bestScore && child.tailIdx < *bestIdx)) {
				*bestIdx = child.tailIdx
				*bestScore = nextScore
			}
			matchRouteTrie(child, tail, nextScore, bestIdx, bestScore)
		}
	}
	if seg != "" && n.param != nil {
		child := n.param
		if !hasMore {
			if child.cmdIdx >= 0 && (score > *bestScore || (score == *bestScore && child.cmdIdx < *bestIdx)) {
				*bestIdx = child.cmdIdx
				*bestScore = score
			}
		} else {
			if child.tailIdx >= 0 && (score > *bestScore || (score == *bestScore && child.tailIdx < *bestIdx)) {
				*bestIdx = child.tailIdx
				*bestScore = score
			}
			matchRouteTrie(child, tail, score, bestIdx, bestScore)
		}
	}
}

// MatchRoute finds the command for a concrete /api/v1-relative path (escaped as sent, query
// ignored). A literal segment beats a placeholder, so /nodes/resources is not /nodes/{node}.
func MatchRoute(method, path string) (Command, bool) {
	routeTrieOnce.Do(buildRouteTrie)
	root := routeTries[method]
	if root == nil {
		return Command{}, false
	}
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	path = strings.TrimPrefix(strings.TrimSuffix(path, "/"), "/")
	bestIdx, bestScore := -1, -1
	matchRouteTrie(root, path, 0, &bestIdx, &bestScore)
	if bestIdx < 0 {
		return Command{}, false
	}
	return commands[bestIdx], true
}
