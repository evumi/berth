package gen

import (
	"strings"

	"github.com/evumi/berth/cli/catalog"
)

// The tool names and gating below mirror cli/mcpserver/catalog.go (access, highRiskGroups,
// remoteNever). That package keeps them unexported and pulls in the MCP SDK, so the generator
// restates the rules; TestMCPAccessMatchesRules pins the cases that matter.
const (
	toolRead   = "berth_read"
	toolWrite  = "berth_write"
	toolDeploy = "berth_deploy"
	toolLogs   = "berth_logs"
)

var highRiskGroups = map[string]bool{"node": true, "platform": true, "update": true}

var remoteNever = map[string]bool{"terminal": true, "platform:admin": true}

// mcpAccess is how a command is reached over MCP.
type mcpAccess struct {
	Tool     string // "" when MCP never runs it
	NA       string // lang key explaining why not
	Hidden   bool   // high risk: hidden unless the server shows it
	Remote   bool   // never over remote MCP
	Mutating bool   // not offered with --read-only
	Rollback bool   // berth_deploy with rollback_of
}

func accessFor(c catalog.Command) mcpAccess {
	var a mcpAccess
	switch c.Out {
	case catalog.OutTerminal:
		a.NA = "mcp.na.term"
		return a
	case catalog.OutUpload, catalog.OutDownload:
		a.NA = "mcp.na.binary"
		return a
	}
	if c.Secret {
		a.NA = "mcp.na.secret"
		return a
	}
	a.Hidden = c.HighRisk || highRiskGroups[c.Group]
	a.Remote = remoteNever[c.Scope]
	a.Mutating = !c.ReadOnly
	switch {
	case c.Name == "deployment create":
		a.Tool = toolDeploy
	case c.Name == "deployment rollback":
		a.Tool, a.Rollback = toolDeploy, true
	case c.Out == catalog.OutSSE && c.Name == "logs":
		a.Tool = toolLogs
	case c.Out == catalog.OutSSE:
		a.NA = "mcp.na.stream"
	case c.ReadOnly:
		a.Tool = toolRead
	default:
		a.Tool = toolWrite
	}
	return a
}

// mcpRow is the "MCP tool" meta value.
func mcpRow(l *Lang, c catalog.Command) string {
	a := accessFor(c)
	if a.Tool == "" {
		return l.T(a.NA)
	}
	var out string
	switch {
	case a.Rollback:
		out = l.T("mcp.rollback")
	default:
		out = "`" + a.Tool + "`"
	}
	var notes []string
	if a.Hidden {
		notes = append(notes, l.T("mcp.hidden"))
	}
	if a.Remote {
		notes = append(notes, l.T("mcp.remote", c.Scope))
	}
	if a.Mutating {
		notes = append(notes, l.T("mcp.readonly"))
	}
	if len(c.Redact) > 0 {
		keys := make([]string, len(c.Redact))
		for i, k := range c.Redact {
			keys[i] = "`" + k + "`"
		}
		notes = append(notes, l.T("mcp.redact", strings.Join(keys, l.T("sep.comma"))))
	}
	if len(notes) > 0 {
		out += " (" + strings.Join(notes, l.T("sep.semi")) + ")"
	}
	return out
}
