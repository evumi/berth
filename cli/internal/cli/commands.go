package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
)

// A spec is one "<noun> <verb>" command: one panel route, the flags that fill its path, query
// and JSON body, and how the answer is shown. Commands are data so that every route a CLI token
// may call (the panel's bearer scope table) has one line here and one table-driven test.
type spec struct {
	name    string // "service get"
	use     string
	method  string
	path    string // route under /api/v1; {x} is the value of --x
	escaped []string
	query   []qparam
	body    []field
	// dataFile adds --data-file: a JSON object merged under the body flags.
	dataFile bool
	// rawBody accepts --data-file without the object requirement (arrays, strings).
	rawBody bool
	// emptyObject sends {} when no body flag was given (routes that read a JSON body).
	emptyObject bool
	out         outKind
	scope       string
	aliases     []string
	// before adjusts the invocation after flags are parsed (defaults, cross-field rules).
	before func(*invocation) error
	// wait adds --wait: follow the queued deployment to its outcome (deploy, rollback).
	wait bool
}

type qparam struct {
	flag, name, usage string
}

type kind int

const (
	kindString kind = iota
	kindInt
	kindBool
	kindJSON
	kindList
)

type field struct {
	flag, key, usage string
	kind             kind
	required         bool
}

type outKind int

const (
	outJSON outKind = iota
	outText
	outSSE
	outDownload
	outUpload
	outTerminal
)

// invocation is one parsed command: the resolved route and its inputs.
type invocation struct {
	spec   *spec
	method string
	path   string
	query  url.Values
	body   map[string]any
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
}

var placeholder = regexp.MustCompile(`\{([a-z_]+)\}`)

// Flags that take a default from the environment, so a shell session can pin its scope.
var envDefaults = map[string]string{"org": "BERTH_ORG", "project": "BERTH_PROJECT", "service": "BERTH_SERVICE", "env": "BERTH_ENV"}

var flagUsage = map[string]string{
	"org": "Organization ID (or BERTH_ORG)", "project": "Project ID (or BERTH_PROJECT)", "service": "Service ID (or BERTH_SERVICE)",
	"env": "Environment ID (or BERTH_ENV)", "deployment": "Deployment ID", "node": "Node ID", "job": "Cron job ID", "run": "Cron run ID",
	"variable": "Variable ID", "domain": "Domain ID", "share": "Share link ID", "user": "User ID", "invitation": "Invitation ID",
	"bucket": "Bucket ID", "binding": "Binding ID", "replica": "Replica ID", "credential": "Registry credential ID", "template": "Template ID",
	"target": "Linked service ID", "token": "API token ID", "certificate": "Certificate request ID", "provider": "DNS provider ID",
	"revision": "Worker revision", "version": "Config version number", "id": "Message ID", "installation": "GitHub installation ID",
	"queue": "Queue name", "key": "Key (percent-encoded on the wire)", "capability": "Capability name (cron, kv, queues, alarms, storage, d2)",
	"instance": "Instance ID", "volume": "Volume name",
}

func (s *spec) placeholders() []string {
	var out []string
	for _, m := range placeholder.FindAllStringSubmatch(s.path, -1) {
		out = append(out, m[1])
	}
	return out
}

