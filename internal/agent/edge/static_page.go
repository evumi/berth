package edge

import (
	"cmp"
	_ "embed"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/staticbundle"
)

//go:embed static_page.html
var staticPageSource string

var staticPageTemplate = template.Must(template.New("static").Parse(staticPageSource))

type staticPageLabels struct {
	Lang, Waiting, Refresh, Download, Truncated   string
	Name, Size, Type, Parent, Previous, Next      string
	Contents, Key, Value, Gallery, Close, Enlarge string
}

var staticLocales = map[string]staticPageLabels{
	"en": {"en", "Waiting for the first publish", "This page will refresh when the site goes live.", "Download", "Download the file to see all content.", "Name", "Size", "Type", "Parent directory", "Previous", "Next", "Contents", "Key", "Value", "Gallery", "Close", "Enlarge"},
	"zh": {"zh", "等待首次发布", "站点上线后，此页面会自动刷新。", "下载", "下载文件以查看完整内容。", "名称", "大小", "类型", "上级目录", "上一页", "下一页", "目录", "键", "值", "画廊", "关闭", "放大查看"},
	"ja": {"ja", "初回公開を待っています", "サイトが公開されると自動的に更新されます。", "ダウンロード", "すべての内容を確認するにはファイルをダウンロードしてください。", "名前", "サイズ", "種類", "親ディレクトリ", "前へ", "次へ", "目次", "キー", "値", "ギャラリー", "閉じる", "拡大表示"},
	"es": {"es", "En espera de la primera publicación", "La página se actualizará cuando se publique el sitio.", "Descargar", "Descarga el archivo para ver todo el contenido.", "Nombre", "Tamaño", "Tipo", "Directorio superior", "Anterior", "Siguiente", "Índice", "Clave", "Valor", "Galería", "Cerrar", "Ampliar"},
}

type staticPage struct {
	Labels                         staticPageLabels
	Nonce, Site, Directory, Parent string
	Waiting, Truncated             bool
	Viewer                         *staticRow
	Analytics                      *analyticsSnippet
	Description                    string
	Gallery                        bool
	Document                       template.HTML
	Headings                       []documentHeading
	Table                          *staticDataTable
	Text                           string
	Rows                           []staticRow
	Columns                        []staticColumn
	Previous, Next                 string
}

type staticRow struct {
	Name, Path, Type, Kind string
	Size                   int64
}

type staticColumn struct {
	Title, URL, Order string
}

func (s *Server) serveStaticPage(w http.ResponseWriter, r *http.Request, e *hostEntry, rid string, p staticPage) {
	p.Site = cmp.Or(e.cfg.GetStatic().GetTitle(), e.static.serviceName)
	p.Description = e.cfg.GetStatic().GetDescription()
	if p.Site == "" {
		p.Site = hostOnly(r.Host)
	}
	p.Nonce = randomB64(18)
	if p.Labels.Lang == "" {
		p.Labels = pageLabels(r)
	}
	// Keep the provider's URLs on the edge. The template owns its script tags,
	// so it can bind the tracker to the page nonce without a second injection pass.
	if !p.Waiting && e.analytics != nil {
		p.Analytics = &analyticsSnippet{ScriptURL: artifactAnalyticsScriptPath, DataDomain: e.analytics.DataDomain, DataAPI: artifactAnalyticsEventPath}
	}
	// Generated pages never inherit site _headers or injected toolbar scripts.
	csp := "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'; style-src 'nonce-" + p.Nonce + "'"
	if p.Waiting || p.Analytics != nil {
		csp += "; connect-src 'self'"
	}
	if p.Waiting || p.Gallery || p.Analytics != nil {
		csp += "; script-src 'nonce-" + p.Nonce + "'"
	}
	if !p.Waiting {
		csp += "; img-src 'self'; media-src 'self'"
		if p.Viewer != nil && p.Viewer.Kind == "pdf" {
			csp += "; frame-src 'self'"
		}
	}
	h := make(http.Header)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Language", p.Labels.Lang)
	if !s.inspectStaticWAFResponse(w, r, e, rid, http.StatusOK, h) {
		return
	}
	copyHeaders(w.Header(), h)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		if err := staticPageTemplate.Execute(w, p); err == nil && p.Analytics != nil {
			s.analytics.add(hostKey(r), OutcomeInjected)
		}
	}
}

func pageLabels(r *http.Request) staticPageLabels { return acceptedLanguage(r, staticLocales) }

// acceptedLanguage picks the first language the browser lists that the table has, or English.
func acceptedLanguage[T any](r *http.Request, table map[string]T) T {
	for pref := range strings.SplitSeq(r.Header.Get("Accept-Language"), ",") {
		lang, _, _ := strings.Cut(strings.TrimSpace(pref), ";")
		base, _, _ := strings.Cut(lang, "-")
		if v, ok := table[strings.ToLower(base)]; ok {
			return v
		}
	}
	return table["en"]
}

func staticURL(name string) string {
	return (&url.URL{Path: "/" + name}).EscapedPath()
}

// Escape only the visible page of a large directory.
func (row staticRow) URL() string { return staticURL(row.Path) }

