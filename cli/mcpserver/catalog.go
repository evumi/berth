package mcpserver

import (
	"fmt"
	"sort"
	"strings"

	"github.com/evumi/berth/cli/catalog"
)

// Tool names.
const (
	toolContext  = "berth_context"
	toolSearch   = "berth_search"
	toolRead     = "berth_read"
	toolWrite    = "berth_write"
	toolDeploy   = "berth_deploy"
	toolLogs     = "berth_logs"
	toolDiagnose = "berth_diagnose"
	toolOverview = "berth_overview"
)

// highRiskGroups are hidden like high-risk scopes: they administer the platform itself.
var highRiskGroups = map[string]bool{"node": true, "platform": true, "update": true}

// remoteNever are scopes /mcp never exposes (and never grants to third-party clients).
var remoteNever = map[string]bool{"terminal": true, "platform:admin": true}

// access is how a command may be reached over MCP.
type access struct {
	tool string // berth_read, berth_write, berth_logs, berth_deploy; "" when not at all
	why  string // why not, for errors and search
}

// access decides a command's tool. Interactive sessions and binary transfers stay with the
// CLI; high-risk commands are hidden unless the server was started to show them, because a
// revealed secret in the context can be exfiltrated by a prompt injection.
func (s *server) access(c catalog.Command) access {
	switch c.Out {
	case catalog.OutTerminal:
		return access{why: "interactive shells are not available over MCP; use berth ssh in a terminal"}
	case catalog.OutUpload, catalog.OutDownload:
		return access{why: "binary transfers are not available over MCP; use the berth CLI (" + c.Name + ")"}
	}
	if c.Secret {
		return access{why: c.Name + " answers with a secret value, which never goes to a model; run it with the berth CLI in a terminal"}
	}
	if c.SecretInput {
		return access{why: c.Name + " sets or replaces a Git access token (or shares its route), which never passes through a model; run it with the berth CLI in a terminal"}
	}
	if s.opts.Surface == SurfaceRemote && remoteNever[c.Scope] {
		return access{why: "scope " + c.Scope + " is not available over remote MCP"}
	}
	if (c.HighRisk || highRiskGroups[c.Group]) && !s.opts.HighRisk {
		hint := "start berth mcp with --enable-high-risk"
		if s.opts.Surface == SurfaceRemote {
			hint = "connect to /mcp?high_risk=1 with a grant that has scope " + c.Scope
		}
		return access{why: c.Name + " is high risk and hidden; " + hint}
	}
	switch {
	case c.Out == catalog.OutSSE && c.Name == "logs":
		return access{tool: toolLogs}
	case c.Out == catalog.OutSSE:
		return access{tool: toolDeploy, why: "streams are not available; berth_deploy follows a deployment it starts"}
	case c.ReadOnly:
		return access{tool: toolRead}
	case s.opts.ReadOnly:
		return access{why: "the server is read-only"}
	}
	return access{tool: toolWrite}
}

// usable reports whether tool may run c, with the reason when it may not.
func (s *server) usable(c catalog.Command, tool string) error {
	a := s.access(c)
	switch {
	case a.tool == "":
		return fmt.Errorf("%s: %s", c.Name, a.why)
	case a.tool != tool && a.tool == toolDeploy:
		return fmt.Errorf("%s: %s", c.Name, a.why)
	case a.tool != tool:
		return fmt.Errorf("%s runs with %s, not %s", c.Name, a.tool, tool)
	}
	return nil
}

