package gen

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/cli/catalog"
)

var (
	buildOnce sync.Once
	buildDir  string
	buildErr  error
)

// built generates the data once for all tests in this package.
func built(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		buildDir, buildErr = os.MkdirTemp("", "docsgen-test-*")
		if buildErr == nil {
			buildErr = Build(context.Background(), Options{Out: buildDir})
		}
	})
	if buildErr != nil {
		t.Fatalf("build: %v", buildErr)
	}
	return buildDir
}

func TestMain(m *testing.M) {
	code := m.Run()
	if buildDir != "" {
		os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

func walk(t *testing.T, root string, fn func(rel string, data []byte)) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fn(filepath.ToSlash(rel), data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func exists(root, rel string) bool {
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(rel, "/"))))
	return err == nil
}

func readJSON(t *testing.T, root, rel string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
}

func TestEveryCommandHasTwinAndData(t *testing.T) {
	out := built(t)
	var idx struct {
		Total  int `json:"total"`
		Groups []struct {
			Name     string           `json:"name"`
			Commands []map[string]any `json:"commands"`
		} `json:"groups"`
	}
	readJSON(t, out, "docs/commands.json", &idx)
	if idx.Total != len(catalog.All()) {
		t.Errorf("commands.json total = %d, want %d", idx.Total, len(catalog.All()))
	}
	listed := map[string]map[string]any{}
	n := 0
	for _, g := range idx.Groups {
		for _, c := range g.Commands {
			listed[c["name"].(string)] = c
			n++
		}
	}
	if n != idx.Total {
		t.Errorf("commands.json lists %d commands, total says %d", n, idx.Total)
	}
	for _, c := range catalog.All() {
		e, ok := listed[c.Name]
		if !ok {
			t.Errorf("commands.json lacks %q", c.Name)
			continue
		}
		// The landing page reads these fields: a rename breaks it.
		for _, f := range []string{"name", "slug", "use", "method", "path", "scope", "readOnly", "mcpTool"} {
			if _, ok := e[f]; !ok {
				t.Errorf("%s: commands.json entry lacks %q", c.Name, f)
			}
		}
		if e["path"] != "/api/v1"+c.Path || e["method"] != c.Method || e["scope"] != c.Scope || e["slug"] != CommandSlug(c.Name) {
			t.Errorf("%s: commands.json entry %v does not match the catalog", c.Name, e)
		}
		slug := CommandSlug(c.Name)
		for _, l := range Languages() {
			for _, rel := range []string{"docs/" + l.Prefix + "commands/" + slug + ".md", "docs/data/" + l.Code + "/commands/" + slug + ".json"} {
				if !exists(out, rel) {
					t.Errorf("%s: missing %s", c.Name, rel)
				}
			}
		}
	}
	for _, name := range []string{"llms.txt", "llms-full.txt", "docs/commands.md", "docs/zh/commands.md"} {
		if !exists(out, name) {
			t.Errorf("missing %s", name)
		}
	}
}

func TestCommandSlugsAreUnique(t *testing.T) {
	seen := map[string]string{}
	for _, c := range catalog.All() {
		s := CommandSlug(c.Name)
		if other, dup := seen[s]; dup {
			t.Errorf("%q and %q share the slug %s", c.Name, other, s)
		}
		seen[s] = c.Name
		if strings.Contains(s, " ") || strings.Contains(s, ".") {
			t.Errorf("%q has a bad slug %q", c.Name, s)
		}
	}
}

func TestMCPToolFieldMatchesAccess(t *testing.T) {
	out := built(t)
	var idx CommandsFile
	readJSON(t, out, "docs/commands.json", &idx)
	got := map[string]string{}
	for _, g := range idx.Groups {
		for _, c := range g.Commands {
			got[c.Name] = c.MCPTool
		}
	}
	for name, want := range map[string]string{
		"whoami": toolRead, "service create": toolWrite, "deployment create": toolDeploy, "logs": toolLogs, "service terminal": "", "variable reveal": "",
	} {
		if got[name] != want {
			t.Errorf("%s: mcpTool = %q, want %q", name, got[name], want)
		}
	}
}

