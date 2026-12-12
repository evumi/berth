package edge

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"html"
	"html/template"
	"io"
	"maps"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const (
	maxPreviewBytes   = 256 << 10
	maxPreviewRows    = 200
	maxPreviewColumns = 32
	maxPreviewCell    = 4096
)

type documentHeading struct {
	ID, Title string
	Level     int
}

// Bind each automatic preview to the same passive type when its original
// file is downloaded. CSV and TSV otherwise depend on the node's MIME DB.
func artifactSource(name string) (kind, contentType string) {
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".markdown":
		return "markdown", "text/markdown; charset=utf-8"
	case ".csv":
		return "csv", "text/csv; charset=utf-8"
	case ".tsv":
		return "tsv", "text/tab-separated-values; charset=utf-8"
	case ".json":
		return "json", "application/json; charset=utf-8"
	case ".svg":
		return "image", "image/svg+xml"
	}
	return "", ""
}

// Goldmark's default renderer escapes text and code. Override every kind that
// can include raw HTML or a user-provided URL, including autolinks.
var markdown = goldmark.New(goldmark.WithRendererOptions(renderer.WithNodeRenderers(util.Prioritized(safeMarkdown{}, 100))))

type safeMarkdown struct{}

func (safeMarkdown) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	for _, kind := range []ast.NodeKind{ast.KindHTMLBlock, ast.KindRawHTML, ast.KindAutoLink, ast.KindLink, ast.KindImage} {
		reg.Register(kind, renderSafeNode)
	}
}

func renderSafeNode(w util.BufWriter, source []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	switch node := n.(type) {
	case *ast.Link:
		// No implicit navigation to local API endpoints, data URLs or
		// tenant-supplied protocol handlers.
		raw := string(node.Destination)
		u, err := url.Parse(raw)
		if err == nil && u.Hostname() != "" && u.User == nil && (u.Scheme == "https" || u.Scheme == "http") {
			if entering {
				_, _ = w.WriteString(`<a rel="noreferrer" href="` + html.EscapeString(u.String()) + `">`)
			} else {
				_, _ = w.WriteString("</a>")
			}
		}
	case *ast.Image:
		// Render the alt text without fetching remote images or trackers.
		return ast.WalkContinue, nil
	case *ast.AutoLink:
		if entering {
			_, _ = w.Write(util.EscapeHTML(node.Label(source)))
		}
	case *ast.RawHTML:
		if entering {
			_, _ = w.Write(util.EscapeHTML(node.Segments.Value(source)))
		}
	case *ast.HTMLBlock:
		if entering {
			_, _ = w.WriteString("<pre>")
			_, _ = w.Write(util.EscapeHTML(node.Lines().Value(source)))
			if node.HasClosure() {
				_, _ = w.Write(util.EscapeHTML(node.ClosureLine.Value(source)))
			}
			_, _ = w.WriteString("</pre>")
		}
	}
	return ast.WalkContinue, nil
}

func headingLabel(h *ast.Heading, source []byte) string {
	var title strings.Builder
	_ = ast.Walk(h, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			switch inline := n.(type) {
			case *ast.Text:
				title.Write(inline.Segment.Value(source))
				if inline.SoftLineBreak() {
					title.WriteByte(' ')
				}
			case *ast.AutoLink:
				title.Write(inline.Label(source))
			}
		}
		return ast.WalkContinue, nil
	})
	return strings.TrimSpace(html.UnescapeString(title.String()))
}

func (p *staticPage) renderDocument(source []byte) {
	doc := markdown.Parser().Parse(text.NewReader(source))
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		h, ok := n.(*ast.Heading)
		if !ok || !entering {
			return ast.WalkContinue, nil
		}
		if len(p.Headings) == maxPreviewRows {
			return ast.WalkStop, nil
		}
		if label := headingLabel(h, source); label != "" {
			id := "section-" + strconv.Itoa(len(p.Headings)+1)
			h.SetAttributeString("id", []byte(id))
			p.Headings = append(p.Headings, documentHeading{ID: id, Title: label, Level: h.Level})
		}
		return ast.WalkSkipChildren, nil
	})
	var out bytes.Buffer
	if err := markdown.Renderer().Render(&out, source, doc); err != nil {
		p.Text = string(source)
		return
	}
	// Only the renderer above can produce this trusted fragment. It has
	// neither raw HTML nor attributes from the Markdown source enabled.
	p.Document = template.HTML(out.String())
}

