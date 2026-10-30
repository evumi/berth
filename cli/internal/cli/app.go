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
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const help = `Berth CLI

Usage: berth <command> [flags]

Commands:
  login        Sign in with browser PKCE, or --device for headless machines
  logout       Revoke the current CLI grant and remove saved credentials
  whoami       Show your account and authorized organizations
  projects     List projects (--org required)
  services     List services (--org and --project required)
  environments List deployment environments (--org and --project required)
  deploy       Queue a deployment (--org, --service and --env required)
  api          Call a relative /api/v1 path (JSON output)
  version      Show CLI version

Common flags (after command):
  --panel URL       Panel origin (or BERTH_PANEL)
  --config-dir DIR  Credential directory (or BERTH_CONFIG_DIR)

Examples:
  berth login --panel https://berth.example.com
  berth login --panel https://berth.example.com --device
  berth projects --org org_example
  berth deploy --org org_example --service svc_example --env env_example
  berth api --path /me

All data commands print JSON. IDs are explicit; deploy returns a queued deployment.
`

// Run executes one command. Tokens are never written to stdout or errors.
func Run(ctx context.Context, args []string, out, errOut io.Writer, version string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, err := io.WriteString(out, help)
		return err
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Fprintln(out, version)
		return nil
	}
	command := args[0]
	switch command {
	case "login", "logout", "whoami", "projects", "services", "environments", "deploy", "api":
	default:
		return fmt.Errorf("unknown command %q; run berth help", command)
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(errOut)
	panel := fs.String("panel", os.Getenv("BERTH_PANEL"), "Panel origin URL")
	dir := fs.String("config-dir", os.Getenv("BERTH_CONFIG_DIR"), "Credential directory")
	var device, local bool
	var scope, deviceName, org, project, service, environment, ref, mode, path, method, data string
	switch command {
	case "login":
		fs.BoolVar(&device, "device", false, "Use device-code login")
		fs.StringVar(&scope, "scopes", "", "Space- or comma-separated permissions; consent may adjust them")
		hostname, _ := os.Hostname()
		fs.StringVar(&deviceName, "name", hostname, "Device label on consent page")
	case "logout":
		fs.BoolVar(&local, "local", false, "Remove local credentials without server revocation (recovery only)")
	case "projects", "services", "environments", "deploy":
		fs.StringVar(&org, "org", os.Getenv("BERTH_ORG"), "Organization ID")
		if command == "services" || command == "environments" {
			fs.StringVar(&project, "project", "", "Project ID")
		}
		if command == "deploy" {
			fs.StringVar(&service, "service", "", "Service ID")
			fs.StringVar(&environment, "env", "", "Environment ID")
			fs.StringVar(&ref, "ref", "", "Commit SHA (7 to 40 lowercase hex characters)")
			fs.StringVar(&mode, "mode", "rebuild", "Deployment mode (rebuild or redeploy)")
		}
	case "api":
		fs.StringVar(&path, "path", "", "Relative API path, e.g. /me")
		fs.StringVar(&method, "method", "GET", "HTTP method")
		fs.StringVar(&data, "data-file", "", "Read JSON request body from a file (or - for stdin)")
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments; use command flags")
	}
	normalized, err := normalizePanel(*panel)
	if err != nil {
		return err
	}
	if *dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		*dir = filepath.Join(base, "berth")
	}
	s := store{dir: *dir}
	h := transport()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	switch command {
	case "login":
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
	}
	var body []byte
	if command == "api" {
		method = strings.ToUpper(method)
		switch method {
		case "GET", "POST", "PUT", "PATCH", "DELETE":
		default:
			return errors.New("unsupported HTTP method")
		}
		if data != "" {
			var r io.Reader
			if data == "-" {
				r = os.Stdin
			} else {
				f, err := os.Open(data)
				if err != nil {
					return err
				}
				defer f.Close()
				r = f
			}
			body, err = io.ReadAll(io.LimitReader(r, (1<<20)+1))
			if err != nil {
				return err
			}
			if len(body) > 1<<20 || !json.Valid(body) {
				return errors.New("request body must be valid JSON up to 1 MiB")
			}
		}
	} else {
		method = "GET"
		if command == "whoami" {
			path = "/me"
		} else {
			if err := validID(org); err != nil {
				return fmt.Errorf("--org: %w", err)
			}
			path = "/orgs/" + org
			switch command {
			case "projects":
				path += "/projects"
			case "services", "environments":
				if err := validID(project); err != nil {
					return fmt.Errorf("--project: %w", err)
				}
				path += "/projects/" + project + "/" + command
			case "deploy":
				if err := validID(service); err != nil {
					return fmt.Errorf("--service: %w", err)
				}
				if err := validID(environment); err != nil {
					return fmt.Errorf("--env: %w", err)
				}
				if mode != "rebuild" && mode != "redeploy" {
					return errors.New("--mode must be rebuild or redeploy")
				}
				if mode == "redeploy" && ref != "" {
					return errors.New("--ref cannot be used with --mode redeploy")
				}
				if ref != "" && !commitSHA.MatchString(ref) {
					return errors.New("--ref must be a commit SHA (7 to 40 lowercase hex characters)")
				}
				path += "/services/" + service + "/deployments"
				method = "POST"
				body, _ = json.Marshal(map[string]string{"environment_id": environment, "mode": mode, "ref": ref})
			}
		}
	}
	return request(ctx, s, normalized, h, method, path, body, out)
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

