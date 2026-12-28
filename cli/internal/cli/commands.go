package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/evumi/berth/cli/catalog"
)

// The command table lives in catalog; this file turns it into flags, help and requests.

type outKind = catalog.OutKind

const (
	outJSON     = catalog.OutJSON
	outText     = catalog.OutText
	outSSE      = catalog.OutSSE
	outDownload = catalog.OutDownload
	outUpload   = catalog.OutUpload
	outTerminal = catalog.OutTerminal
)

// spec is one catalog command as the CLI uses it.
type spec struct {
	name, scope string
	out         outKind
	wait        bool
	cmd         catalog.Command
}

var (
	regOnce      sync.Once
	lazyReg      *registry
	lazySpecs    []*spec
	lazyNounUse  map[string]string
)

func initRegistry() {
	regOnce.Do(func() {
		all := catalog.All()
		specs := make([]*spec, 0, len(all))
		for _, c := range all {
			specs = append(specs, &spec{name: c.Name, scope: c.Scope, out: c.Out, wait: c.Wait, cmd: c})
		}
		nu := map[string]string{}
		for _, g := range catalog.Groups() {
			nu[g.Name] = g.Use
		}
		lazySpecs = specs
		lazyNounUse = nu
		lazyReg = newRegistry(specs)
	})
}

func getRegistry() *registry {
	initRegistry()
	return lazyReg
}

func getSpecs() []*spec {
	initRegistry()
	return lazySpecs
}

func getNounUse() map[string]string {
	initRegistry()
	return lazyNounUse
}

// invocation is one parsed command: the resolved route and its inputs.
type invocation struct {
	spec   *spec
	method string
	path   string
	query  url.Values
	body   []byte
	// set lists the flags given on the command line.
	set map[string]bool
	// vals holds every flag value by name.
	strs  map[string]*string
	ints  map[string]*int
	bools map[string]*bool
	// transfer flags
	file, output, contentType string
	plain                     bool
	noReconnect               bool
	shell                     string
	table                     bool
	wait                      bool
	// static site direct upload flags (`berth deploy --dir`)
	staticDir                string
	staticMessage            string
	patchFiles, patchDeletes []string
	noWait, asJSON           bool
}