// schema is a command's parameters as a JSON Schema object.
func (s *server) schema(c catalog.Command, defaults map[string]string) map[string]any {
	props := map[string]any{}
	var required []string
	for _, p := range c.ToolParams() {
		prop := map[string]any{"description": p.Usage}
		switch p.Kind {
		case catalog.KindInt:
			prop["type"] = "integer"
		case catalog.KindBool:
			prop["type"] = "boolean"
		case catalog.KindList:
			prop["type"] = []string{"array", "string"}
			prop["items"] = map[string]any{"type": "string"}
		case catalog.KindJSON:
		default:
			prop["type"] = "string"
		}
		if p.In == catalog.InData && !c.RawBody() {
			prop["type"] = "object"
		}
		def := ""
		if p.EnvDefault != "" {
			def = defaults[p.Name]
		}
		if def != "" {
			prop["default"] = def
		}
		if p.Required && def == "" {
			required = append(required, p.Name)
		}
		props[p.Name] = prop
	}
	out := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

// summary is a one-line parameter list for validation errors.
func summary(c catalog.Command) string {
	var parts []string
	for _, p := range c.ToolParams() {
		part := p.Name + " (" + p.Kind.String()
		if p.Required {
			part += ", required"
		}
		parts = append(parts, part+")")
	}
	if len(parts) == 0 {
		return c.Name + " takes no parameters"
	}
	return c.Name + " parameters: " + strings.Join(parts, ", ")
}

type searchHit struct {
	Command  string `json:"command"`
	Use      string `json:"use"`
	Method   string `json:"method"`
	Path     string `json:"path"`
	Scope    string `json:"scope"`
	HighRisk bool   `json:"high_risk"`
	ReadOnly bool   `json:"read_only"`
	// Destructive and Idempotent are the command's own hints; berth_write as a whole is
	// marked destructive, so a client confirms each call.
	Destructive bool           `json:"destructive"`
	Idempotent  bool           `json:"idempotent"`
	Tool        string         `json:"tool"`
	Params      map[string]any `json:"params"`
	CLI         string         `json:"cli"`
}

type searchGroup struct {
	Group    string `json:"group"`
	Use      string `json:"use"`
	Commands int    `json:"commands"`
}

// queryWords extracts lowercase ASCII [a-z0-9]+ tokens from query without regexp overhead.
func queryWords(s string) []string {
	var out []string
	i := 0
	for i < len(s) {
		for i < len(s) && !isASCIIWord(s[i]) {
			i++
		}
		start := i
		hasUpper := false
		for i < len(s) && isASCIIWord(s[i]) {
			if s[i] >= 'A' && s[i] <= 'Z' {
				hasUpper = true
			}
			i++
		}
		if i > start {
			if hasUpper {
				out = append(out, strings.ToLower(s[start:i]))
			} else {
				out = append(out, s[start:i])
			}
		}
	}
	return out
}

func isASCIIWord(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// search scores visible commands against the query: name and group words count most, then the
// description, the path and the parameter names. It caps the returned slice within maxBytes
// without injecting string markers into commands, reporting truncated=true when trimmed.
func (s *server) search(query, group, method string, limit, maxBytes int, defaults func(catalog.Command) map[string]string) (any, bool) {
	terms := queryWords(query)
	method = strings.ToUpper(method)
	if len(terms) == 0 && group == "" && method == "" {
		counts := map[string]int{}
		for _, c := range catalog.All() {
			if s.access(c).tool != "" {
				counts[c.Group]++
			}
		}
		var out []searchGroup
		for _, g := range catalog.Groups() {
			if counts[g.Name] > 0 {
				out = append(out, searchGroup{Group: g.Name, Use: g.Use, Commands: counts[g.Name]})
			}
		}
		return map[string]any{"groups": out, "hint": "pass query or group to list commands"}, false
	}
	type scored struct {
		c     catalog.Command
		score int
	}
	var hits []scored
	for _, c := range catalog.All() {
		if s.access(c).tool == "" || group != "" && c.Group != group || method != "" && c.Method != method {
			continue
		}
		score := 0
		if len(terms) > 0 {
			name := c.SearchTokens()
			use := c.UseLower()
			params := c.ToolParams()
			for _, t := range terms {
				for _, w := range name {
					switch {
					case w == t:
						score += 8
					case strings.HasPrefix(w, t):
						score += 4
					}
				}
				if strings.Contains(use, t) {
					score += 2
				}
				if strings.Contains(c.Path, t) {
					score++
				}
				for _, p := range params {
					if strings.Contains(p.Name, t) {
						score++
						break
					}
				}
			}
			if score == 0 {
				continue
			}
		}
		hits = append(hits, scored{c, score})
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	out := []searchHit{}
	used := 64 // JSON envelope overhead
	truncated := false
	for _, h := range hits[:min(len(hits), limit)] {
		c := h.c
		item := searchHit{Command: c.Name, Use: c.Use, Method: c.Method, Path: c.Path, Scope: c.Scope,
			HighRisk: c.HighRisk || highRiskGroups[c.Group], ReadOnly: c.ReadOnly, Tool: s.access(c).tool,
			Destructive: c.Destructive, Idempotent: c.Idempotent,
			Params: s.schema(c, defaults(c)), CLI: usage(c)}
		itemBytes := size(item) + 1
		if maxBytes > 0 && used+itemBytes > maxBytes {
			truncated = true
			if len(out) > 0 {
				break
			}
			out = append(out, item)
			break
		}
		out = append(out, item)
		used += itemBytes
	}
	return map[string]any{"commands": out, "matched": len(hits)}, truncated
}

// usage is the command's CLI synopsis.
func usage(c catalog.Command) string {
	parts := []string{"berth", c.Name}
	for _, p := range c.Params {
		if p.CLIOnly && !p.File {
			continue
		}
		f := "--" + p.Name
		if !p.Required || p.In == catalog.InData {
			f = "[" + f + "]"
		}
		parts = append(parts, f)
	}
	return strings.Join(parts, " ")
}
