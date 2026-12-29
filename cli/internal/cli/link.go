package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/evumi/berth/cli/catalog"
	linkids "github.com/evumi/berth/cli/internal/link"
)

const projectLinkRelPath = ".berth/project.json"

// projectLink stores contextual CLI defaults for the current directory tree.
// It never contains tokens, secrets, or credentials.
type projectLink struct {
	Panel       string `json:"panel,omitempty"`
	Org         string `json:"org,omitempty"`
	Project     string `json:"project,omitempty"`
	Service     string `json:"service,omitempty"`
	Environment string `json:"env,omitempty"`
}

func (l projectLink) ids() linkids.IDs {
	return linkids.IDs{Org: l.Org, Project: l.Project, Service: l.Service, Env: l.Environment}
}

// envIDs are the BERTH_* variables behind the ID flags.
var envIDs = map[string]string{"org": "BERTH_ORG", "project": "BERTH_PROJECT", "service": "BERTH_SERVICE", "env": "BERTH_ENV"}

// fill completes the ID flags a command has. A flag the user typed is left alone, also when
// it is empty (--env "" asks for production). needsExplicit names the flags a link must not
// choose for command.
func (l projectLink) fill(command string, fs *flag.FlagSet, flags map[string]*string, needsExplicit func(string) bool) error {
	typed := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { typed[f.Name] = true })
	// A variable counts even when the command has no flag for it: the shell is then set up
	// for another resource than the directory.
	given := func(name string) string {
		if p := flags[name]; p != nil {
			return *p
		}
		return os.Getenv(envIDs[name])
	}
	filled := l.ids().Fill(linkids.IDs{Org: given("org"), Project: given("project"), Service: given("service"), Env: given("env")})
	for _, name := range []string{"org", "project", "service", "env"} {
		p, id := flags[name], filled.Get(name)
		if p == nil || *p != "" || typed[name] || id == "" {
			continue
		}
		if needsExplicit != nil && needsExplicit(name) {
			return linkids.ExplicitError("berth "+command, "--"+name+" (or "+envIDs[name]+")")
		}
		*p = id
	}
	return nil
}

// resolvePanel picks the panel a command talks to: --panel or BERTH_PANEL, the linked panel,
// the saved default. A link file arrives with a repository, so its panel is used only when
// the user already signed in to it, and never together with BERTH_TOKEN. IDs of a panel that
// is not the one in use are dropped from link.
func (s store) resolvePanel(ctx context.Context, explicit string, link *projectLink, errOut io.Writer) (string, error) {
	panel, err := explicit, error(nil)
	switch {
	case explicit != "":
	case link.Panel == "":
		panel, err = s.defaultPanel(ctx)
	default:
		reason := ""
		if s.token != "" {
			reason = "BERTH_TOKEN is not sent to a panel chosen by a file"
		} else if _, err := s.read(link.Panel); err != nil {
			reason = "you are not signed in to it"
		}
		if reason == "" {
			panel = link.Panel
			break
		}
		panel, err = s.defaultPanel(ctx)
		if err != nil {
			return "", fmt.Errorf("ignoring panel %s from %s: %s; use --panel or BERTH_PANEL if you trust it: %w", link.Panel, projectLinkRelPath, reason, err)
		}
		if panel != link.Panel {
			fmt.Fprintf(errOut, "Ignoring panel %s from %s: %s. Using %s.\n", link.Panel, projectLinkRelPath, reason, panel)
		}
	}
	if err != nil {
		return "", err
	}
	if panel, err = normalizePanel(panel); err != nil {
		return "", err
	}
	if link.Panel != "" && link.Panel != panel {
		*link = projectLink{}
	}
	return panel, nil
}

// readProjectLink searches from the current directory upward for .berth/project.json, up to
// the repository root or the home directory. Invalid, oversized or symlinked files and files
// of other users are ignored so they never break commands.
func readProjectLink() projectLink {
	link, _, _ := findProjectLink()
	return link
}

