package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

const helpHeader = `Berth CLI

Usage: berth <command> [flags]
       berth <group> <command> [flags]

Session:
  login        Sign in with browser PKCE, or --device for headless machines
  logout       Revoke the current CLI grant and remove saved credentials
  whoami       Show your account and authorized organizations
  panel        List saved panels, show the default, or switch with panel use <URL>
  api          Call a relative /api/v1 path (JSON output)
  sql          Run SQL on a database service: one statement, a file, stdin or a prompt
  self-update  Install the latest signed CLI release (--check, --version)
  version      Show CLI version

Shortcuts: projects, services, environments, deploy, logs, ssh, nodes, templates, updates.

`

const helpFooter = `
Common flags (after the command):
  --panel URL       Override the saved default for this command (or BERTH_PANEL)
  --config-dir DIR  Credential directory (or BERTH_CONFIG_DIR)
  --org, --project, --service, --env take defaults from BERTH_ORG, BERTH_PROJECT, BERTH_SERVICE, BERTH_ENV.

Examples:
  berth login --panel https://berth.example.com
  berth panel use https://berth.example.com
  berth projects --org org_example
  berth deploy --org org_example --service svc_example --env env_example --wait
  berth logs --org org_example --service svc_example --env env_example --follow --plain
  berth ssh --org org_example --service svc_example
  berth sql --org org_example --service svc_database
  berth variable set --org org_example --env env_example --key API_KEY --value-file key.txt
  berth service scale --org org_example --service svc_example --replicas 2
  berth api --path /me

Data commands print JSON; --table prints a table for people (streams print one JSON event per
line; logs are text with --plain).
IDs are explicit. Mutating commands run at once. Authorization follows the granted scopes.
`

var reg = newRegistry(specs)