// bind declares the spec's flags on fs and returns the invocation that reads them.
func (s *spec) bind(fs *flag.FlagSet) *invocation {
	in := &invocation{spec: s, query: url.Values{}, set: map[string]bool{}, strs: map[string]*string{}, ints: map[string]*int{}, bools: map[string]*bool{}}
	link := readProjectLink()
	declared := map[string]bool{}
	declare := func(name, usage, env string) {
		if declared[name] {
			panic("duplicate flag " + name + " in " + s.name)
		}
		declared[name] = true
		def := ""
		if env != "" {
			def = os.Getenv(env)
			if def == "" {
				switch env {
				case "BERTH_ORG":
					def = link.Org
				case "BERTH_PROJECT":
					def = link.Project
				case "BERTH_SERVICE":
					def = link.Service
				case "BERTH_ENV":
					def = link.Environment
				}
			}
		}
		in.strs[name] = fs.String(name, def, usage)
	}
	for _, p := range s.cmd.Params {
		switch p.In {
		case catalog.InPath:
			declare(p.Name, p.Usage, p.EnvDefault)
		case catalog.InQuery:
			if !declared[p.Name] {
				declare(p.Name, p.Usage, p.EnvDefault)
			}
		case catalog.InBody:
			if s.name == "static patch" && p.Name == "delete" {
				fs.Func("delete", "Path to remove (repeatable)", func(path string) error {
					in.patchDeletes = append(in.patchDeletes, path)
					return nil
				})
				continue
			}
			if declared[p.Name] {
				panic("duplicate flag " + p.Name + " in " + s.name)
			}
			usage := p.Usage
			if p.Required {
				usage += " (required)"
			}
			switch p.Kind {
			case catalog.KindInt:
				declared[p.Name] = true
				in.ints[p.Name] = fs.Int(p.Name, 0, usage)
			case catalog.KindBool:
				declared[p.Name] = true
				in.bools[p.Name] = fs.Bool(p.Name, false, usage)
			default:
				declared[p.Name] = false
				declare(p.Name, usage, p.EnvDefault)
			}
		case catalog.InData:
			in.strs[p.Name] = fs.String(p.Name, "", p.Usage)
		}
	}
	switch s.out {
	case outJSON:
		fs.BoolVar(&in.table, "table", false, "Print a table for people instead of JSON (lists: one row per item)")
	case outUpload:
		fs.StringVar(&in.file, "file", "", "File to upload (required)")
		fs.StringVar(&in.contentType, "content-type", "application/octet-stream", "Content-Type of the upload")
	case outDownload:
		fs.StringVar(&in.output, "output", "", "Write the content to this file instead of stdout")
	case outSSE:
		fs.BoolVar(&in.plain, "plain", false, "Print lines as text instead of JSON events")
		fs.BoolVar(&in.noReconnect, "no-reconnect", false, "Stop when the connection drops instead of resuming from the last line")
	case outTerminal:
		fs.StringVar(&in.shell, "shell", "", "sh, bash or ash (default: the first the image has)")
		// Service terminals accept --service/--env to pick the newest healthy instance when --instance is omitted.
		if declared["instance"] {
			if !declared["service"] {
				declare("service", "Service ID: open its newest healthy instance when --instance is not given (or BERTH_SERVICE)", "BERTH_SERVICE")
			}
			if !declared["env"] {
				declare("env", "Environment ID with --service (default production; or BERTH_ENV)", "BERTH_ENV")
			}
		}
	}
	if s.wait {
		fs.BoolVar(&in.wait, "wait", s.name == "static patch", "Follow the build log on stderr and exit non-zero unless the deployment goes live")
	}
	if s.name == "static patch" {
		fs.Func("file", "Add or replace path=localfile (repeatable)", func(value string) error {
			in.patchFiles = append(in.patchFiles, value)
			return nil
		})
		fs.StringVar(in.strs["message"], "m", "", "Deployment note")
		fs.BoolVar(&in.noWait, "no-wait", false, "Return the accepted deployment immediately")
		fs.BoolVar(&in.asJSON, "json", false, "Print deployment JSON instead of the live URL")
	}
	if s.name == "sandbox publish-static" {
		fs.StringVar(in.strs["project-id"], "project", "", "Destination project ID")
		fs.StringVar(in.strs["service-id"], "service", "", "Existing static service ID")
	}
	if s.name == "deployment create" {
		fs.StringVar(&in.staticDir, "dir", "", "Static site directory (respects .berthignore), archive or single file")
		fs.StringVar(&in.staticMessage, "message", "", "Optional message for a --dir static upload deployment")
	}
	return in
}

// resolve turns the parsed flags into the request. It is called once fs.Parse succeeded.
func (in *invocation) resolve(fs *flag.FlagSet) error {
	fs.Visit(func(f *flag.Flag) { in.set[f.Name] = true })
	// Both cannot come from stdin: the first read would swallow the second.
	if f, p := in.strs["file"], in.strs["passphrase-file"]; f != nil && p != nil && *f == "-" && *p == "-" {
		return errors.New("--file - and --passphrase-file - cannot both read stdin")
	}
	req, err := in.spec.cmd.Build(in.args())
	if err != nil {
		return err
	}
	if in.spec.out == outUpload && in.file == "" {
		return errors.New("--file is required")
	}
	in.method, in.path, in.query, in.body = req.Method, req.Path, req.Query, req.Body
	return nil
}

// args collects the given flags; file flags become loaders the catalog calls when it needs
// their content.
func (in *invocation) args() catalog.Args {
	args := catalog.Args{}
	for _, p := range in.spec.cmd.Params {
		if _, done := args[p.Name]; done {
			continue
		}
		if in.spec.name == "static patch" && p.Name == "delete" {
			if in.patchDeletes != nil {
				args[p.Name] = in.patchDeletes
			}
			continue
		}
		if p.File {
			if v := *in.strs[p.Name]; v != "" {
				args[p.Name] = in.loader(p.Name, v)
			}
			continue
		}
		if p.In == catalog.InPath {
			// An ID is read even when not typed: berth ssh --service fills --instance itself.
			args[p.Name] = *in.strs[p.Name]
			continue
		}
		if !in.given(p.Name) {
			continue
		}
		switch {
		case p.In == catalog.InBody && p.Kind == catalog.KindInt:
			args[p.Name] = *in.ints[p.Name]
		case p.In == catalog.InBody && p.Kind == catalog.KindBool:
			args[p.Name] = *in.bools[p.Name]
		case p.In == catalog.InBody && p.Kind == catalog.KindJSON:
			args[p.Name] = json.RawMessage(*in.strs[p.Name])
		default:
			args[p.Name] = *in.strs[p.Name]
		}
	}
	return args
}

