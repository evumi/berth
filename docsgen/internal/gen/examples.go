package gen

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/evumi/berth/cli/catalog"
)

// exampleIDs are the sample values used in every usage block.
var exampleIDs = map[string]string{
	"org": "org_example", "project": "prj_example", "service": "svc_example", "env": "env_example",
	"environment": "env_example", "deployment": "dep_example", "domain": "dom_example", "node": "node_example",
	"instance": "inst_example", "bucket": "bkt_example", "queue": "queue_example", "capability": "cap_example",
}

func exampleID(name string) string {
	if v, ok := exampleIDs[name]; ok {
		return v
	}
	return strings.ReplaceAll(name, "-", "_") + "_example"
}

// exampleValue is a sample for a required parameter; ID-like names get an ID.
func exampleValue(p catalog.Param) any {
	switch p.Kind {
	case catalog.KindInt:
		return 1
	case catalog.KindBool:
		return true
	case catalog.KindJSON:
		return map[string]any{}
	case catalog.KindList:
		return []string{"example"}
	}
	if p.In == catalog.InPath {
		return exampleID(p.Name)
	}
	if _, ok := exampleIDs[p.Name]; ok {
		return exampleID(p.Name)
	}
	if strings.HasSuffix(p.Name, "-id") || p.Name == "id" {
		return exampleID(p.Name)
	}
	return "example"
}

// required lists the parameters an example must carry, once per name.
func requiredParams(c catalog.Command) []catalog.Param {
	var out []catalog.Param
	seen := map[string]bool{}
	for _, p := range c.Params {
		if !p.Required || seen[p.Name] {
			continue
		}
		seen[p.Name] = true
		out = append(out, p)
	}
	return out
}

func hasOrg(c catalog.Command) bool {
	for _, p := range c.Params {
		if p.Name == "org" && p.In == catalog.InPath {
			return true
		}
	}
	return false
}

// cliExample is `berth <name> --flag value` for the required parameters, without --org.
func cliExample(c catalog.Command) string {
	parts := []string{"berth", c.Name}
	for _, p := range requiredParams(c) {
		if p.Name == "org" {
			continue
		}
		flag := "--" + p.Name
		switch v := exampleValue(p).(type) {
		case bool:
			parts = append(parts, flag)
		case int:
			parts = append(parts, flag, "1")
		case map[string]any:
			parts = append(parts, flag, "'{}'")
		case []string:
			parts = append(parts, flag, strings.Join(v, ","))
		case string:
			if p.File {
				v = "./" + p.Name + ".txt"
			}
			parts = append(parts, flag, shellWord(v))
		}
	}
	return strings.Join(parts, " ")
}

func shellWord(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-./:") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// jsonObj is an ordered JSON object, so examples read in parameter order.
type jsonObj struct {
	keys []string
	vals map[string]any
}

func newObj() *jsonObj { return &jsonObj{vals: map[string]any{}} }

func (o *jsonObj) set(key string, v any) {
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = v
}

// setPath stores v under a dotted key ("a.b").
func (o *jsonObj) setPath(path string, v any) {
	head, rest, nested := strings.Cut(path, ".")
	if !nested {
		o.set(head, v)
		return
	}
	child, ok := o.vals[head].(*jsonObj)
	if !ok {
		child = newObj()
		o.set(head, child)
	}
	child.setPath(rest, v)
}

func (o *jsonObj) write(b *strings.Builder, indent string) {
	if len(o.keys) == 0 {
		b.WriteString("{}")
		return
	}
	b.WriteString("{\n")
	for i, k := range o.keys {
		kb, _ := json.Marshal(k)
		b.WriteString(indent + "  " + string(kb) + ": ")
		writeJSON(b, o.vals[k], indent+"  ")
		if i < len(o.keys)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString(indent + "}")
}

func writeJSON(b *strings.Builder, v any, indent string) {
	if o, ok := v.(*jsonObj); ok {
		o.write(b, indent)
		return
	}
	if m, ok := v.(map[string]any); ok && len(m) == 0 {
		b.WriteString("{}")
		return
	}
	enc, _ := json.Marshal(v)
	b.Write(enc)
}

func (o *jsonObj) String() string {
	var b strings.Builder
	o.write(&b, "")
	return b.String()
}

// mcpExample is the MCP pane in Markdown: a sentence naming the tool, then the call as JSON.
func mcpExample(l *Lang, c catalog.Command) string {
	note, call := mcpParts(l, c)
	if call == "" {
		return note
	}
	return note + "\n\n```json\n" + call + "\n```"
}

// mcpParts is the sentence naming the tool and the call as JSON. The call is empty when MCP
// never runs the command; the sentence then says why.
func mcpParts(l *Lang, c catalog.Command) (note, call string) {
	a := accessFor(c)
	if a.Tool == "" {
		return l.T(a.NA) + ".", ""
	}
	args := newObj()
	for _, p := range requiredParams(c) {
		if p.Name == "org" || p.CLIOnly {
			continue
		}
		name := p.Name
		if p.In == catalog.InData {
			name = catalog.DataParam
		}
		args.set(name, exampleValue(p))
	}
	var top *jsonObj
	var comment string
	switch {
	case a.Rollback:
		top = newObj()
		top.set("rollback_of", exampleID("deployment"))
		comment = l.T("mcp.rb.cmt")
	case a.Tool == toolDeploy:
		top, comment = args, l.T("mcp.deploy.cmt")
	case a.Tool == toolLogs:
		top, comment = args, l.T("mcp.logs.cmt")
	default:
		top = newObj()
		top.set("command", c.Name)
		top.set("args", args)
		comment = l.T("mcp.tool.cmt", a.Tool)
	}
	note = comment
	if a.Hidden {
		note += " " + l.T("mcp.hidden.cmt")
	}
	return note, compactJSON(top)
}

// compactJSON writes small objects on one line, the way a person would type a tool call.
func compactJSON(o *jsonObj) string {
	if one := inlineJSON(o); len(one) <= 72 {
		return one
	}
	return o.String()
}

func inlineJSON(v any) string {
	switch t := v.(type) {
	case *jsonObj:
		if len(t.keys) == 0 {
			return "{}"
		}
		parts := make([]string, len(t.keys))
		for i, k := range t.keys {
			kb, _ := json.Marshal(k)
			parts[i] = string(kb) + ": " + inlineJSON(t.vals[k])
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	case map[string]any:
		return "{}"
	}
	enc, _ := json.Marshal(v)
	return string(enc)
}

// httpExample is the request line and, for body parameters, the JSON body.
func httpExample(c catalog.Command) string {
	path := c.Path
	for _, p := range c.Params {
		if p.In == catalog.InPath {
			path = strings.ReplaceAll(path, "{"+p.Name+"}", exampleID(p.Name))
		}
	}
	q := url.Values{}
	body := newObj()
	for _, p := range requiredParams(c) {
		switch p.In {
		case catalog.InQuery:
			q.Set(p.BodyKey, exampleStr(p))
		case catalog.InBody:
			if p.CLIOnly || strings.HasPrefix(p.BodyKey, "_.") {
				continue
			}
			body.setPath(p.BodyKey, exampleValue(p))
		}
	}
	line := c.Method + " https://berth.example.com/api/v1" + path
	if len(q) > 0 {
		line += "?" + q.Encode()
	}
	if len(body.keys) == 0 {
		return line
	}
	return line + "\n\n" + body.String()
}

func exampleStr(p catalog.Param) string {
	if s, ok := exampleValue(p).(string); ok {
		return s
	}
	return "1"
}
