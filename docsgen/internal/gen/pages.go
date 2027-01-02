package gen

import (
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/evumi/berth/cli/catalog"
	"github.com/evumi/berth/docsgen/content"
)

// Page is one documentation page. MD is the source with directives: the Markdown twin and the
// page data are both made from it.
type Page struct {
	Path     string // under /docs: cli/install, commands, commands/deployment-create
	Title    string // the H1 text
	NavTitle string
	Summary  string // one line, for llms.txt and the page lead
	Section  string // start, mcp, apps, platform or ref
	Group    string // command group, for command pages
	MD       string
	Cmd      *catalog.Command
	doc      *CommandDoc // structured command page data
}

// Group is a command group in navigation order.
type Group struct {
	Name  string
	Use   string
	Pages []*Page
}

// Site is every page of one language.
type Site struct {
	Lang   *Lang
	Pages  []*Page // navigation order: guides, command index, commands
	Guides []*Page
	Index  *Page
	Groups []*Group
}

var guideList = []struct{ path, section string }{
	{"cli/install", "start"}, {"cli/login", "start"}, {"cli/first-deploy", "start"}, {"cli/ci", "start"}, {"cli/action", "start"},
	{"mcp/connect", "mcp"}, {"mcp/authorization", "mcp"}, {"mcp/secrets", "mcp"},
	{"apps/headers", "apps"}, {"apps/services", "apps"}, {"apps/templates", "apps"}, {"apps/static-sites", "apps"}, {"apps/sandboxes", "apps"},
	{"platform/architecture", "platform"}, {"platform/plugins", "platform"}, {"platform/waf", "platform"},
	{"platform/waf-block-ip", "platform"}, {"platform/waf-detection", "platform"}, {"platform/waf-rules", "platform"}, {"platform/waf-attack-mode", "platform"}, {"platform/waf-ssrf", "platform"}, {"platform/waf-app-events", "platform"}, {"platform/waf-api-routes", "platform"}, {"platform/waf-sources", "platform"}, {"platform/waf-timeouts", "platform"}, {"platform/waf-reference", "platform"},
	{"platform/extensions", "platform"}, {"platform/geo-routing", "platform"}, {"platform/otel", "platform"}, {"platform/notifications", "platform"}, {"platform/podman", "platform"}, {"platform/mesh", "platform"}, {"platform/cloud-compute", "platform"}, {"platform/github-runners", "platform"}, {"platform/benchmark", "platform"},
}

// CommandSlug is the URL slug of a catalog command: "deployment create" is
// deployment-create and "whoami" is whoami.
func CommandSlug(name string) string { return strings.ReplaceAll(name, " ", "-") }

// commandPath is the page path of a command, under /docs.
func commandPath(name string) string { return "commands/" + CommandSlug(name) }

// NewSite builds the page set of one language using the automatically resolved release version.
func NewSite(l *Lang) (*Site, error) {
	return NewSiteWithVersion(l, ResolveReleaseVersion(""))
}

// NewSiteWithVersion builds the page set of one language from the guide sources and the catalog,
// substituting placeholder release tags with version when it is a real semver release tag.
func NewSiteWithVersion(l *Lang, version string) (*Site, error) {
	s := &Site{Lang: l}
	for _, g := range guideList {
		p, err := loadGuide(l, g.path, g.section, version)
		if err != nil {
			return nil, err
		}
		s.Guides = append(s.Guides, p)
		s.Pages = append(s.Pages, p)
	}

	// Groups in table order (everyday groups first), commands alphabetically inside a group.
	uses := map[string]string{}
	for _, g := range catalog.Groups() {
		uses[g.Name] = g.Use
	}
	byGroup := map[string]*Group{}
	for _, c := range catalog.All() {
		g := byGroup[c.Group]
		if g == nil {
			g = &Group{Name: c.Group, Use: uses[c.Group]}
			byGroup[c.Group] = g
			s.Groups = append(s.Groups, g)
		}
		p, err := commandPage(l, c)
		if err != nil {
			return nil, err
		}
		g.Pages = append(g.Pages, p)
	}
	for _, g := range s.Groups {
		sort.SliceStable(g.Pages, func(i, j int) bool { return g.Pages[i].Cmd.Name < g.Pages[j].Cmd.Name })
	}
	s.Index = indexPage(l, s.Groups)
	s.Pages = append(s.Pages, s.Index)
	for _, g := range s.Groups {
		s.Pages = append(s.Pages, g.Pages...)
	}
	return s, nil
}

// frontMatter reads the "key: value" lines between two "---" lines.
func frontMatter(src string) (map[string]string, string) {
	meta := map[string]string{}
	rest, ok := strings.CutPrefix(src, "---\n")
	if !ok {
		return meta, src
	}
	head, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		return meta, src
	}
	for _, line := range strings.Split(head, "\n") {
		if k, v, ok := strings.Cut(line, ": "); ok {
			meta[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return meta, body
}

func firstHeading(md string) string {
	for _, line := range strings.Split(md, "\n") {
		if t, ok := strings.CutPrefix(line, "# "); ok {
			return strings.TrimSpace(t)
		}
	}
	return ""
}

func loadGuide(l *Lang, path, section, version string) (*Page, error) {
	raw, err := fs.ReadFile(content.FS, l.Code+"/"+path+".md")
	if err != nil {
		return nil, fmt.Errorf("guide %s (%s): %w", path, l.Code, err)
	}
	meta, body := frontMatter(string(raw))
	if meta["nav"] == "" || meta["summary"] == "" {
		return nil, fmt.Errorf("guide %s (%s): front matter needs nav and summary", path, l.Code)
	}
	body = applyReleaseVersion(body, version)
	title := firstHeading(body)
	if title == "" {
		return nil, fmt.Errorf("guide %s (%s): no H1", path, l.Code)
	}
	return &Page{Path: path, Title: title, NavTitle: meta["nav"], Summary: meta["summary"], Section: section, MD: strings.TrimSpace(body) + "\n"}, nil
}

// loadExtra reads the optional hand-written section appended to a command page.
func loadExtra(l *Lang, slug string) (string, error) {
	raw, err := fs.ReadFile(content.FS, l.Code+"/cli/extra/"+slug+".md")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(raw)) + "\n", nil
}

// splitLead cuts a page source after its H1 and the paragraph that follows it. It returns the
// paragraph and everything after it.
func splitLead(md string) (lead, rest string) {
	lines := strings.Split(md, "\n")
	i := 0
	for i < len(lines) && !strings.HasPrefix(lines[i], "# ") {
		i++
	}
	i++
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	start := i
	for i < len(lines) && strings.TrimSpace(lines[i]) != "" {
		i++
	}
	return strings.Join(lines[start:i], " "), strings.Join(lines[i:], "\n")
}
