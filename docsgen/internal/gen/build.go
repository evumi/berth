package gen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/evumi/berth/cli/catalog"
)

// Options configures a build.
type Options struct {
	Out     string // the web app's public directory
	Version string // optional release tag (e.g. v0.3.3); resolved automatically when empty
}

// Build writes the data the docs pages read, under Out:
//
//	docs/commands.json               every command, grouped in navigation order
//	docs/data/<lang>/guides.json     the guides, rendered
//	docs/data/<lang>/commands/<slug>.json   one command page
//	docs/<path>.md, docs/zh/<path>.md       the Markdown twin of every page
//	llms.txt, llms-full.txt          the machine-readable entry points
func Build(ctx context.Context, opts Options) error {
	version := ResolveReleaseVersion(opts.Version)
	for i, l := range Languages() {
		site, err := NewSiteWithVersion(l, version)
		if err != nil {
			return fmt.Errorf("build %s: %w", l.Code, err)
		}
		for _, p := range site.Pages {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := writeFile(opts.Out, site.mdPath(p), twin(p.MD, l)); err != nil {
				return err
			}
			if p.doc != nil {
				if err := writeData(opts.Out, "/docs/data/"+l.Code+"/commands/"+p.doc.Slug+".json", p.doc); err != nil {
					return err
				}
			}
		}
		guides, err := site.guidesData()
		if err != nil {
			return err
		}
		if err := writeData(opts.Out, "/docs/data/"+l.Code+"/guides.json", guides); err != nil {
			return err
		}
		if i == 0 {
			// One llms.txt and one command table, in English: command text is never translated.
			if err := writeData(opts.Out, "/docs/commands.json", site.commandsData(version)); err != nil {
				return err
			}
			if err := writeFile(opts.Out, "/llms.txt", site.LLMsTxt()); err != nil {
				return err
			}
			if err := writeFile(opts.Out, "/llms-full.txt", site.LLMsFull()); err != nil {
				return err
			}
		}
		slog.Info("wrote language", "lang", l.Code, "pages", len(site.Pages), "version", version)
	}
	return nil
}

// GuideDoc is one rendered guide.
type GuideDoc struct {
	Path    string    `json:"path"`
	Section string    `json:"section"`
	Nav     string    `json:"nav"`
	Title   string    `json:"title"`
	Summary string    `json:"summary"`
	Lead    string    `json:"lead"`
	TOC     []Heading `json:"toc"`
	Body    []Segment `json:"body"`
}

// GuidesFile is docs/data/<lang>/guides.json.
type GuidesFile struct {
	Lang   string     `json:"lang"`
	Guides []GuideDoc `json:"guides"`
}

func (s *Site) guidesData() (*GuidesFile, error) {
	out := &GuidesFile{Lang: s.Lang.Code, Guides: []GuideDoc{}}
	for _, p := range s.Guides {
		lead, rest := splitLead(p.MD)
		body, toc := renderSegments(rest)
		if toc == nil {
			toc = []Heading{}
		}
		out.Guides = append(out.Guides, GuideDoc{
			Path: p.Path, Section: p.Section, Nav: p.NavTitle, Title: p.Title, Summary: p.Summary,
			Lead: inlineMD(lead), TOC: toc, Body: body,
		})
	}
	return out, nil
}

// CommandsFile is docs/commands.json. The landing page reads total and groups[].commands[]
// (name, slug, use, method, path, scope, readOnly, mcpTool): do not rename those.
type CommandsFile struct {
	Version string       `json:"version,omitempty"`
	Total   int          `json:"total"`
	Scopes  ScopesDoc    `json:"scopes"`
	Groups  []CmdGroupJS `json:"groups"`
}

// ScopesDoc lists the scopes `berth login` requests by default and the high-risk ones.
type ScopesDoc struct {
	Default  []string `json:"default"`
	HighRisk []string `json:"highRisk"`
}

// CmdGroupJS is one group of commands.
type CmdGroupJS struct {
	Name     string     `json:"name"`
	Use      string     `json:"use"`
	Commands []CmdEntry `json:"commands"`
}

// CmdEntry is one command in the index.
type CmdEntry struct {
	Name        string   `json:"name"`
	Slug        string   `json:"slug"`
	Use         string   `json:"use"`
	Aliases     []string `json:"aliases"`
	Method      string   `json:"method"`
	Path        string   `json:"path"`
	Scope       string   `json:"scope"`
	ReadOnly    bool     `json:"readOnly"`
	Destructive bool     `json:"destructive"`
	HighRisk    bool     `json:"highRisk"`
	MCPTool     string   `json:"mcpTool"`
}

func (s *Site) commandsData(version string) *CommandsFile {
	out := &CommandsFile{
		Scopes: ScopesDoc{Default: catalog.LoginScopes(), HighRisk: catalog.HighRiskScopes()},
		Groups: []CmdGroupJS{},
	}
	if ValidReleaseTag(version) {
		out.Version = version
	}
	for _, g := range s.Groups {
		jg := CmdGroupJS{Name: g.Name, Use: g.Use, Commands: []CmdEntry{}}
		for _, p := range g.Pages {
			c := p.Cmd
			aliases := c.Aliases
			if aliases == nil {
				aliases = []string{}
			}
			jg.Commands = append(jg.Commands, CmdEntry{
				Name: c.Name, Slug: CommandSlug(c.Name), Use: c.Use, Aliases: aliases,
				Method: c.Method, Path: "/api/v1" + c.Path, Scope: c.Scope,
				ReadOnly: c.ReadOnly, Destructive: c.Destructive, HighRisk: c.HighRisk, MCPTool: accessFor(*c).Tool,
			})
			out.Total++
		}
		out.Groups = append(out.Groups, jg)
	}
	return out
}

func writeData(root, rel string, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode %s: %w", rel, err)
	}
	return writeFile(root, rel, buf.String())
}

func writeFile(root, rel, data string) error {
	path := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(rel, "/")))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
