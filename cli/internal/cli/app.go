package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const help = `Berth CLI

Usage: berth <command> [subcommand] [flags]

Account:
  login                 Sign in with browser PKCE, or --device for headless machines
  logout                Revoke the current CLI grant and remove saved credentials
  whoami                Show your account and authorized organizations

Browse:
  projects              List projects (--org)
  services              List services (--org, --project)
  environments          List deployment environments (--org, --project)
  instances             List running instances (--org, --service [--env])

Deploy:
  deploy                Queue a deployment (--org, --service, --env [--ref|--mode] [--wait])
  deployments list      List deployments (--org, --service [--env --status --limit --before])
  deployments get       Show a deployment with events and instances (--org, --deployment)
  deployments log       Print a deployment log (--org, --deployment [--follow])
  deployments cancel    Cancel a deployment before it switches (--org, --deployment)
  deployments rollback  Redeploy a previous deployment's image (--org, --deployment [--wait])

Operate:
  logs                  Print or follow runtime logs (--org, --service [--env --tail --follow])
  terminal              Open a shell in a running instance (--org, --instance | --service)
  sql                   Run SQL or open a SQL prompt (--org, --service [--env --query --file])

Configure:
  variables list        List variable metadata, never values (--org, --env)
  variables set         Upsert variables from a dotenv file (--org, --env, --file)
  variables delete      Delete a variable (--org, --variable)
  variables copy        Copy variables between environments server side (--org, --env, --from, --keys)
  variables reveal      Print one saved value (--org, --env, --variable; scope secrets:reveal)
  domains list          List domains (--org, --service [--env])
  domains add           Add a custom domain (--org, --service, --env, --hostname)
  domains remove        Remove a domain (--org, --domain)

Other:
  api                   Call a relative /api/v1 path (JSON output)
  update                Install the latest signed CLI release (--check, --version)
  version               Show CLI version

Common flags (after command):
  --panel URL       Panel origin (or BERTH_PANEL)
  --config-dir DIR  Credential directory (or BERTH_CONFIG_DIR)
  --org ID          Organization ID (or BERTH_ORG)

Examples:
  berth login --panel https://berth.example.com
  berth deploy --org org_example --service svc_example --env env_example --wait
  berth logs --org org_example --service svc_example --follow
  berth variables set --org org_example --env env_example --file .env
  berth terminal --org org_example --service svc_example
  berth api --path /me

Data commands print JSON. IDs are explicit; run berth <command> -h for its flags.
High-risk commands (terminal, sql, variables reveal) need scopes requested with
berth login --scopes.
`

// opts holds every command's flags; each command registers the ones it uses.
type opts struct {
	panel, dir string

	device, local     bool
	scope, deviceName string

	org, project, service, env, ref, mode string
	path, method, data                    string

	deployment, status, before string
	limit, tail                int
	wait, follow, jsonOut      bool
	instance, since            string

	file, variable, from, keys string
	buildTime                  bool
	hostname, domain           string

	shell, query string
	write, yes   bool

	check   bool
	version string
}

type command struct {
	flags func(*flag.FlagSet, *opts)
	run   func(context.Context, *client, *opts) error
	// long commands stream or are interactive and get no overall time limit.
	long bool
	// local commands do not talk to a panel.
	local bool
}

var commands = map[string]command{
	"login":        {flags: loginFlags, run: runLogin},
	"logout":       {flags: logoutFlags, run: runLogout},
	"whoami":       {run: func(ctx context.Context, c *client, _ *opts) error { return c.print(ctx, "GET", "/me", nil, nil) }},
	"projects":     {flags: orgFlag, run: runProjects},
	"services":     {flags: withProject, run: runProjectList("services")},
	"environments": {flags: withProject, run: runProjectList("environments")},
	"instances":    {flags: withServiceEnv, run: runInstances},
	"deploy":       {flags: deployFlags, run: runDeploy, long: true},
	"api":          {flags: apiFlags, run: runAPI},

	"deployments list":     {flags: deploymentsListFlags, run: runDeploymentsList},
	"deployments get":      {flags: withDeployment, run: runDeploymentGet},
	"deployments log":      {flags: deploymentLogFlags, run: runDeploymentLog, long: true},
	"deployments cancel":   {flags: withDeployment, run: runDeploymentAction("cancel")},
	"deployments rollback": {flags: rollbackFlags, run: runRollback, long: true},

	"logs":     {flags: logsFlags, run: runLogs, long: true},
	"terminal": {flags: terminalFlags, run: runTerminal, long: true},
	"sql":      {flags: sqlFlags, run: runSQL, long: true},

	"variables list":   {flags: withEnv, run: runVariablesList},
	"variables set":    {flags: variablesSetFlags, run: runVariablesSet},
	"variables delete": {flags: withVariable, run: runVariablesDelete},
	"variables copy":   {flags: variablesCopyFlags, run: runVariablesCopy},
	"variables reveal": {flags: variablesRevealFlags, run: runVariablesReveal},

	"domains list":   {flags: withServiceEnv, run: runDomainsList},
	"domains add":    {flags: domainsAddFlags, run: runDomainsAdd},
	"domains remove": {flags: domainsRemoveFlags, run: runDomainsRemove},

	"update": {flags: updateFlags, run: runUpdate, long: true, local: true},
}

