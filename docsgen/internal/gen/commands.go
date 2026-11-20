package gen

import (
	"slices"
	"strings"

	"github.com/evumi/berth/cli/catalog"
)

func code(s string) string { return "`" + s + "`" }

// CommandDoc is the page data of one command, in one language. Its text is already localized
// (inline Markdown rendered to HTML where it carries code spans), so the page only lays it out.
type CommandDoc struct {
	Slug   string     `json:"slug"`
	Name   string     `json:"name"`
	Title  string     `json:"title"`
	Use    string     `json:"use"`
	Group  string     `json:"group"`
	Meta   []MetaRow  `json:"meta"`
	Usage  UsageDoc   `json:"usage"`
	Params *ParamsDoc `json:"params,omitempty"`
	Body   []Segment  `json:"body"`
	TOC    []Heading  `json:"toc"`
}

// MetaRow is one line of the key/value block under the title.
type MetaRow struct {
	Key  string `json:"key"`
	HTML string `json:"html"`
	md   string
}

// UsageDoc is the three call examples. MCP is a note plus JSON; Code is empty when MCP never
// runs the command and Note says why.
type UsageDoc struct {
	Label   string `json:"label"`
	CLI     string `json:"cli"`
	MCPNote string `json:"mcpNote"`
	MCP     string `json:"mcp"`
	HTTP    string `json:"http"`
	OrgNote string `json:"orgNote,omitempty"`
}

// ParamsDoc is the parameters table with its localized column labels.
type ParamsDoc struct {
	Title  string      `json:"title"`
	Labels ParamLabels `json:"labels"`
	Rows   []ParamRow  `json:"rows"`
	reqYes string
	reqNo  string
}

// ParamLabels are the column names.
type ParamLabels struct {
	Flag     string `json:"flag"`
	Where    string `json:"where"`
	Required string `json:"required"`
	Desc     string `json:"desc"`
	Default  string `json:"default"`
}

// ParamRow is one flag. Where and Desc are plain text with code spans already rendered as HTML.
type ParamRow struct {
	Flag     string `json:"flag"`
	Where    string `json:"where"`
	Required bool   `json:"required"`
	Desc     string `json:"desc"`
	Default  string `json:"default,omitempty"`
	whereMD  string
}

func commandPage(l *Lang, c catalog.Command) (*Page, error) {
	slug := CommandSlug(c.Name)
	extra, err := loadExtra(l, slug)
	if err != nil {
		return nil, err
	}

	meta := []MetaRow{
		{Key: l.T("meta.route"), md: code(c.Method + " /api/v1" + c.Path)},
		{Key: l.T("meta.scope"), md: scopeRow(l, c)},
		{Key: l.T("meta.mcp"), md: mcpRow(l, c)},
	}
	if len(c.Aliases) > 0 {
		al := make([]string, len(c.Aliases))
		for i, a := range c.Aliases {
			al[i] = code("berth " + a)
		}
		meta = append(meta, MetaRow{Key: l.T("meta.aliases"), md: strings.Join(al, ", ")})
	}
	meta = append(meta, MetaRow{Key: l.T("meta.effect"), md: effectRow(l, c)})
	if c.Wait {
		meta = append(meta, MetaRow{Key: l.T("meta.wait"), md: l.T("wait.row")})
	}
	if c.HighRisk {
		meta = append(meta, MetaRow{Key: l.T("meta.risk"), md: l.T("risk.row", c.Scope)})
	}
	for i := range meta {
		meta[i].HTML = inlineMD(meta[i].md)
	}

	mcpNote, mcpCode := mcpParts(l, c)
	usage := UsageDoc{Label: l.T("tabs.usage"), CLI: cliExample(c), MCPNote: mcpNote, MCP: mcpCode, HTTP: httpExample(c)}
	if hasOrg(c) {
		usage.OrgNote = inlineMD(l.T("org.note"))
	}
	params := paramsDoc(l, c)

	var b strings.Builder
	b.WriteString("# berth " + c.Name + "\n\n" + c.Use + "\n\n")
	b.WriteString(":::meta\n")
	for _, m := range meta {
		b.WriteString("- " + m.Key + ": " + m.md + "\n")
	}
	b.WriteString(":::\n\n")
	b.WriteString("## " + l.T("h.usage") + " {#usage}\n\n")
	b.WriteString(":::tabs " + l.T("tabs.usage") + "\n")
	b.WriteString("### " + l.T("tab.cli") + "\n\n```bash\n" + usage.CLI + "\n```\n\n")
	b.WriteString("### " + l.T("tab.mcp") + "\n\n" + mcpExample(l, c) + "\n\n")
	b.WriteString("### " + l.T("tab.http") + "\n\n```http\n" + usage.HTTP + "\n```\n")
	b.WriteString(":::\n\n")
	if usage.OrgNote != "" {
		b.WriteString(l.T("org.note") + "\n\n")
	}
	toc := []Heading{{ID: "usage", Text: l.T("h.usage")}}
	if params != nil {
		b.WriteString("## " + l.T("h.params") + " {#params}\n\n" + paramsMarkdown(params))
		toc = append(toc, Heading{ID: "params", Text: l.T("h.params")})
	}
	var body []Segment
	if extra != "" {
		b.WriteString("\n" + extra)
		var heads []Heading
		body, heads = renderSegments(extra)
		toc = append(toc, heads...)
	}

	cc := c
	doc := &CommandDoc{
		Slug: slug, Name: c.Name, Title: "berth " + c.Name, Use: c.Use, Group: c.Group,
		Meta: meta, Usage: usage, Params: params, Body: body, TOC: toc,
	}
	if doc.Body == nil {
		doc.Body = []Segment{}
	}
	return &Page{
		Path: commandPath(c.Name), Title: "berth " + c.Name, NavTitle: strings.TrimPrefix(c.Name, c.Group+" "), Summary: c.Use,
		Section: "ref", Group: c.Group, MD: b.String(), Cmd: &cc, doc: doc,
	}, nil
}