type staticDataTable struct {
	Header []string
	Rows   [][]string
}

func (p *staticPage) cell(value string) string {
	if len(value) > maxPreviewCell {
		p.Truncated = true
		return strings.ToValidUTF8(value[:maxPreviewCell], "") + "…"
	}
	return value
}

func (p *staticPage) readCSV(source []byte, separator rune) {
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(source, []byte("\xef\xbb\xbf"))))
	r.Comma = separator
	r.FieldsPerRecord = -1
	var table staticDataTable
	for {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if len(table.Rows) >= maxPreviewRows {
			p.Truncated = true
			break
		}
		if err != nil {
			if p.Truncated {
				break
			}
			return
		}
		if len(row) > maxPreviewColumns {
			p.Truncated = true
			row = row[:maxPreviewColumns]
		}
		for i, value := range row {
			row[i] = p.cell(value)
		}
		if table.Header == nil {
			table.Header = row
		} else {
			table.Rows = append(table.Rows, row)
		}
	}
	if table.Header != nil {
		p.Table = &table
	}
}

func (p *staticPage) jsonCell(value any) string {
	if s, ok := value.(string); ok {
		return p.cell(s)
	}
	b, _ := json.Marshal(value)
	return p.cell(string(b))
}

func (p *staticPage) readJSON(source []byte) {
	source = bytes.TrimSpace(bytes.TrimPrefix(source, []byte("\xef\xbb\xbf")))
	if len(source) == 0 || (!p.Truncated && !json.Valid(source)) {
		return
	}
	decoder := json.NewDecoder(bytes.NewReader(source))
	decoder.UseNumber()
	start, err := decoder.Token()
	if err != nil || start != json.Delim('[') && start != json.Delim('{') {
		return
	}
	// Decode only complete records when the file exceeds the byte cap.
	// Scalar arrays and objects use the same key/value layout.
	var keys []string
	var values []any
	for decoder.More() {
		if len(values) == maxPreviewRows {
			p.Truncated = true
			break
		}
		key := strconv.Itoa(len(values))
		if start == json.Delim('{') {
			token, err := decoder.Token()
			if err != nil {
				break
			}
			var ok bool
			if key, ok = token.(string); !ok {
				break
			}
		}
		var value any
		if err := decoder.Decode(&value); err != nil {
			break
		}
		keys = append(keys, key)
		values = append(values, value)
	}
	if len(values) == 0 {
		return
	}
	if start == json.Delim('[') && p.readObjects(values) {
		return
	}
	table := &staticDataTable{Header: []string{p.Labels.Key, p.Labels.Value}}
	for i, value := range values {
		table.Rows = append(table.Rows, []string{p.cell(keys[i]), p.jsonCell(value)})
	}
	p.Table = table
}

// Only arrays consisting entirely of objects share column names.
func (p *staticPage) readObjects(values []any) bool {
	keys := map[string]bool{}
	for _, item := range values {
		obj, ok := item.(map[string]any)
		if !ok {
			return false
		}
		for key := range obj {
			keys[key] = true
		}
	}
	if len(keys) == 0 {
		return false
	}
	fields := slices.Sorted(maps.Keys(keys))
	if len(fields) > maxPreviewColumns {
		fields = fields[:maxPreviewColumns]
		p.Truncated = true
	}
	table := &staticDataTable{}
	for _, field := range fields {
		table.Header = append(table.Header, p.cell(field))
	}
	for _, item := range values {
		row := make([]string, len(fields))
		for i, field := range fields {
			if v, ok := item.(map[string]any)[field]; ok {
				row[i] = p.jsonCell(v)
			}
		}
		table.Rows = append(table.Rows, row)
	}
	p.Table = table
	return true
}