func (in *invocation) loader(flag, path string) catalog.Loader {
	switch flag {
	case catalog.DataFileFlag:
		if in.spec.name == "static publish-files" || in.spec.name == "static patch" {
			return func() (any, error) { return readJSONFileLimit(path, 16) }
		}
		return func() (any, error) { return readJSONFile(path) }
	case "file":
		if in.spec.name == "org import" {
			return func() (any, error) { return readDocumentFile(path) }
		}
	case "content-file":
		return func() (any, error) { return readTextFile(path, 64<<10) }
	case "template-file":
		return func() (any, error) { return readTextFile(path, 256<<10) }
	case "token-env":
		return func() (any, error) { return readTokenEnv(path) }
	case "token-file":
		if in.spec.cmd.SecretInput {
			return func() (any, error) { return readToken(path) }
		}
	case "dir":
		limits := workerEditorLimits
		if in.given("app") && *in.bools["app"] {
			limits = workerAppLimits
		}
		return func() (any, error) {
			files, err := packWorkerDir(path, limits)
			if err != nil {
				return nil, err
			}
			return files, nil
		}
	}
	return func() (any, error) { return readValueFile(path) }
}

// given reports whether a flag was typed, or filled from its BERTH_* environment default.
func (in *invocation) given(flag string) bool {
	if in.spec.name == "sandbox publish-static" && (flag == "project-id" || flag == "service-id") && in.set[strings.TrimSuffix(flag, "-id")] {
		return true
	}
	if in.spec.name == "static patch" && flag == "message" && in.set["m"] {
		return true
	}
	if in.set[flag] {
		return true
	}
	for _, p := range in.spec.cmd.Params {
		if p.Name == flag && p.EnvDefault != "" {
			if v, ok := in.strs[flag]; ok && *v != "" {
				return true
			}
		}
	}
	return false
}

func (in *invocation) encodedBody() ([]byte, error) { return in.body, nil }

func (in *invocation) url() string {
	if len(in.query) == 0 {
		return in.path
	}
	return in.path + "?" + in.query.Encode()
}