// bind declares the spec's flags on fs and returns the invocation that reads them.
func (s *spec) bind(fs *flag.FlagSet) *invocation {
	in := &invocation{spec: s, query: url.Values{}, body: map[string]any{}, set: map[string]bool{}, strs: map[string]*string{}, ints: map[string]*int{}, bools: map[string]*bool{}}
	declared := map[string]bool{}
	declare := func(name, usage string) {
		if declared[name] {
			panic("duplicate flag " + name + " in " + s.name)
		}
		declared[name] = true
		def := ""
		if env, ok := envDefaults[name]; ok {
			def = os.Getenv(env)
		}
		in.strs[name] = fs.String(name, def, usage)
	}
	for _, p := range s.placeholders() {
		u := flagUsage[p]
		if u == "" {
			u = strings.ReplaceAll(p, "_", " ")
		}
		declare(p, u)
	}
	for _, q := range s.query {
		if !declared[q.flag] {
			declare(q.flag, q.usage)
		}
	}
	for _, f := range s.body {
		if declared[f.flag] {
			panic("duplicate flag " + f.flag + " in " + s.name)
		}
		usage := f.usage
		if f.required {
			usage += " (required)"
		}
		switch f.kind {
		case kindInt:
			declared[f.flag] = true
			in.ints[f.flag] = fs.Int(f.flag, 0, usage)
		case kindBool:
			declared[f.flag] = true
			in.bools[f.flag] = fs.Bool(f.flag, false, usage)
		default:
			declared[f.flag] = false
			declare(f.flag, usage)
		}
	}
	if s.dataFile || s.rawBody {
		in.strs["data-file"] = fs.String("data-file", "", "Read a JSON request body from a file (or - for stdin); body flags are merged on top")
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
		// Without --instance the newest healthy instance of --service (in --env) is opened.
		if !declared["service"] {
			declare("service", "Service ID: open its newest healthy instance when --instance is not given (or BERTH_SERVICE)")
		}
		if !declared["env"] {
			declare("env", "Environment ID with --service (default production; or BERTH_ENV)")
		}
	}
	if s.wait {
		fs.BoolVar(&in.wait, "wait", false, "Follow the build log on stderr and exit non-zero unless the deployment goes live")
	}
	return in
}

// resolve turns the parsed flags into the request. It is called once fs.Parse succeeded.
func (in *invocation) resolve(fs *flag.FlagSet) error {
	s := in.spec
	fs.Visit(func(f *flag.Flag) { in.set[f.Name] = true })
	in.method = s.method
	path := s.path
	for _, p := range s.placeholders() {
		v := *in.strs[p]
		if v == "" {
			return fmt.Errorf("--%s: ID is required", p)
		}
		if contains(s.escaped, p) {
			if len(v) > 512 || strings.ContainsAny(v, "\r\n\x00") {
				return fmt.Errorf("--%s: invalid value", p)
			}
			v = url.PathEscape(v)
		} else if err := validID(v); err != nil {
			return fmt.Errorf("--%s: %w", p, err)
		}
		path = strings.ReplaceAll(path, "{"+p+"}", v)
	}
	in.path = path
	for _, q := range s.query {
		if in.given(q.flag) {
			if v := *in.strs[q.flag]; v != "" {
				in.query.Set(q.name, v)
			}
		}
	}
	if p := in.strs["data-file"]; p != nil && *p != "" {
		raw, err := readJSONFile(*p)
		if err != nil {
			return err
		}
		if s.rawBody && !s.dataFile {
			in.body = map[string]any{rawBodyKey: json.RawMessage(raw)}
		} else {
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
				return errors.New("--data-file must hold a JSON object")
			}
			in.body = obj
		}
	}
	for _, f := range s.body {
		if !in.given(f.flag) {
			if f.required && in.body[strings.SplitN(f.key, ".", 2)[0]] == nil {
				return fmt.Errorf("--%s is required", f.flag)
			}
			continue
		}
		var v any
		switch f.kind {
		case kindInt:
			v = *in.ints[f.flag]
		case kindBool:
			v = *in.bools[f.flag]
		case kindJSON:
			raw := strings.TrimSpace(*in.strs[f.flag])
			if !json.Valid([]byte(raw)) {
				return fmt.Errorf("--%s must be valid JSON", f.flag)
			}
			v = json.RawMessage(raw)
		case kindList:
			var items []string
			for _, item := range strings.Split(*in.strs[f.flag], ",") {
				if item = strings.TrimSpace(item); item != "" {
					items = append(items, item)
				}
			}
			if items == nil {
				items = []string{}
			}
			v = items
		default:
			v = *in.strs[f.flag]
		}
		setPath(in.body, f.key, v)
	}
	if s.before != nil {
		if err := s.before(in); err != nil {
			return err
		}
	}
	if s.out == outUpload && in.file == "" {
		return errors.New("--file is required")
	}
	return nil
}