func TestLLMsLinksPointAtGeneratedMarkdown(t *testing.T) {
	out := built(t)
	data, err := os.ReadFile(filepath.Join(out, "llms.txt"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.HasPrefix(text, "# Berth\n\n> ") {
		t.Error("llms.txt must start with an H1 and a blockquote summary")
	}
	if !strings.Contains(text, "root-relative") {
		t.Error("llms.txt must say its links are root-relative")
	}
	links := regexp.MustCompile(`\]\(([^)]+)\)`).FindAllStringSubmatch(text, -1)
	if len(links) < len(catalog.All()) {
		t.Errorf("llms.txt lists %d links, want at least %d", len(links), len(catalog.All()))
	}
	for _, m := range links {
		u := m[1]
		if !strings.HasPrefix(u, "/docs/") || !strings.HasSuffix(u, ".md") {
			t.Errorf("llms.txt link %q is not a root-relative .md path", u)
			continue
		}
		if !exists(out, u) {
			t.Errorf("llms.txt link %q has no generated file", u)
		}
	}
	if strings.Contains(text, "](http") {
		t.Error("llms.txt must not carry an absolute URL")
	}
}

func TestTwinLinksResolve(t *testing.T) {
	out := built(t)
	link := regexp.MustCompile(`\]\((/docs/[^)\s#]*)(?:#[^)\s]*)?\)`)
	walk(t, out, func(rel string, data []byte) {
		if !strings.HasSuffix(rel, ".md") && rel != "llms-full.txt" {
			return
		}
		for _, m := range link.FindAllStringSubmatch(string(data), -1) {
			if !strings.HasSuffix(m[1], ".md") || !exists(out, m[1]) {
				t.Errorf("%s: link %q does not resolve to a twin", rel, m[1])
			}
		}
	})
}

func TestBannedPhrasesAbsent(t *testing.T) {
	out := built(t)
	banned := []string{"for ai", "ai-friendly", "ai friendly", "ai-ready", "ai-powered", "给 ai", "给ai", "ai 友好", "ai友好", "面向 ai"}
	htmlLink := regexp.MustCompile(`(?i)(?:\]\(|href=["']|src=["'])[^)\s"']*\.html\b`)
	walk(t, out, func(rel string, data []byte) {
		low := strings.ToLower(string(data))
		for _, b := range banned {
			if strings.Contains(low, b) {
				t.Errorf("%s contains %q", rel, b)
			}
		}
		if m := htmlLink.FindString(string(data)); m != "" {
			t.Errorf("%s contains an HTML link %q", rel, m)
		}
	})
}

func TestLanguagesHaveTheSameFiles(t *testing.T) {
	out := built(t)
	en, zh := map[string]bool{}, map[string]bool{}
	walk(t, out, func(rel string, _ []byte) {
		switch {
		case strings.HasPrefix(rel, "docs/zh/"):
			zh[strings.TrimPrefix(rel, "docs/zh/")] = true
		case strings.HasPrefix(rel, "docs/data/zh/"):
			zh["data/"+strings.TrimPrefix(rel, "docs/data/zh/")] = true
		case strings.HasPrefix(rel, "docs/data/en/"):
			en["data/"+strings.TrimPrefix(rel, "docs/data/en/")] = true
		case strings.HasPrefix(rel, "docs/") && rel != "docs/commands.json":
			en[strings.TrimPrefix(rel, "docs/")] = true
		}
	})
	delete(en, "data/guides.json")
	for p := range en {
		if strings.HasPrefix(p, "data/") {
			if !zh[p] {
				t.Errorf("zh is missing %s", p)
			}
			continue
		}
		if !zh[p] {
			t.Errorf("zh is missing %s", p)
		}
	}
	for p := range zh {
		if !slices.Contains(keys(en), p) && p != "data/guides.json" {
			t.Errorf("en is missing %s", p)
		}
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestGuidesHaveTheSameSetInEveryLanguage(t *testing.T) {
	out := built(t)
	var en, zh GuidesFile
	readJSON(t, out, "docs/data/en/guides.json", &en)
	readJSON(t, out, "docs/data/zh/guides.json", &zh)
	if len(en.Guides) != len(guideList) || len(zh.Guides) != len(guideList) {
		t.Fatalf("guides: en %d, zh %d, want %d", len(en.Guides), len(zh.Guides), len(guideList))
	}
	for i, g := range en.Guides {
		if zh.Guides[i].Path != g.Path {
			t.Errorf("guide %d: en %s, zh %s", i, g.Path, zh.Guides[i].Path)
		}
		if g.Lead == "" || len(g.Body) == 0 || len(g.TOC) == 0 {
			t.Errorf("%s: a guide needs a lead, a body and headings", g.Path)
		}
	}
}

func TestUIStringsExistInEveryLanguage(t *testing.T) {
	for k := range langEN.text {
		if _, ok := langZH.text[k]; !ok {
			t.Errorf("zh lacks UI string %q", k)
		}
	}
	for k := range langZH.text {
		if _, ok := langEN.text[k]; !ok {
			t.Errorf("en lacks UI string %q", k)
		}
	}
}

func TestPagesNeverShowMissingStrings(t *testing.T) {
	out := built(t)
	missing := regexp.MustCompile(`(^|[^\w])!(mcp|meta|where|effect|p)\.\w+`)
	walk(t, out, func(rel string, data []byte) {
		if strings.Contains(string(data), "%!") || missing.Match(data) {
			t.Errorf("%s has an unformatted or missing string", rel)
		}
	})
}

func TestMarkdownTwinHasNoChrome(t *testing.T) {
	out := built(t)
	walk(t, out, func(rel string, data []byte) {
		if !strings.HasSuffix(rel, ".md") {
			return
		}
		s := string(data)
		if strings.Contains(s, ":::") || strings.Contains(s, "<div") || regexp.MustCompile(`\{#[\w-]+\}`).MatchString(s) {
			t.Errorf("%s leaks page markup", rel)
		}
		if !strings.HasPrefix(s, "# ") {
			t.Errorf("%s does not start with an H1", rel)
		}
	})
}

func TestTwin(t *testing.T) {
	src := "# T {#t}\n\nLead.\n\n:::meta\n- Route: `GET /x`\n:::\n\n## Usage {#usage}\n\n:::tabs Pick\n### A\n\nSee [x](/docs/commands/x#f), [guide](/docs/cli/install) and [llms](/llms.txt).\n:::\n"
	got := twin(src, langZH)
	want := "# T\n\nLead.\n\n- Route: `GET /x`\n\n## Usage\n\n### A\n\nSee [x](/docs/zh/commands/x.md#f), [guide](/docs/zh/cli/install.md) and [llms](/llms.txt).\n"
	if got != want {
		t.Errorf("twin:\n%q\nwant:\n%q", got, want)
	}
	if got := twin("[all](/docs/commands)\n", langEN); got != "[all](/docs/commands.md)\n" {
		t.Errorf("en twin = %q", got)
	}
}

func TestRenderSegments(t *testing.T) {
	src := "Intro with `code`.\n\n## Head {#h}\n\n```bash\nberth x\n```\n\n:::tabs Pick\n### A\n\nText.\n\n```json\n{}\n```\n### B\n\nOther.\n:::\n\n| a | b |\n|---|---|\n| 1 | 2 |\n"
	segs, heads := renderSegments(src)
	var kinds []string
	for _, s := range segs {
		kinds = append(kinds, s.Kind)
	}
	if want := []string{"html", "code", "tabs", "html"}; !slices.Equal(kinds, want) {
		t.Fatalf("kinds = %v, want %v", kinds, want)
	}
	if len(heads) != 1 || heads[0].ID != "h" || heads[0].Text != "Head" {
		t.Errorf("headings = %+v", heads)
	}
	if segs[1].Lang != "bash" || segs[1].Code != "berth x" {
		t.Errorf("code segment = %+v", segs[1])
	}
	tabs := segs[2]
	if tabs.Label != "Pick" || len(tabs.Tabs) != 2 || tabs.Tabs[0].Name != "A" || len(tabs.Tabs[0].Body) != 2 || tabs.Tabs[0].Body[1].Kind != "code" {
		t.Errorf("tabs segment = %+v", tabs)
	}
	if !strings.Contains(segs[3].HTML, `class="docs-scroll"`) {
		t.Error("tables must scroll inside their own box")
	}
}

func TestMCPAccess(t *testing.T) {
	tests := []struct {
		cmd      string
		tool, na string
		hidden   bool
	}{
		{"whoami", toolRead, "", false},
		{"service get", toolRead, "", false},
		{"service create", toolWrite, "", false},
		{"deployment create", toolDeploy, "", false},
		{"deployment rollback", toolDeploy, "", false},
		{"logs", toolLogs, "", false},
		{"deployment watch", "", "mcp.na.stream", false},
		{"service terminal", "", "mcp.na.term", false},
		{"variable reveal", "", "mcp.na.secret", false},
		{"storage presign", "", "mcp.na.secret", false},
		{"storage upload", "", "mcp.na.binary", false},
		{"node list", toolRead, "", true},
		{"database query", toolWrite, "", true},
	}
	for _, tc := range tests {
		c, ok := catalog.Lookup(tc.cmd)
		if !ok {
			t.Fatalf("catalog has no %q", tc.cmd)
		}
		a := accessFor(c)
		if a.Tool != tc.tool || a.NA != tc.na || a.Hidden != tc.hidden {
			t.Errorf("%s: got tool=%q na=%q hidden=%v, want %q %q %v", tc.cmd, a.Tool, a.NA, a.Hidden, tc.tool, tc.na, tc.hidden)
		}
	}
	// Every secret-answer command must read as unavailable, whatever else is true of it.
	for _, c := range catalog.All() {
		if c.Secret && accessFor(c).Tool != "" {
			t.Errorf("%s answers with a secret but is offered over MCP", c.Name)
		}
	}
}

func TestUsageExamples(t *testing.T) {
	c, _ := catalog.Lookup("deployment create")
	if got, want := cliExample(c), "berth deployment create --service svc_example --env env_example"; got != want {
		t.Errorf("cli = %q, want %q", got, want)
	}
	if got, want := mcpExample(langEN, c), "```json\n{ \"service\": \"svc_example\", \"env\": \"env_example\" }\n```"; !strings.Contains(got, want) {
		t.Errorf("mcp = %q, want it to contain %q", got, want)
	}
	if got, want := httpExample(c), "POST https://berth.example.com/api/v1/orgs/org_example/services/svc_example/deployments\n\n{\n  \"environment_id\": \"env_example\"\n}"; got != want {
		t.Errorf("http = %q, want %q", got, want)
	}
	g, _ := catalog.Lookup("service get")
	if _, call := mcpParts(langEN, g); call != `{ "command": "service get", "args": { "service": "svc_example" } }` {
		t.Errorf("mcp read call = %q", call)
	}
	term, _ := catalog.Lookup("service terminal")
	if note, call := mcpParts(langEN, term); call != "" || !strings.Contains(note, "Not available over MCP") {
		t.Errorf("terminal: note %q call %q", note, call)
	}
}

func TestExampleHostIsAPlaceholder(t *testing.T) {
	out := built(t)
	var doc CommandDoc
	readJSON(t, out, "docs/data/en/commands/deployment-create.json", &doc)
	if !strings.Contains(doc.Usage.HTTP, "https://berth.example.com/api/v1") {
		t.Errorf("http example = %q", doc.Usage.HTTP)
	}
}

func TestExtraIsAppendedInBothLanguages(t *testing.T) {
	out := built(t)
	for _, l := range Languages() {
		data, err := os.ReadFile(filepath.Join(out, "docs", l.Prefix, "commands", "deployment-create.md"))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"berth deploy --service svc_example", "service_paused", "release_frozen", "rollback_of", "dep_example"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("%s deployment-create.md lacks %q", l.Code, want)
			}
		}
		var doc CommandDoc
		readJSON(t, out, "docs/data/"+l.Code+"/commands/deployment-create.json", &doc)
		if len(doc.Body) == 0 || len(doc.TOC) < 3 || doc.TOC[0].ID != "usage" {
			t.Errorf("%s: deployment-create data has body %d, toc %v", l.Code, len(doc.Body), doc.TOC)
		}
	}
}

func TestEveryCommandPageNamesItsRouteScopeAndTool(t *testing.T) {
	out := built(t)
	for _, c := range catalog.All() {
		data, err := os.ReadFile(filepath.Join(out, "docs", "commands", CommandSlug(c.Name)+".md"))
		if err != nil {
			t.Fatal(err)
		}
		s := string(data)
		for _, want := range []string{"`" + c.Method + " /api/v1" + c.Path + "`", "`" + c.Scope + "`", "## Usage", "### CLI", "### MCP", "### HTTP"} {
			if !strings.Contains(s, want) {
				t.Errorf("%s: page lacks %q", c.Name, want)
			}
		}
		if !slices.ContainsFunc([]string{"berth_read", "berth_write", "berth_deploy", "berth_logs", "Not available over MCP"}, func(w string) bool { return strings.Contains(s, w) }) {
			t.Errorf("%s: page does not say how MCP reaches it", c.Name)
		}
	}
}

func TestReleaseVersionSubstitution(t *testing.T) {
	if ValidReleaseTag("vX.Y.Z") || ValidReleaseTag("dev") || ValidReleaseTag("v0.0.0-ci") || ValidReleaseTag("") {
		t.Fatal("placeholder or dummy CI tag must not be treated as a valid release tag")
	}
	if !ValidReleaseTag("v0.3.3") || !ValidReleaseTag("v1.2.3-rc.1") {
		t.Fatal("real semver tags should be valid")
	}

	dir := t.TempDir()
	if err := Build(context.Background(), Options{Out: dir, Version: "v9.8.7"}); err != nil {
		t.Fatalf("Build with explicit version: %v", err)
	}
	var idx struct {
		Version string `json:"version"`
	}
	readJSON(t, dir, "docs/commands.json", &idx)
	if idx.Version != "v9.8.7" {
		t.Fatalf("commands.json version = %q, want v9.8.7", idx.Version)
	}
	for _, rel := range []string{"docs/cli/install.md", "docs/zh/cli/install.md", "llms-full.txt"} {
		data, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		s := string(data)
		if strings.Contains(s, "vX.Y.Z") || strings.Contains(s, "releases.evumi.dev/berth/<tag>/") {
			t.Errorf("%s still contains release placeholder", rel)
		}
		if !strings.Contains(s, "berth self-update --version v9.8.7") || !strings.Contains(s, "https://releases.evumi.dev/berth/v9.8.7/") {
			t.Errorf("%s did not receive substituted v9.8.7 release version", rel)
		}
	}
}
