package gen

import (
	"bytes"
	"html"
	"regexp"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

var engine = goldmark.New(
	goldmark.WithExtensions(extension.Table),
	goldmark.WithParserOptions(parser.WithAttribute()),
)

// Heading is a level-2 heading, for the "On this page" list.
type Heading struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// Segment is a piece of a page body. The web app renders "html" as prose, "code" with its own
// code block (highlight and copy button) and "tabs" with its segmented control, so the pages
// reuse the app's components instead of carrying markup for them.
type Segment struct {
	Kind  string `json:"kind"` // html, code, tabs
	HTML  string `json:"html,omitempty"`
	Lang  string `json:"lang,omitempty"`
	Code  string `json:"code,omitempty"`
	Label string `json:"label,omitempty"`
	Tabs  []Tab  `json:"tabs,omitempty"`
}

// Tab is one named pane of a tabs segment.
type Tab struct {
	Name string    `json:"name"`
	Body []Segment `json:"body"`
}

// Sources are Markdown with one directive block that only the page view acts on:
//
//	:::tabs LABEL      "### Name" sections shown as tabs
//
// It closes with ":::". The Markdown twin drops the directive lines and keeps the content.
type block struct {
	kind  string // md, tabs
	label string
	text  string
}

func splitBlocks(src string) []block {
	var out []block
	var cur []string
	kind, label := "md", ""
	flush := func() {
		if len(cur) > 0 {
			out = append(out, block{kind, label, strings.Join(cur, "\n")})
		}
		cur = nil
	}
	fenced := false
	for _, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(line, "```") {
			fenced = !fenced
		}
		switch {
		case fenced || kind == "md" && !strings.HasPrefix(line, ":::"):
			cur = append(cur, line)
		case kind == "md" && strings.HasPrefix(line, ":::tabs"):
			flush()
			kind = "tabs"
			label = strings.TrimSpace(strings.TrimPrefix(line, ":::tabs"))
		case kind != "md" && line == ":::":
			flush()
			kind, label = "md", ""
		default:
			cur = append(cur, line)
		}
	}
	flush()
	return out
}

var (
	headingAttr = regexp.MustCompile(`(?m)^(#{1,6} .*?)[ \t]*\{#[\w-]+\}[ \t]*$`)
	blankRuns   = regexp.MustCompile(`\n{3,}`)
	// A root-relative link into the docs: /docs/cli/install, optionally with a fragment.
	docsURL = regexp.MustCompile(`\]\((/docs(?:/[^)\s#]*)?)(#[^)\s]*)?\)`)
)

// twin turns a page source into its Markdown twin: no directives, no heading ids, links to the
// other twins. Links stay root-relative: each panel serves them from its own domain.
func twin(src string, l *Lang) string {
	var keep []string
	for _, line := range strings.Split(src, "\n") {
		if line == ":::meta" || line == ":::" || strings.HasPrefix(line, ":::tabs") {
			continue
		}
		keep = append(keep, line)
	}
	s := strings.Join(keep, "\n")
	s = headingAttr.ReplaceAllString(s, "$1")
	s = docsURL.ReplaceAllStringFunc(s, func(m string) string {
		sub := docsURL.FindStringSubmatch(m)
		path := strings.TrimPrefix(sub[1], "/docs")
		return "](/docs/" + l.Prefix + strings.TrimPrefix(path, "/") + ".md" + sub[2] + ")"
	})
	s = blankRuns.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s) + "\n"
}

// renderMD renders plain Markdown and returns its level-2 headings.
func renderMD(src string) (string, []Heading) {
	b := []byte(src)
	doc := engine.Parser().Parse(text.NewReader(b))
	var heads []Heading
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if h, ok := n.(*ast.Heading); ok && entering && h.Level == 2 {
			id, _ := h.AttributeString("id")
			idb, _ := id.([]byte)
			heads = append(heads, Heading{ID: string(idb), Text: headingText(h, b)})
		}
		return ast.WalkContinue, nil
	})
	var buf bytes.Buffer
	if err := engine.Renderer().Render(&buf, b, doc); err != nil {
		// A bytes.Buffer never fails; a renderer error is a programming bug.
		panic(err)
	}
	out := buf.String()
	out = strings.ReplaceAll(out, "<table>", `<div class="docs-scroll" role="region" tabindex="0"><table>`)
	out = strings.ReplaceAll(out, "</table>", "</table></div>")
	return out, heads
}

func headingText(h *ast.Heading, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(h, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if t, ok := n.(*ast.Text); ok && entering {
			b.Write(t.Segment.Value(src))
		}
		return ast.WalkContinue, nil
	})
	return strings.TrimSpace(b.String())
}

// inlineMD renders one line of Markdown without its paragraph wrapper.
func inlineMD(s string) string {
	var buf bytes.Buffer
	if err := engine.Convert([]byte(s), &buf); err != nil {
		return html.EscapeString(s)
	}
	out := strings.TrimSpace(buf.String())
	out = strings.TrimPrefix(out, "<p>")
	return strings.TrimSuffix(out, "</p>")
}

// splitFences cuts Markdown at fenced code blocks that start in the first column.
func splitFences(src string) []Segment {
	var out []Segment
	var prose []string
	flushProse := func() {
		if strings.TrimSpace(strings.Join(prose, "\n")) != "" {
			out = append(out, Segment{Kind: "md", HTML: strings.Join(prose, "\n")})
		}
		prose = nil
	}
	lines := strings.Split(src, "\n")
	for i := 0; i < len(lines); i++ {
		info, ok := strings.CutPrefix(lines[i], "```")
		if !ok {
			prose = append(prose, lines[i])
			continue
		}
		flushProse()
		var code []string
		for i++; i < len(lines) && !strings.HasPrefix(lines[i], "```"); i++ {
			code = append(code, lines[i])
		}
		out = append(out, Segment{Kind: "code", Lang: strings.TrimSpace(info), Code: strings.Join(code, "\n")})
	}
	flushProse()
	return out
}

// renderSegments renders a whole source: prose, code blocks and tab groups.
func renderSegments(src string) ([]Segment, []Heading) {
	var out []Segment
	var heads []Heading
	for _, b := range splitBlocks(src) {
		if b.kind == "tabs" {
			out = append(out, renderTabs(b))
			continue
		}
		for _, s := range splitFences(b.text) {
			if s.Kind == "md" {
				h, hs := renderMD(s.HTML)
				s = Segment{Kind: "html", HTML: h}
				heads = append(heads, hs...)
			}
			out = append(out, s)
		}
	}
	return out, heads
}

func renderTabs(b block) Segment {
	seg := Segment{Kind: "tabs", Label: b.label}
	var bodies []string
	for _, line := range strings.Split(b.text, "\n") {
		if name, ok := strings.CutPrefix(line, "### "); ok {
			seg.Tabs = append(seg.Tabs, Tab{Name: strings.TrimSpace(name)})
			bodies = append(bodies, "")
			continue
		}
		if n := len(bodies); n > 0 {
			bodies[n-1] += line + "\n"
		}
	}
	for i := range seg.Tabs {
		seg.Tabs[i].Body, _ = renderSegments(strings.TrimSpace(bodies[i]))
	}
	return seg
}