var groups = map[string]bool{"deployments": true, "variables": true, "domains": true}

// currentVersion is the running binary's version, for update.
var currentVersion = "dev"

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
	currentVersion = version
	name, rest := args[0], args[1:]
	if groups[name] {
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			return fmt.Errorf("%s needs a subcommand; run berth help", name)
		}
		name, rest = name+" "+rest[0], rest[1:]
	}
	cmd, ok := commands[name]
	if !ok {
		return fmt.Errorf("unknown command %q; run berth help", name)
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(errOut)
	o := &opts{}
	if !cmd.local {
		fs.StringVar(&o.panel, "panel", os.Getenv("BERTH_PANEL"), "Panel origin URL")
		fs.StringVar(&o.dir, "config-dir", os.Getenv("BERTH_CONFIG_DIR"), "Credential directory")
	}
	if cmd.flags != nil {
		cmd.flags(fs, o)
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments; use command flags")
	}
	if !cmd.long {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
	}
	c := &client{out: out, err: errOut, in: stdin, h: transport(), sh: streamTransport()}
	if !cmd.local {
		normalized, err := normalizePanel(o.panel)
		if err != nil {
			return err
		}
		if o.dir == "" {
			base, err := os.UserConfigDir()
			if err != nil {
				return err
			}
			o.dir = filepath.Join(base, "berth")
		}
		c.panel, c.s = normalized, store{dir: o.dir}
	}
	return cmd.run(ctx, c, o)
}

func logoutFlags(fs *flag.FlagSet, o *opts) {
	fs.BoolVar(&o.local, "local", false, "Remove local credentials without server revocation (recovery only)")
}

// Flag sets shared by several commands.

func orgFlag(fs *flag.FlagSet, o *opts) {
	fs.StringVar(&o.org, "org", os.Getenv("BERTH_ORG"), "Organization ID")
}

func withProject(fs *flag.FlagSet, o *opts) {
	orgFlag(fs, o)
	fs.StringVar(&o.project, "project", "", "Project ID")
}

func withService(fs *flag.FlagSet, o *opts) {
	orgFlag(fs, o)
	fs.StringVar(&o.service, "service", "", "Service ID")
}

func withServiceEnv(fs *flag.FlagSet, o *opts) {
	withService(fs, o)
	fs.StringVar(&o.env, "env", "", "Environment ID (default production)")
}

func withEnv(fs *flag.FlagSet, o *opts) {
	orgFlag(fs, o)
	fs.StringVar(&o.env, "env", "", "Environment ID")
}

func withDeployment(fs *flag.FlagSet, o *opts) {
	orgFlag(fs, o)
	fs.StringVar(&o.deployment, "deployment", "", "Deployment ID")
}

func withVariable(fs *flag.FlagSet, o *opts) {
	orgFlag(fs, o)
	fs.StringVar(&o.variable, "variable", "", "Variable ID")
}

// ids checks every named ID before anything reaches a URL path.
func ids(pairs ...string) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		if err := validID(pairs[i+1]); err != nil {
			return fmt.Errorf("--%s: %w", pairs[i], err)
		}
	}
	return nil
}

// optionalID validates an ID flag that may be empty.
func optionalID(name, v string) error {
	if v == "" {
		return nil
	}
	return ids(name, v)
}

