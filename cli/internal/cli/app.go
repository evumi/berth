package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/oauth2"

	"github.com/evumi/berth/cli/catalog"
	linkids "github.com/evumi/berth/cli/internal/link"
)

const helpHeader = `Berth CLI

Usage: berth <command> [flags]
       berth <group> <command> [flags]

Session:
  login        Sign in with browser PKCE, or --device for headless machines
  logout       Revoke the current CLI grant and remove saved credentials
  whoami       Show your account and authorized organizations
  panel        List saved panels, show the default, or switch with panel use <URL>
  link         Link current directory to a Berth org/project/service (.berth/project.json)
  status       Show service, instances, deployments, and domains in parallel
  publish      Publish a static directory, archive or file (berth publish --help)
  ci setup     Deploy this repository from GitHub, GitLab or Gitea CI (berth ci setup --help)
  api          Call a relative /api/v1 path (JSON output)
  sql          Run SQL on a database service: one statement, a file, stdin or a prompt
  backup       Offline backup utilities (backup decrypt)
  mcp          Serve this panel to AI agents over MCP on stdio (--read-only, --enable-high-risk)
  completion   Generate shell completions (bash, zsh, fish)
  self-update  Install the latest signed CLI release (--check, --version)
  version      Show CLI version

Shortcuts: projects, services, environments, deploy, logs, ssh, nodes, templates, updates.

`

const helpFooter = `
Common flags (after the command):
  --panel URL       Override the saved default for this command (or BERTH_PANEL)
  --config-dir DIR  Credential directory (or BERTH_CONFIG_DIR)
  BERTH_TOKEN       Bearer token (e.g. a bmt_ machine token) for headless CI without login
  --org, --project, --service, --env take defaults from BERTH_ORG, BERTH_PROJECT, BERTH_SERVICE, BERTH_ENV,
  then from .berth/project.json (berth help link).

Examples:
  berth login --panel https://berth.example.com
  berth panel use https://berth.example.com
  berth projects --org org_example
  berth publish ./dist --org org_example --project prj_example --name docs
  berth deploy --org org_example --service svc_example --env env_example --wait
  berth logs --org org_example --service svc_example --env env_example --follow --plain
  berth ssh --org org_example --service svc_example
  berth sql --org org_example --service svc_database
  berth variable set --org org_example --env env_example --key API_KEY --value-file key.txt
  berth service scale --org org_example --service svc_example --replicas 2
  berth api --path /me

Data commands print JSON; --table prints a table for people (streams print one JSON event per
line; logs are text with --plain).
Mutating commands run at once; destructive ones never take their target from .berth/project.json. Authorization follows the granted scopes.
`