// given reports whether a flag was typed, or filled from its BERTH_* environment default.
func (in *invocation) given(flag string) bool {
	if in.set[flag] {
		return true
	}
	if _, ok := envDefaults[flag]; ok {
		if v, ok := in.strs[flag]; ok && *v != "" {
			return true
		}
	}
	return false
}

// rawBodyKey marks a body that is sent as it was read, not as an object.
const rawBodyKey = "\x00raw"

func (in *invocation) encodedBody() ([]byte, error) {
	if raw, ok := in.body[rawBodyKey]; ok {
		return raw.(json.RawMessage), nil
	}
	if len(in.body) == 0 {
		if in.spec.emptyObject {
			return []byte("{}"), nil
		}
		return nil, nil
	}
	return json.Marshal(in.body)
}

func (in *invocation) url() string {
	if len(in.query) == 0 {
		return in.path
	}
	return in.path + "?" + in.query.Encode()
}

// setPath writes v at a dotted key ("resources.memory_mb"), creating objects on the way.
func setPath(m map[string]any, key string, v any) {
	parts := strings.Split(key, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	m[parts[len(parts)-1]] = v
}

func readJSONFile(p string) ([]byte, error) {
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
	b, err := io.ReadAll(io.LimitReader(r, (12<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > 12<<20 || !json.Valid(b) {
		return nil, errors.New("request body must be valid JSON up to 12 MiB")
	}
	return b, nil
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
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
		noun := strings.SplitN(s.name, " ", 2)[0]
		r.byNoun[noun] = append(r.byNoun[noun], s)
		for _, a := range s.aliases {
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
	if noun == "panel" {
		fmt.Fprint(w, panelHelp)
		return nil
	}
	if noun == "" {
		fmt.Fprint(w, helpHeader)
		fmt.Fprintln(w, "Command groups (berth help <group> lists its commands):")
		for _, n := range r.nouns() {
			fmt.Fprintf(w, "  %-14s %s\n", n, nounUse[n])
		}
		fmt.Fprint(w, helpFooter)
		return nil
	}
	specs := r.byNoun[noun]
	if len(specs) == 0 {
		return fmt.Errorf("unknown command group %q; run berth help", noun)
	}
	fmt.Fprintf(w, "berth %s: %s\n\n", noun, nounUse[noun])
	for _, s := range specs {
		fmt.Fprintf(w, "  %-34s %s\n", s.name, s.use)
		flags := []string{}
		for _, p := range s.placeholders() {
			flags = append(flags, "--"+p)
		}
		for _, q := range s.query {
			flags = append(flags, "[--"+q.flag+"]")
		}
		for _, f := range s.body {
			name := "[--" + f.flag + "]"
			if f.required {
				name = "--" + f.flag
			}
			flags = append(flags, name)
		}
		if s.dataFile || s.rawBody {
			flags = append(flags, "[--data-file]")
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
			flags = append(flags, "[--shell]", "[--service]", "[--env]")
		}
		if s.wait {
			flags = append(flags, "[--wait]")
		}
		line := fmt.Sprintf("    %s %s", s.method, s.path)
		if len(flags) > 0 {
			line += "\n    " + strings.Join(flags, " ")
		}
		if s.scope != "" {
			line += "\n    scope: " + s.scope
		}
		fmt.Fprintln(w, line)
	}
	fmt.Fprintln(w, "\nEvery command also takes --panel URL (or BERTH_PANEL; otherwise uses the saved default) and --config-dir DIR (or BERTH_CONFIG_DIR).")
	return nil
}