func loginFlags(fs *flag.FlagSet, o *opts) {
	fs.BoolVar(&o.device, "device", false, "Use device-code login")
	fs.StringVar(&o.scope, "scopes", "", "Space- or comma-separated permissions; consent may adjust them")
	hostname, _ := os.Hostname()
	fs.StringVar(&o.deviceName, "name", hostname, "Device label on consent page")
}

func runLogin(ctx context.Context, c *client, o *opts) error {
	scopes := defaultScopes
	if o.scope != "" {
		scopes = append([]string{"openid", "offline_access"}, strings.Fields(strings.ReplaceAll(o.scope, ",", " "))...)
	}
	cfg, _, err := discover(ctx, c.h, c.panel, scopes)
	if err != nil {
		return err
	}
	unlock, err := c.s.lock(ctx, c.panel)
	if err != nil {
		return err
	}
	defer unlock()
	// Do not overwrite an existing grant and leave it active on the panel.
	if _, err := os.Stat(c.s.path(c.panel)); err == nil {
		return errors.New("already signed in; run berth logout before signing in again")
	}
	var cr credentials
	cr.Panel = c.panel
	authCtx := authContext(ctx, c.h)
	if o.device {
		cr.Token, err = deviceLogin(authCtx, cfg, o.deviceName, c.err)
	} else {
		cr.Token, err = browserLogin(authCtx, cfg, o.deviceName, c.err, openBrowser)
	}
	if err != nil {
		return err
	}
	if cr.Token.AccessToken == "" || !strings.EqualFold(cr.Token.TokenType, "Bearer") || cr.Token.RefreshToken == "" {
		return errors.New("panel returned an incomplete OAuth token response")
	}
	if err = c.s.save(&cr); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Signed in to %s\n", c.panel)
	return nil
}

func runLogout(ctx context.Context, c *client, o *opts) error {
	if o.local {
		unlock, err := c.s.lock(ctx, c.panel)
		if err != nil {
			return err
		}
		defer unlock()
		if err := removeCredentials(c.s, c.panel); err != nil && !os.IsNotExist(err) {
			return err
		}
		fmt.Fprintln(c.out, "Local credentials removed. The server grant was not revoked; revoke it in panel settings.")
		return nil
	}
	if err := logout(ctx, c.s, c.panel, c.h); err != nil {
		return err
	}
	fmt.Fprintln(c.out, "Signed out.")
	return nil
}

func runProjects(ctx context.Context, c *client, o *opts) error {
	if err := ids("org", o.org); err != nil {
		return err
	}
	return c.print(ctx, "GET", "/orgs/"+o.org+"/projects", nil, nil)
}

func runProjectList(kind string) func(context.Context, *client, *opts) error {
	return func(ctx context.Context, c *client, o *opts) error {
		if err := ids("org", o.org, "project", o.project); err != nil {
			return err
		}
		return c.print(ctx, "GET", "/orgs/"+o.org+"/projects/"+o.project+"/"+kind, nil, nil)
	}
}

func apiFlags(fs *flag.FlagSet, o *opts) {
	fs.StringVar(&o.path, "path", "", "Relative API path, e.g. /me")
	fs.StringVar(&o.method, "method", "GET", "HTTP method")
	fs.StringVar(&o.data, "data-file", "", "Read JSON request body from a file (or - for stdin)")
}

func runAPI(ctx context.Context, c *client, o *opts) error {
	method := strings.ToUpper(o.method)
	switch method {
	case "GET", "POST", "PUT", "PATCH", "DELETE":
	default:
		return errors.New("unsupported HTTP method")
	}
	var body []byte
	if o.data != "" {
		b, err := readInput(c, o.data, 1<<20)
		if err != nil {
			return err
		}
		if !json.Valid(b) {
			return errors.New("request body must be valid JSON up to 1 MiB")
		}
		body = b
	}
	return c.print(ctx, method, o.path, nil, body)
}

// readInput reads a file, or stdin for "-", refusing more than limit bytes.
func readInput(c *client, name string, limit int64) ([]byte, error) {
	var r io.Reader
	if name == "-" {
		r = c.in
	} else {
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("input exceeds %d bytes", limit)
	}
	return b, nil
}

var commitSHA = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

func validID(id string) error {
	if id == "" {
		return errors.New("ID is required")
	}
	if len(id) > 128 {
		return errors.New("invalid ID")
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return errors.New("invalid ID")
		}
	}
	return nil
}

func removeCredentials(s store, panel string) error { return os.Remove(s.path(panel)) }