func scopeRow(l *Lang, c catalog.Command) string {
	if slices.Contains(catalog.LoginScopes(), c.Scope) {
		return l.T("scope.default", c.Scope)
	}
	return l.T("scope.extra", c.Scope, c.Scope)
}

func effectRow(l *Lang, c catalog.Command) string {
	if c.ReadOnly {
		return l.T("effect.read")
	}
	parts := []string{l.T("effect.write")}
	if c.Destructive {
		parts = append(parts, l.T("effect.destr"))
	}
	if c.Idempotent {
		parts = append(parts, l.T("effect.idem"))
	} else {
		parts = append(parts, l.T("effect.nidem"))
	}
	return strings.Join(parts, l.T("sep.comma"))
}

func cell(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "|", `\|`), "\n", " ") }

func paramsDoc(l *Lang, c catalog.Command) *ParamsDoc {
	var rows []*ParamRow
	byName := map[string]*ParamRow{}
	wheres := map[string][]string{}
	for _, p := range c.Params {
		flag := p.Name
		var where string
		switch {
		case p.In == catalog.InData:
			where = l.T("where.data")
		case p.CLIOnly || p.File || strings.HasPrefix(p.BodyKey, "_."):
			where = l.T("where.cli")
		case p.In == catalog.InPath:
			where = l.T("where.path", p.Name)
		case p.In == catalog.InQuery:
			where = l.T("where.query", p.BodyKey)
		default:
			where = l.T("where.body", p.BodyKey)
		}
		r := byName[flag]
		if r == nil {
			r = &ParamRow{Flag: "--" + flag, Desc: p.Usage, Default: p.EnvDefault}
			byName[flag] = r
			rows = append(rows, r)
		}
		wheres[flag] = append(wheres[flag], where)
		r.Required = r.Required || p.Required
		if r.Default == "" {
			r.Default = p.EnvDefault
		}
	}
	if len(rows) == 0 && !c.Wait {
		return nil
	}
	d := &ParamsDoc{
		Title:  l.T("h.params"),
		Labels: ParamLabels{Flag: l.T("p.flag"), Where: l.T("p.where"), Required: l.T("p.required"), Desc: l.T("p.desc"), Default: l.T("p.default")},
		Rows:   []ParamRow{},
		reqYes: l.T("req.yes"), reqNo: l.T("req.no"),
	}
	for _, r := range rows {
		r.whereMD = strings.Join(wheres[strings.TrimPrefix(r.Flag, "--")], "; ")
		r.Where = inlineMD(r.whereMD)
		d.Rows = append(d.Rows, *r)
	}
	if c.Wait {
		d.Rows = append(d.Rows, ParamRow{Flag: "--wait", Where: l.T("where.wait"), whereMD: l.T("where.wait"), Desc: l.T("wait.param")})
	}
	return d
}

// paramsMarkdown is the parameters table of the Markdown twin.
func paramsMarkdown(d *ParamsDoc) string {
	var b strings.Builder
	lb := d.Labels
	b.WriteString("| " + strings.Join([]string{lb.Flag, lb.Where, lb.Required, lb.Desc, lb.Default}, " | ") + " |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for _, r := range d.Rows {
		req := d.reqNo
		if r.Required {
			req = d.reqYes
		}
		def := ""
		if r.Default != "" {
			def = code(r.Default)
		}
		b.WriteString("| " + code(r.Flag) + " | " + cell(r.whereMD) + " | " + req + " | " + cell(r.Desc) + " | " + def + " |\n")
	}
	return b.String()
}

// indexPage lists every group with its commands, route and scope.
func indexPage(l *Lang, groups []*Group) *Page {
	var b strings.Builder
	b.WriteString("# " + l.T("idx.title") + "\n\n" + l.T("idx.lead") + "\n\n")
	b.WriteString("## " + l.T("idx.scopes") + " {#scopes}\n\n")
	b.WriteString("- " + l.T("idx.default", codeList(catalog.LoginScopes())) + "\n")
	b.WriteString("- " + l.T("idx.high", codeList(catalog.HighRiskScopes())) + "\n\n")
	for _, g := range groups {
		b.WriteString("## " + g.Name + " {#" + g.Name + "}\n\n")
		if g.Use != "" {
			b.WriteString(g.Use + "\n\n")
		}
		b.WriteString("| " + l.T("idx.cmd") + " | " + l.T("idx.route") + " | " + l.T("idx.scope") + " |\n|---|---|---|\n")
		for _, p := range g.Pages {
			c := p.Cmd
			b.WriteString("| [" + c.Name + "](/docs/" + p.Path + ") | " + code(c.Method+" /api/v1"+c.Path) + " | " + code(c.Scope) + " |\n")
		}
		b.WriteString("\n")
	}
	return &Page{Path: "commands", Title: l.T("idx.title"), NavTitle: l.T("idx.title"), Summary: l.T("idx.summary"), Section: "ref", MD: b.String()}
}

func codeList(items []string) string {
	out := make([]string, len(items))
	for i, s := range items {
		out[i] = code(s)
	}
	return strings.Join(out, ", ")
}