// Run executes one command. Tokens are never written to stdout or errors.
func Run(ctx context.Context, args []string, out, errOut io.Writer, version string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		noun := ""
		if len(args) > 1 {
			noun = args[1]
		}
		return getRegistry().help(out, noun)
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Fprintln(out, version)
		return nil
	}
	currentVersion = version
	if args[0] == "publish" {
		return publishCommand(ctx, args[1:], out, errOut)
	}
	if len(args) > 1 && args[0] == "static" && args[1] == "publish" {
		return publishCommand(ctx, args[2:], out, errOut)
	}
	if args[0] == "ci" {
		return ciCommand(ctx, args[1:], out, errOut)
	}
	if args[0] == "panel" {
		return panelCommand(ctx, args[1:], out, errOut)
	}
	if args[0] == "link" {
		return linkCommand(args[1:], out, errOut)
	}
	if args[0] == "status" {
		return statusCommand(ctx, args[1:], out, errOut)
	}
	if args[0] == "completion" {
		return completionCommand(args[1:], out, errOut)
	}
	if args[0] == "backup" {
		return backupCommand(args[1:], out, errOut)
	}
	if args[0] == "mcp" {
		return mcpCommand(ctx, args[1:], errOut, version)
	}
	if args[0] == "self-update" {
		// Talks to GitHub only: no panel, no credentials.
		fs := flag.NewFlagSet("self-update", flag.ContinueOnError)
		fs.SetOutput(errOut)
		check := fs.Bool("check", false, "Only report whether a newer release exists")
		want := fs.String("version", "", "Install this release tag (e.g. v0.0.40) instead of the latest")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("unexpected positional arguments; use command flags")
		}
		return selfUpdate(ctx, *check, *want, out, errOut)
	}
	var sp *spec
	consumed := 1
	switch args[0] {
	case "login", "logout", "api", "sql":
	default:
		sp, consumed = getRegistry().lookup(args)
		if sp == nil {
			return fmt.Errorf("unknown command %q; run berth help", strings.Join(args[:min(2, len(args))], " "))
		}
	}
	link := readProjectLink()
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(errOut)
	panel := fs.String("panel", os.Getenv("BERTH_PANEL"), "Panel origin URL (default: BERTH_PANEL, .berth/project.json, or saved default)")
	dir := fs.String("config-dir", os.Getenv("BERTH_CONFIG_DIR"), "Credential directory")
	var device, local bool
	var scope, deviceName, path, method, data string
	var sqlo sqlOpts
	var in *invocation
	switch args[0] {
	case "sql":
		fs.StringVar(&sqlo.org, "org", os.Getenv("BERTH_ORG"), catalog.IDUsage("org"))
		fs.StringVar(&sqlo.service, "service", os.Getenv("BERTH_SERVICE"), catalog.IDUsage("service"))
		fs.StringVar(&sqlo.env, "env", os.Getenv("BERTH_ENV"), "Environment ID (default production; or BERTH_ENV)")
		fs.StringVar(&sqlo.query, "query", "", "One SQL statement (default: read --file, piped stdin, or open a prompt)")
		fs.StringVar(&sqlo.file, "file", "", "Read one SQL statement from a file (- for stdin)")
		fs.BoolVar(&sqlo.write, "write", false, "Allow INSERT/UPDATE/DELETE (owners only; each statement is confirmed)")
		fs.BoolVar(&sqlo.yes, "yes", false, "With --write, skip the confirmation (for scripts)")
		fs.BoolVar(&sqlo.jsonOut, "json", false, "Print the raw JSON result instead of a table")
	case "login":
		fs.BoolVar(&device, "device", false, "Use device-code login")
		fs.StringVar(&scope, "scopes", "", "Space- or comma-separated permissions; consent may adjust them")
		hostname, _ := os.Hostname()
		fs.StringVar(&deviceName, "name", hostname, "Device label on consent page")
	case "logout":
		fs.BoolVar(&local, "local", false, "Remove local credentials without server revocation (recovery only)")
	case "api":
		fs.StringVar(&path, "path", "", "Relative API path, e.g. /me")
		fs.StringVar(&method, "method", "GET", "HTTP method")
		fs.StringVar(&data, "data-file", "", "Read JSON request body from a file (or - for stdin)")
	default:
		in = sp.bind(fs)
	}
	if err := fs.Parse(args[consumed:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments; use command flags")
	}
	s, err := configStore(*dir)
	if err != nil {
		return err
	}
	if args[0] != "login" && args[0] != "logout" {
		s.token = strings.TrimSpace(os.Getenv("BERTH_TOKEN"))
	}
	normalized, err := s.resolvePanel(ctx, *panel, &link, errOut)
	if err != nil {
		return err
	}
	switch {
	case args[0] == "sql":
		ids := map[string]*string{"org": &sqlo.org, "service": &sqlo.service, "env": &sqlo.env}
		err = link.fill("sql --write", fs, ids, func(name string) bool { return sqlo.write && name == "service" })
	case in != nil && in.spec.name != "static patch": // which looks at .berth/site.json first
		err = link.fill(in.spec.name, fs, in.ids, func(name string) bool { return linkids.NeedsExplicit(in.spec.cmd, name) })
	}
	if err != nil {
		return err
	}
	h := transport()
	if in == nil || (in.spec.out != outSSE && in.spec.out != outTerminal && !in.wait) {
		// A stream, a shell or a followed deployment has no natural end; everything else is bounded.
		limit := 10 * time.Minute
		if in != nil && in.spec.name == "sandbox exec" {
			limit = 630 * time.Second
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	switch args[0] {
	case "sql":
		return sqlCommand(ctx, s, normalized, h, sqlo, out, errOut)
	case "login":
		// Migrate the old login before adding another one, preserving its default.
		if err := s.initializeDefault(ctx); err != nil {
			return err
		}
		flow := func(ctx context.Context, cfg *oauth2.Config) (*oauth2.Token, error) {
			if device {
				return deviceLogin(ctx, cfg, deviceName, errOut)
			}
			return browserLogin(ctx, cfg, deviceName, errOut, openBrowser)
		}
		return signIn(ctx, s, normalized, h, scope, flow, out, errOut)
	case "logout":
		if local {
			unlock, err := s.lock(ctx, normalized)
			if err != nil {
				return err
			}
			defer unlock()
			if err := removeCredentials(s, normalized); err != nil && !os.IsNotExist(err) {
				return err
			}
			fmt.Fprintln(out, "Local credentials removed. The server grant was not revoked; revoke it in panel settings.")
			return nil
		}
		if err := logout(ctx, s, normalized, h); err != nil {
			return err
		}
		fmt.Fprintln(out, "Signed out.")
		return nil
	case "api":
		method = strings.ToUpper(method)
		switch method {
		case "GET", "POST", "PUT", "PATCH", "DELETE":
		default:
			return errors.New("unsupported HTTP method")
		}
		var body []byte
		if data != "" {
			if body, err = readJSONFile(data); err != nil {
				return err
			}
		}
		return request(ctx, s, normalized, h, method, path, body, out)
	}
	if in.spec.out == outTerminal && in.strs["instance"] != nil && *in.strs["instance"] == "" && in.strs["service"] != nil && *in.strs["service"] != "" {
		// berth ssh --service: the newest healthy instance stands in for --instance.
		id, err := pickInstance(ctx, s, normalized, h, *in.strs["org"], *in.strs["service"], *in.strs["env"])
		if err != nil {
			return err
		}
		*in.strs["instance"] = id
	}
	in.defaultTokenSource()
	if in.spec.name == "deployment create" && in.staticDir != "" {
		return deployStaticDir(ctx, s, normalized, h, in, out, errOut)
	}
	if in.spec.name == "static patch" {
		return patchStatic(ctx, s, normalized, h, fs, in, link, out, errOut)
	}
	if err := in.resolve(fs); err != nil {
		return err
	}
	if in.set["value"] && strings.Contains(in.spec.name, "variable") {
		fmt.Fprintln(errOut, "warning: --value leaves the secret in your shell history; prefer --value-file (- for stdin)")
	}
	switch in.spec.out {
	case outTerminal:
		return terminal(ctx, s, normalized, h, in.path, in.shell, stdioTerminal(), errOut)
	case outSSE:
		// Only a follow resumes: a bounded tail or a deployment stream ends when the server says so.
		follow := in.spec.name == "logs" && in.query.Get("follow") != "0"
		return stream(ctx, s, normalized, h, in.url(), in.plain, follow && !in.noReconnect, out, errOut)
	case outText:
		body, err := in.encodedBody()
		if err != nil {
			return err
		}
		return text(ctx, s, normalized, h, in.method, in.url(), body, out)
	case outDownload:
		return download(ctx, s, normalized, h, in.method, in.url(), in.body, in.output, out)
	case outUpload:
		return upload(ctx, s, normalized, h, in.url(), in.file, in.contentType, out)
	}
	body, err := in.encodedBody()
	if err != nil {
		return err
	}
	if in.spec.scope == "secrets:reveal" {
		fmt.Fprintln(errOut, "Revealing a secret value; it is audited and shown once here.")
	}
	if in.spec.name == "static stats" {
		return call(ctx, s, normalized, h, in.method, in.url(), body, out, func(b []byte, w io.Writer) error {
			summary, err := catalog.StaticTrafficSummary(b)
			if err != nil {
				return err
			}
			if in.table {
				return printTable(summary, w)
			}
			return printJSON(summary, w)
		})
	}
	if in.spec.name == "static fork" || in.spec.name == "sandbox publish-static" {
		ch := *h
		ch.Timeout = 10 * time.Minute
		h = &ch
		if in.wait {
			b, err := callRaw(ctx, s, normalized, h, in.method, in.url(), body)
			if err != nil {
				return err
			}
			state := staticSiteState{Org: *in.strs["org"]}
			return state.finish(ctx, s, normalized, h, nil, b, true, true, out, errOut)
		}
	}
	if in.wait {
		return deployAndWait(ctx, s, normalized, h, in.method, in.url(), body, *in.strs["org"], out, errOut)
	}
	if in.spec.name == "sandbox exec" || in.spec.name == "sandbox create" || in.spec.name == "sandbox snapshot-create" {
		ch := *h
		ch.Timeout = 0 // bounded by ctx deadline above (up to 630s for exec, 10m for create/snapshot)
		h = &ch
	}
	if in.table {
		if render := tableRenderers[in.spec.name]; render != nil {
			return call(ctx, s, normalized, h, in.method, in.url(), body, out, render)
		}
		return requestTable(ctx, s, normalized, h, in.method, in.url(), body, out)
	}
	return request(ctx, s, normalized, h, in.method, in.url(), body, out)
}

func parseRelative(path string) (*url.URL, error) {
	u, err := url.Parse(path)
	if err != nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || u.IsAbs() || u.Host != "" || u.Fragment != "" || strings.ContainsAny(u.Path, "\\\r\n") {
		return nil, errors.New("API path must be relative, for example /me")
	}
	return u, nil
}

// request performs a JSON API call and prints the indented answer.
func request(ctx context.Context, s store, panel string, h *http.Client, method, path string, body []byte, out io.Writer) error {
	return call(ctx, s, panel, h, method, path, body, out, printJSON)
}

// requestTable is request with the answer rendered as a table (--table).
func requestTable(ctx context.Context, s store, panel string, h *http.Client, method, path string, body []byte, out io.Writer) error {
	return call(ctx, s, panel, h, method, path, body, out, printTable)
}

func call(ctx context.Context, s store, panel string, h *http.Client, method, path string, body []byte, out io.Writer, render func([]byte, io.Writer) error) error {
	var r io.Reader
	ct := ""
	if len(body) > 0 {
		r, ct = bytes.NewReader(body), "application/json"
	}
	res, _, err := send(ctx, s, panel, h, method, path, r, int64(len(body)), ct, "application/json")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
	if err != nil {
		return errors.New("could not read API response")
	}
	if len(b) > 8<<20 {
		return errors.New("API response exceeds 8 MiB")
	}
	return render(b, out)
}

func removeCredentials(s store, panel string) error {
	invalidateTokenCache(s, panel)
	return os.Remove(s.path(panel))
}

// readValueFile reads a variable value from a file or stdin, without a trailing newline.
func readValueFile(p string) (string, error) {
	var r io.Reader
	if p == "-" {
		r = os.Stdin
	} else {
		f, err := os.Open(p)
		if err != nil {
			return "", err
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, (64<<10)+1))
	if err != nil {
		return "", err
	}
	if len(b) > 64<<10 {
		return "", errors.New("values are limited to 64 KiB")
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}

// readTextFile reads a UTF-8 file or stdin verbatim, up to maxBytes.
func readTextFile(p string, maxBytes int) (string, error) {
	var r io.Reader
	if p == "-" {
		r = os.Stdin
	} else {
		f, err := os.Open(p)
		if err != nil {
			return "", err
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, int64(maxBytes)+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxBytes {
		return "", fmt.Errorf("file is limited to %d KiB", maxBytes>>10)
	}
	if !utf8.Valid(b) {
		return "", errors.New("file must be valid UTF-8")
	}
	return string(b), nil
}