// Run executes one command. Tokens are never written to stdout or errors.
func Run(ctx context.Context, args []string, out, errOut io.Writer, version string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		noun := ""
		if len(args) > 1 {
			noun = args[1]
		}
		return reg.help(out, noun)
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Fprintln(out, version)
		return nil
	}
	currentVersion = version
	if args[0] == "panel" {
		return panelCommand(ctx, args[1:], out, errOut)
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
		sp, consumed = reg.lookup(args)
		if sp == nil {
			return fmt.Errorf("unknown command %q; run berth help", strings.Join(args[:min(2, len(args))], " "))
		}
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(errOut)
	panel := fs.String("panel", os.Getenv("BERTH_PANEL"), "Panel origin URL (default: BERTH_PANEL or saved default)")
	dir := fs.String("config-dir", os.Getenv("BERTH_CONFIG_DIR"), "Credential directory")
	var device, local bool
	var scope, deviceName, path, method, data string
	var sqlo sqlOpts
	var in *invocation
	switch args[0] {
	case "sql":
		fs.StringVar(&sqlo.org, "org", os.Getenv("BERTH_ORG"), flagUsage["org"])
		fs.StringVar(&sqlo.service, "service", os.Getenv("BERTH_SERVICE"), flagUsage["service"])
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
	if *panel == "" {
		*panel, err = s.defaultPanel(ctx)
		if err != nil {
			return err
		}
	}
	normalized, err := normalizePanel(*panel)
	if err != nil {
		return err
	}
	h := transport()
	if in == nil || (in.spec.out != outSSE && in.spec.out != outTerminal && !in.wait) {
		// A stream, a shell or a followed deployment has no natural end; everything else is bounded.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Minute)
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
		scopes := defaultScopes
		if scope != "" {
			scopes = append([]string{"openid", "offline_access"}, strings.Fields(strings.ReplaceAll(scope, ",", " "))...)
		}
		cfg, _, err := discover(ctx, h, normalized, scopes)
		if err != nil {
			return err
		}
		unlock, err := s.lock(ctx, normalized)
		if err != nil {
			return err
		}
		defer unlock()
		// Do not overwrite an existing grant and leave it active on the panel.
		if _, err := os.Stat(s.path(normalized)); err == nil {
			return errors.New("already signed in; run berth logout before signing in again")
		}
		var c credentials
		c.Panel = normalized
		authCtx := authContext(ctx, h)
		if device {
			c.Token, err = deviceLogin(authCtx, cfg, deviceName, errOut)
		} else {
			c.Token, err = browserLogin(authCtx, cfg, deviceName, errOut, openBrowser)
		}
		if err != nil {
			return err
		}
		if c.Token.AccessToken == "" || !strings.EqualFold(c.Token.TokenType, "Bearer") || c.Token.RefreshToken == "" {
			return errors.New("panel returned an incomplete OAuth token response")
		}
		if err = s.save(&c); err != nil {
			return err
		}
		if err := s.initializeDefault(ctx); err != nil {
			return fmt.Errorf("login saved, but could not save default panel; use berth panel use <URL>: %w", err)
		}
		fmt.Fprintf(out, "Signed in to %s\n", normalized)
		return nil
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
	if in.spec.out == outTerminal && *in.strs["instance"] == "" && *in.strs["service"] != "" {
		// berth ssh --service: the newest healthy instance stands in for --instance.
		id, err := pickInstance(ctx, s, normalized, h, *in.strs["org"], *in.strs["service"], *in.strs["env"])
		if err != nil {
			return err
		}
		*in.strs["instance"] = id
	}
	if err := in.resolve(fs); err != nil {
		return err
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
		return download(ctx, s, normalized, h, in.url(), in.output, out)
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
	if in.wait {
		return deployAndWait(ctx, s, normalized, h, in.method, in.url(), body, *in.strs["org"], out, errOut)
	}
	if in.table {
		return requestTable(ctx, s, normalized, h, in.method, in.url(), body, out)
	}
	return request(ctx, s, normalized, h, in.method, in.url(), body, out)
}

var commitSHA = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

func validID(id string) error {
	if id == "" {
		return errors.New("ID is required")
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return errors.New("invalid ID")
		}
	}
	return nil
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

// Error codes the panel documents with safe English messages (docs/API.md). Anything else is
// shown as a bare status so a proxy's words never reach the terminal.
var knownErrorCodes = map[string]bool{
	"not_found": true, "conflict": true, "invalid": true, "forbidden": true, "unauthorized": true, "quota_exceeded": true,
	"internal": true, "rate_limited": true, "unavailable": true, "not_implemented": true, "too_large": true, "durability_unknown": true,
	"storage_unreachable": true, "capability_disabled": true, "read_only": true, "kv_full": true, "confirm_required": true,
	"write_outcome_unknown": true, "query_timeout": true, "database_permission": true, "database_busy": true,
	// DNS provider / certificate scope errors (docs/DNS-PROVIDERS-AND-DB-TLS.md §5).
	"no_provider_for_zone": true, "ambiguous_provider": true, "shared_name_not_owned": true,
	"certificate_pending": true, "publicly_trusted": true,
}

func panelError(contentType string, body []byte) string {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "application/json" {
		return ""
	}
	var envelope struct {
		Error struct {
			Code          string `json:"code"`
			Message       string `json:"message"`
			Field         string `json:"field"`
			RequiredScope string `json:"required_scope"`
			// Candidates is set for ambiguous_provider only (docs/DNS-PROVIDERS-AND-DB-TLS.md §3.3):
			// the DNS provider ids the caller can resubmit with --provider.
			Candidates []string `json:"candidates"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	e := envelope.Error
	if !knownErrorCodes[e.Code] || e.Message == "" {
		return ""
	}
	detail := e.Code + ": " + e.Message
	if e.Field != "" {
		detail += " (field: " + e.Field + ")"
	}
	if len(e.Candidates) > 0 {
		detail += "; candidates: " + strings.Join(e.Candidates, ", ")
	}
	if e.RequiredScope != "" {
		detail += "; sign in again and grant scope " + e.RequiredScope
	}
	// Quote control characters so an error cannot inject terminal escape sequences.
	return fmt.Sprintf("%q", detail)
}

func removeCredentials(s store, panel string) error { return os.Remove(s.path(panel)) }

func splitList(s string) []string {
	items := []string{}
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

func isJSON(s string) bool { return json.Valid([]byte(s)) }

func rawJSON(s string) json.RawMessage { return json.RawMessage(strings.TrimSpace(s)) }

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