func findProjectLink() (projectLink, string, bool) {
	cwd, err := os.Getwd()
	if err != nil {
		return projectLink{}, "", false
	}
	var home os.FileInfo
	if h, err := os.UserHomeDir(); err == nil {
		home, _ = os.Stat(h)
	}
	dir := cwd
	for range 32 {
		berthDir := filepath.Join(dir, ".berth")
		di, err := os.Lstat(berthDir)
		if err == nil && di.IsDir() && ownedByUser(di) {
			p := filepath.Join(berthDir, "project.json")
			if link, ok := parseProjectLinkFile(p); ok {
				return link, p, true
			}
		}
		// .git is a file in worktrees and submodules.
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			break
		}
		if fi, err := os.Stat(dir); err == nil && home != nil && os.SameFile(fi, home) {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return projectLink{}, "", false
}

func parseProjectLinkFile(path string) (projectLink, bool) {
	const limit = 16 << 10
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || !ownedByUser(fi) {
		return projectLink{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return projectLink{}, false
	}
	defer f.Close()
	if cur, err := f.Stat(); err != nil || !os.SameFile(fi, cur) {
		return projectLink{}, false
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) > limit {
		return projectLink{}, false
	}
	var link projectLink
	if json.Unmarshal(b, &link) != nil {
		return projectLink{}, false
	}
	if link.Panel != "" {
		n, err := normalizePanel(link.Panel)
		if err != nil || n != link.Panel {
			return projectLink{}, false
		}
	}
	for _, id := range []string{link.Org, link.Project, link.Service, link.Environment} {
		if id != "" && catalog.ValidID(id) != nil {
			return projectLink{}, false
		}
	}
	return link, true
}

func saveProjectLink(dir string, link projectLink) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Mkdir(".berth", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	data, err := json.MarshalIndent(link, "", "  ")
	if err != nil {
		return err
	}
	tmp := ".berth/project-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.Write(append(data, '\n'))
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, projectLinkRelPath)
}

const linkHelp = `Project directory link (.berth/project.json):
  berth link                       Show the active project link for this directory
  berth link --org ORG [--project PRJ] [--service SVC] [--env ENV] [--panel URL]
                                   Save contextual defaults to .berth/project.json (zero secrets)
  berth link --unlink              Remove .berth/project.json from the current directory

Precedence: CLI flags > BERTH_* env vars > .berth/project.json > saved defaults. For berth
publish and static patch an existing .berth/site.json comes before the link.

The link is found from the current directory up to the repository root or your home directory.
Its panel is used only when you are signed in to it, never with BERTH_TOKEN. Its IDs apply
only next to matching ones: another --service does not use the linked environment.
Destructive commands need their target as a flag or BERTH_* variable.
`

func linkCommand(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("link", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() { fmt.Fprint(errOut, linkHelp) }
	panel := fs.String("panel", "", "Panel origin URL")
	org := fs.String("org", "", catalog.IDUsage("org"))
	project := fs.String("project", "", catalog.IDUsage("project"))
	service := fs.String("service", "", catalog.IDUsage("service"))
	env := fs.String("env", "", catalog.IDUsage("env"))
	unlink := fs.Bool("unlink", false, "Remove .berth/project.json in the current directory")
	clear := fs.Bool("clear", false, "Alias for --unlink")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments; run berth link --help")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if *unlink || *clear {
		root, err := os.OpenRoot(cwd)
		if err != nil {
			return err
		}
		defer root.Close()
		err = root.Remove(projectLinkRelPath)
		if err == nil {
			if _, parentPath, ok := findProjectLink(); ok {
				fmt.Fprintf(out, "Unlinked current directory (%s removed; parent link %s still applies).\n", projectLinkRelPath, parentPath)
			} else {
				fmt.Fprintln(out, "Unlinked directory (.berth/project.json removed).")
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, parentPath, ok := findProjectLink(); ok {
			parentDir := filepath.Dir(filepath.Dir(parentPath))
			return fmt.Errorf("no %s in current directory; active link is in %s (run berth link --unlink there)", projectLinkRelPath, parentDir)
		}
		fmt.Fprintln(out, "Not linked (no .berth/project.json found).")
		return nil
	}
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	if len(explicit) == 0 {
		link, path, ok := findProjectLink()
		if !ok {
			fmt.Fprintln(out, "Not linked. Run: berth link --org <org_id> [--project <prj_id>] [--service <svc_id>] [--env <env_id>]")
			return nil
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			Path string `json:"path"`
			projectLink
		}{Path: path, projectLink: link})
	}
	// Merge onto any existing .berth/project.json in cwd.
	var cur projectLink
	if existing, ok := parseProjectLinkFile(filepath.Join(cwd, projectLinkRelPath)); ok {
		cur = existing
	}
	if explicit["panel"] {
		if *panel == "" {
			cur.Panel = ""
		} else {
			n, err := normalizePanel(*panel)
			if err != nil {
				return err
			}
			cur.Panel = n
		}
	}
	applyID := func(flagName string, dst *string, val string) error {
		if !explicit[flagName] {
			return nil
		}
		if val == "" {
			*dst = ""
			return nil
		}
		if err := catalog.ValidID(val); err != nil {
			return fmt.Errorf("--%s: %w", flagName, err)
		}
		*dst = val
		return nil
	}
	if err := errors.Join(
		applyID("org", &cur.Org, *org),
		applyID("project", &cur.Project, *project),
		applyID("service", &cur.Service, *service),
		applyID("env", &cur.Environment, *env),
	); err != nil {
		return err
	}
	if err := saveProjectLink(cwd, cur); err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(cur)
}

// isTTYFunc is a test seam for detecting interactive terminal writers.
var isTTYFunc = func(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

func isTerminalWriter(w io.Writer) bool {
	return isTTYFunc(w)
}

// clickableURL renders an OSC 8 hyperlink for interactive terminals; returns raw URL if invalid.
func clickableURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return sanitize(raw)
	}
	clean := u.String()
	if strings.ContainsAny(clean, "\x1b\x07\r\n") {
		return sanitize(clean)
	}
	return "\x1b]8;;" + clean + "\x1b\\" + clean + "\x1b]8;;\x1b\\"
}

func formatElapsed(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", max(d.Milliseconds(), 0))
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	m := int(d / time.Minute)
	s := d.Seconds() - float64(m*60)
	return fmt.Sprintf("%dm%.1fs", m, s)
}