func request(ctx context.Context, s store, panel string, h *http.Client, method, path string, body []byte, out io.Writer) error {
	u, err := url.Parse(path)
	if err != nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || u.IsAbs() || u.Host != "" || u.Fragment != "" || strings.ContainsAny(u.Path, "\\\r\n") {
		return errors.New("API path must be relative, for example /me")
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == ".." || part == "." {
			return errors.New("API path cannot contain dot segments")
		}
	}
	token, err := accessToken(ctx, s, panel, h)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, panel+"/api/v1"+u.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "berth-cli")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := h.Do(req)
	if err != nil {
		return errors.New("API request failed; check the panel connection")
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
	if err != nil {
		return errors.New("could not read API response")
	}
	if len(b) > 8<<20 {
		return errors.New("API response exceeds 8 MiB")
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		// Only the panel's JSON error envelope is safe to display. Proxy pages and
		// unknown response formats must not become terminal output.
		if detail := panelError(res.Header.Get("Content-Type"), b); detail != "" {
			detail = strings.ReplaceAll(detail, token, "[redacted]")
			return fmt.Errorf("API returned HTTP %d: %s", res.StatusCode, detail)
		}
		if res.StatusCode == 401 {
			return errors.New("API returned 401; run berth logout then berth login to renew authorization")
		}
		if res.StatusCode == 403 {
			return errors.New("API returned 403; check granted organizations, scopes and role")
		}
		return fmt.Errorf("API returned HTTP %d", res.StatusCode)
	}
	if len(b) == 0 {
		return nil
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, b, "", "  "); err != nil {
		return errors.New("API did not return JSON")
	}
	_, err = fmt.Fprintln(out, pretty.String())
	return err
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
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	e := envelope.Error
	switch e.Code {
	case "not_found", "conflict", "invalid", "forbidden", "unauthorized", "quota_exceeded", "internal", "rate_limited", "unavailable", "not_implemented", "too_large", "durability_unknown":
	default:
		return ""
	}
	if e.Message == "" {
		return ""
	}
	detail := e.Code + ": " + e.Message
	if e.Field != "" {
		detail += " (field: " + e.Field + ")"
	}
	if e.RequiredScope != "" {
		detail += "; sign in again and grant scope " + e.RequiredScope
	}
	// Quote control characters so an error cannot inject terminal escape sequences.
	return fmt.Sprintf("%q", detail)
}

func removeCredentials(s store, panel string) error { return os.Remove(s.path(panel)) }
