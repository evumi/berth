package gen

import "strings"

// mdPath is the root-relative URL of a page's Markdown twin.
func (s *Site) mdPath(p *Page) string { return "/docs/" + s.Lang.Prefix + p.Path + ".md" }

// LLMsTxt follows the llms.txt convention: an H1, a blockquote summary, then sections of
// links to the Markdown twins. Links are root-relative because every panel serves the file from
// its own domain.
func (s *Site) LLMsTxt() string {
	l := s.Lang
	var b strings.Builder
	b.WriteString("# Berth\n\n> " + l.T("llms.summary") + "\n\n" + l.T("llms.intro") + "\n")
	section := func(title string, pages []*Page, titleOf func(*Page) string) {
		b.WriteString("\n## " + title + "\n\n")
		for _, p := range pages {
			b.WriteString("- [" + titleOf(p) + "](" + s.mdPath(p) + "): " + p.Summary + "\n")
		}
	}
	var start, mcp []*Page
	for _, p := range s.Guides {
		if p.Section == "start" {
			start = append(start, p)
		} else {
			mcp = append(mcp, p)
		}
	}
	nav := func(p *Page) string { return p.NavTitle }
	section(l.T("group.start"), start, nav)
	section(l.T("group.mcp"), mcp, nav)
	var ref []*Page
	ref = append(ref, s.Index)
	for _, g := range s.Groups {
		ref = append(ref, g.Pages...)
	}
	section(l.T("group.ref"), ref, func(p *Page) string {
		if p.Cmd == nil {
			return p.NavTitle
		}
		return p.Cmd.Name
	})
	return b.String()
}

// LLMsFull joins every page's Markdown twin in navigation order, each after its source path.
func (s *Site) LLMsFull() string {
	l := s.Lang
	var b strings.Builder
	b.WriteString("# " + l.T("full.title") + "\n\n> " + l.T("full.summary") + "\n")
	for _, p := range s.Pages {
		b.WriteString("\n---\n" + l.T("source") + ": " + s.mdPath(p) + "\n\n")
		b.WriteString(twin(p.MD, l))
	}
	return b.String()
}