func readJSONFile(p string) ([]byte, error) { return readJSONFileLimit(p, 12) }
func readJSONFileLimit(p string, mb int) ([]byte, error) {
	var r io.Reader
	if p == "-" {
		r = os.Stdin
	} else {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, (int64(mb)<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > mb<<20 || !json.Valid(b) {
		return nil, fmt.Errorf("request body must be valid JSON up to %d MiB", mb)
	}
	return b, nil
}

// readDocumentFile reads an export file (JSON or YAML) from a file or stdin.
func readDocumentFile(p string) (string, error) {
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
	b, err := io.ReadAll(io.LimitReader(r, (4<<20)+1))
	if err != nil {
		return "", err
	}
	if len(b) > 4<<20 {
		return "", errors.New("export files are limited to 4 MiB")
	}
	return string(b), nil
}

// registry resolves command words to specs: "service get", a single-word alias
// ("projects"), or the first word alone when a spec has that one-word name ("logs").
type registry struct {
	specs   []*spec
	byName  map[string]*spec
	byNoun  map[string][]*spec
	aliases map[string]*spec
}

func newRegistry(specs []*spec) *registry {
	r := &registry{specs: specs, byName: map[string]*spec{}, byNoun: map[string][]*spec{}, aliases: map[string]*spec{}}
	for _, s := range specs {
		if _, dup := r.byName[s.name]; dup {
			panic("duplicate command " + s.name)
		}
		r.byName[s.name] = s
		noun, _, _ := strings.Cut(s.name, " ")
		r.byNoun[noun] = append(r.byNoun[noun], s)
		for _, a := range s.cmd.Aliases {
			r.aliases[a] = s
		}
	}
	return r
}

// lookup returns the spec and how many words it consumed.
func (r *registry) lookup(args []string) (*spec, int) {
	if len(args) >= 2 && !strings.HasPrefix(args[1], "-") {
		if s, ok := r.byName[args[0]+" "+args[1]]; ok {
			return s, 2
		}
		if s, ok := r.aliases[args[0]+" "+args[1]]; ok {
			return s, 2
		}
	}
	if s, ok := r.byName[args[0]]; ok {
		return s, 1
	}
	if s, ok := r.aliases[args[0]]; ok {
		return s, 1
	}
	return nil, 0
}

func (r *registry) nouns() []string {
	out := make([]string, 0, len(r.byNoun))
	for n := range r.byNoun {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// help lists every command of a noun, or the nouns when noun is "".
func (r *registry) help(w io.Writer, noun string) error {
	if noun == "publish" {
		return publishCommand(context.Background(), []string{"--help"}, w, w)
	}
	if noun == "panel" {
		fmt.Fprint(w, panelHelp)
		return nil
	}
	if noun == "link" {
		fmt.Fprint(w, linkHelp)
		return nil
	}
	if noun == "status" {
		fmt.Fprint(w, statusHelp)
		return nil
	}
	if noun == "completion" {
		fmt.Fprint(w, completionHelp)
		return nil
	}
	nu := getNounUse()
	if noun == "" {
		fmt.Fprint(w, helpHeader)
		fmt.Fprintln(w, "Command groups (berth help <group> lists its commands):")
		for _, n := range r.nouns() {
			fmt.Fprintf(w, "  %-14s %s\n", n, nu[n])
		}
		fmt.Fprint(w, helpFooter)
		return nil
	}
	specs := r.byNoun[noun]
	if len(specs) == 0 {
		return fmt.Errorf("unknown command group %q; run berth help", noun)
	}
	fmt.Fprintf(w, "berth %s: %s\n\n", noun, nu[noun])
	if noun == "static" {
		fmt.Fprintln(w, "  static publish <file-or-dir>       Alias of berth publish (see berth help publish)")
	}
	for _, s := range specs {
		fmt.Fprintf(w, "  %-34s %s\n", s.name, s.cmd.Use)
		fmt.Fprintln(w, helpLines(s))
	}
	fmt.Fprintln(w, "\nEvery command also takes --panel URL (or BERTH_PANEL; otherwise uses the saved default) and --config-dir DIR (or BERTH_CONFIG_DIR).")
	return nil
}

// helpLines is a command's route, flags and scope as `berth help <group>` prints them.
func helpLines(s *spec) string {
	flags := []string{}
	for _, p := range s.cmd.Params {
		switch {
		case p.In == catalog.InPath:
			flags = append(flags, "--"+p.Name)
		case p.In == catalog.InQuery, p.In == catalog.InData, !p.Required:
			flags = append(flags, "[--"+p.Name+"]")
		default:
			flags = append(flags, "--"+p.Name)
		}
	}
	switch s.out {
	case outJSON:
		flags = append(flags, "[--table]")
	case outUpload:
		flags = append(flags, "--file", "[--content-type]")
	case outDownload:
		flags = append(flags, "[--output]")
	case outSSE:
		flags = append(flags, "[--plain]", "[--no-reconnect]")
	case outTerminal:
		flags = append(flags, "[--shell]")
		if strings.Contains(s.cmd.Path, "{instance}") {
			flags = append(flags, "[--service]", "[--env]")
		}
	}
	if s.name == "static patch" {
		flags = append(flags, "[--file path=localfile ...]", "[--no-wait]", "[--json]")
	}
	if s.wait {
		flags = append(flags, "[--wait]")
	}
	line := fmt.Sprintf("    %s %s", s.cmd.Method, s.cmd.Path)
	if len(flags) > 0 {
		line += "\n    " + strings.Join(flags, " ")
	}
	if s.scope != "" {
		line += "\n    scope: " + s.scope
	}
	return line
}