func staticFileRow(name, rel string, meta staticbundle.FileMeta) staticRow {
	mime, _, _ := strings.Cut(meta.ContentType, ";")
	row := staticRow{Name: rel, Path: name, Type: mime, Size: meta.Size}
	if kind, ct := artifactSource(name); kind != "" {
		row.Kind = kind
		row.Type, _, _ = strings.Cut(ct, ";")
		return row
	}
	switch {
	case strings.HasPrefix(mime, "image/"):
		row.Kind = "image"
	case strings.HasPrefix(mime, "audio/"):
		row.Kind = "audio"
	case strings.HasPrefix(mime, "video/"):
		row.Kind = "video"
	case mime == "application/pdf":
		row.Kind = "pdf"
	case mime == "text/plain", mime == "text/markdown", mime == "application/json":
		row.Kind = "text"
	}
	return row
}

func (sh *staticHost) directoryPage(bundle *staticbundle.Bundle, reqPath string, r *http.Request) (staticPage, bool) {
	var p staticPage
	prefix := strings.TrimPrefix(reqPath, "/")
	if prefix != "" {
		prefix = strings.TrimSuffix(prefix, "/") + "/"
		if _, found := bundle.Lookup(prefix + "index.html"); found {
			return p, false
		}
	}
	files := bundle.Manifest().Files
	if len(files) == 1 {
		for name, meta := range files {
			if !strings.HasPrefix(name, prefix) {
				return p, false
			}
			row := staticFileRow(name, strings.TrimPrefix(name, prefix), meta)
			if kind, _ := artifactSource(name); !sh.autoViewer && (kind == "" || sh.artifactKind == "site") {
				break
			}
			switch row.Kind {
			case "text", "markdown", "json", "csv", "tsv":
				entry, ok := bundle.Lookup(name)
				if !ok {
					return p, false
				}
				data, err := io.ReadAll(io.LimitReader(entry.RawReader(), maxPreviewBytes))
				if err != nil {
					return p, false
				}
				p.Labels, p.Truncated = pageLabels(r), meta.Size > maxPreviewBytes
				switch row.Kind {
				case "markdown":
					p.renderDocument(data)
				case "json":
					p.readJSON(data)
				case "csv":
					p.readCSV(data, ',')
				case "tsv":
					p.readCSV(data, '\t')
				}
				if p.Table == nil && p.Document == "" {
					p.Text = strings.ToValidUTF8(string(data), "�")
				}
			}
			if row.Kind != "" {
				p.Viewer = &row
				return p, true
			}
		}
	}
	if !sh.directoryListing && !sh.autoViewer {
		return p, false
	}

	p.Directory = "/" + prefix
	if prefix != "" {
		parent := path.Dir(strings.TrimSuffix(prefix, "/"))
		p.Parent = "/"
		if parent != "." {
			p.Parent = staticURL(parent + "/")
		}
	}
	// Media-only trees can show one paginated gallery, including images
	// nested below a common directory. Mixed directories keep their list.
	if len(files) > 1 {
		for name, meta := range files {
			rel, ok := strings.CutPrefix(name, prefix)
			if !ok {
				continue
			}
			row := staticFileRow(name, rel, meta)
			if row.Kind != "image" {
				p.Rows = nil
				break
			}
			p.Rows = append(p.Rows, row)
		}
		if len(p.Rows) >= 2 {
			p.Gallery = true
			p.sortAndPage(r)
			return p, true
		}
		p.Rows = nil
	}
	if !sh.directoryListing {
		return p, false
	}
	folders := make(map[string]bool)
	for name, meta := range files {
		rel, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		if folder, _, nested := strings.Cut(rel, "/"); nested {
			if !folders[folder] {
				folders[folder] = true
				p.Rows = append(p.Rows, staticRow{Name: folder + "/", Path: prefix + folder + "/", Kind: "folder"})
			}
		} else {
			p.Rows = append(p.Rows, staticFileRow(name, rel, meta))
		}
	}
	if len(p.Rows) == 0 {
		return p, false
	}
	p.sortAndPage(r)
	return p, true
}

func (p *staticPage) sortAndPage(r *http.Request) {
	q := r.URL.Query()
	key, desc := q.Get("sort"), q.Get("desc") == "1"
	if key != "size" && key != "type" {
		key = "name"
	}
	p.Labels = pageLabels(r)
	titles := []string{p.Labels.Name, p.Labels.Type, p.Labels.Size}
	for i, field := range []string{"name", "type", "size"} {
		col := staticColumn{Title: titles[i], URL: "?sort=" + field, Order: "none"}
		if key == field {
			if desc {
				col.Order = "descending"
			} else {
				col.Order = "ascending"
				col.URL += "&desc=1"
			}
		}
		p.Columns = append(p.Columns, col)
	}
	slices.SortFunc(p.Rows, func(a, b staticRow) int {
		if desc {
			a, b = b, a
		}
		nameOrder := strings.Compare(a.Name, b.Name)
		switch key {
		case "size":
			return cmp.Or(cmp.Compare(a.Size, b.Size), nameOrder)
		case "type":
			return cmp.Or(strings.Compare(a.Type, b.Type), nameOrder)
		default:
			return nameOrder
		}
	})
	const pageSize = 100
	page, _ := strconv.Atoi(q.Get("page"))
	page = min(max(page, 1), (len(p.Rows)+pageSize-1)/pageSize)
	href := "?sort=" + key
	if desc {
		href += "&desc=1"
	}
	if page > 1 {
		p.Previous = href + "&page=" + strconv.Itoa(page-1)
	}
	if page*pageSize < len(p.Rows) {
		p.Next = href + "&page=" + strconv.Itoa(page+1)
	}
	p.Rows = p.Rows[(page-1)*pageSize : min(len(p.Rows), page*pageSize)]
}
