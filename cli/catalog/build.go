// Package catalog is Berth's command table: every panel route a CLI or MCP client may call,
// with its parameters, scope and request-building rules. It reads no files, environment or
// standard input; callers pass values (and, for the CLI, file loaders) in Args.
package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A spec is one "<noun> <verb>" command: one panel route, the parameters that fill its path,
// query and JSON body, and how the answer is shown. Commands are data so that every route a
// CLI token may call (the panel's bearer scope table) has one line here and one table-driven test.
type spec struct {
	name               string // "service get"
	use                string
	method             string
	path               string // route under /api/v1; {x} is the value of --x
	cachedPlaceholders []string
	escaped            []string
	tail               string // final placeholder for a relative path spanning multiple segments
	query              []qparam
	body               []field
	// dataFile adds --data-file: a JSON object merged under the body flags.
	dataFile bool
	// rawBody accepts --data-file without the object requirement (arrays, strings).
	rawBody bool
	// emptyObject sends {} when no body flag was given (routes that read a JSON body).
	emptyObject bool
	out         OutKind
	scope       string
	aliases     []string
	// before adjusts the invocation after parameters are read (defaults, cross-field rules).
	before func(*invocation) error
	// wait adds --wait: follow the queued deployment to its outcome (deploy, rollback).
	wait bool
}

type qparam struct {
	flag, name, usage string
}

// Kind is the type of a parameter's value.
type Kind int

const (
	KindString Kind = iota
	KindInt
	KindBool
	KindJSON
	KindList
)

func (k Kind) String() string {
	return [...]string{"string", "int", "bool", "json", "list"}[k]
}

type field struct {
	flag, key, usage string
	kind             Kind
	required         bool
	// file marks a CLI flag that names a file; its Args value is a Loader.
	file bool
	// cliOnly marks a flag that only shapes what the CLI reads (worker save --app).
	cliOnly bool
}

// OutKind is how a command's answer is shown.
type OutKind int

const (
	OutJSON OutKind = iota
	OutText
	OutSSE
	OutDownload
	OutUpload
	OutTerminal
)

// invocation is one command being built: the resolved route and its inputs.
type invocation struct {
	spec   *spec
	method string
	path   string
	query  url.Values
	body   map[string]any
	// set lists the parameters given.
	set map[string]bool
}

// envDefaults are parameters a CLI shell session may pin with BERTH_* variables.
var envDefaults = map[string]string{"org": "BERTH_ORG", "project": "BERTH_PROJECT", "service": "BERTH_SERVICE", "env": "BERTH_ENV"}

var flagUsage = map[string]string{
	"path": "Relative file path in a static snapshot", "org": "Organization ID (or BERTH_ORG)", "project": "Project ID (or BERTH_PROJECT)", "service": "Service ID (or BERTH_SERVICE)",
	"env": "Environment ID (or BERTH_ENV)", "deployment": "Deployment ID", "node": "Node ID", "job": "Cron job ID", "run": "Cron run ID",
	"variable": "Variable ID", "domain": "Domain ID", "share": "Share link ID", "user": "User ID", "invitation": "Invitation ID",
	"bucket": "Bucket ID", "binding": "Binding ID", "replica": "Replica ID", "credential": "Registry credential ID", "template": "Template ID",
	"source": "Source service ID", "target": "Linked service ID", "token": "API token ID", "certificate": "Certificate request ID", "provider": "DNS provider ID",
	"revision": "Worker revision", "version": "Config version number", "id": "Message ID", "installation": "GitHub installation ID", "connection": "Git connection ID (gcn_...)",
	"queue": "Queue name", "key": "Key (percent-encoded on the wire)", "capability": "Capability name (cron, kv, queues, alarms, storage, d2, analytics, otel)",
	"instance": "Instance ID", "volume": "Volume name", "exclusion": "WAF exclusion ID", "kind": "Script kind (request, webhook or deploy)",
	"webhook": "Script webhook ID", "rule": "Alert rule ID", "monitor": "Uptime monitor ID", "drain": "Log drain ID", "import": "Database import ID",
	"trace": "Trace ID (hex)", "destination": "OTel destination ID", "issue": "Error issue ID", "sourcemap": "Source map artifact ID",
	"backup": "Backup ID", "restore": "Restore ID",
	"sandbox": "Sandbox ID (sbx_...)", "port": "Exposed container port number (e.g. 3000)", "snapshot": "Sandbox snapshot ID",
}

// IDUsage is the help text of an ID parameter such as "org".
func IDUsage(name string) string { return flagUsage[name] }

func scanPlaceholders(path string) []string {
	var out []string
	for i := 0; i < len(path); i++ {
		if path[i] != '{' {
			continue
		}
		start := i + 1
		j := start
		for j < len(path) && ((path[j] >= 'a' && path[j] <= 'z') || path[j] == '_') {
			j++
		}
		if j > start && j < len(path) && path[j] == '}' {
			out = append(out, path[start:j])
			i = j
		}
	}
	return out
}

func (s *spec) placeholders() []string {
	if s.cachedPlaceholders != nil {
		return s.cachedPlaceholders
	}
	return scanPlaceholders(s.path)
}

// Loader supplies the content of a file parameter (--data-file, --value-file, --dir, ...).
// Only the CLI passes loaders; the catalog calls one at the point the content is needed.
type Loader func() (any, error)

// Args are the given parameters by name. A name that is present was given. Values are
// strings, ints, bools, string lists, json.RawMessage or any JSON-decoded value; strict
// per-kind checks happen in Build.
type Args map[string]any

// DataParam is the request body parameter of commands that take a whole JSON body:
// --data-file on the CLI (a Loader), a JSON value over MCP.
const DataParam = "data"

// DataFileFlag is the CLI flag that fills DataParam from a file.
const DataFileFlag = "data-file"

// Build turns the given parameters into the request. Errors name the parameter as a CLI flag.
func (c Command) Build(args Args) (*Request, error) {
	s := c.spec
	in := &invocation{spec: s, method: s.method, query: url.Values{}, body: map[string]any{}, set: map[string]bool{}}
	for k := range args {
		in.set[k] = true
	}
	path := s.path
	for _, p := range s.placeholders() {
		v, err := stringArg(args, p)
		if err != nil {
			return nil, err
		}
		if v == "" {
			return nil, fmt.Errorf("--%s: ID is required", p)
		}
		if p == s.tail {
			v, err = escapeRelativePath(v)
			if err != nil {
				return nil, err
			}
		} else if contains(s.escaped, p) {
			if len(v) > 512 || strings.ContainsAny(v, "\r\n\x00") {
				return nil, fmt.Errorf("--%s: invalid value", p)
			}
			v = url.PathEscape(v)
		} else if err := ValidID(v); err != nil {
			return nil, fmt.Errorf("--%s: %w", p, err)
		}
		path = strings.ReplaceAll(path, "{"+p+"}", v)
	}
	in.path = path
	for _, q := range s.query {
		v, err := queryArg(args, q.flag)
		if err != nil {
			return nil, err
		}
		if v != "" {
			in.query.Set(q.name, v)
		}
	}
	if err := in.readData(args); err != nil {
		return nil, err
	}
	for _, f := range s.body {
		v, given := args[f.flag]
		if !given {
			if f.required && in.body[strings.SplitN(f.key, ".", 2)[0]] == nil {
				return nil, fmt.Errorf("--%s is required", f.flag)
			}
			continue
		}
		val, err := convert(f, v)
		if err != nil {
			return nil, err
		}
		setPath(in.body, f.key, val)
	}
	if s.before != nil {
		if err := s.before(in); err != nil {
			return nil, err
		}
	}
	body, err := in.encodedBody()
	if err != nil {
		return nil, err
	}
	return &Request{Method: in.method, Path: in.path, Query: in.query, Body: body, Out: s.out, CommandName: s.name}, nil
}

// readData fills the body from --data-file (a Loader) or the data parameter.
func (in *invocation) readData(args Args) error {
	s := in.spec
	if !s.dataFile && !s.rawBody {
		return nil
	}
	var raw json.RawMessage
	if v, ok := args[DataFileFlag]; ok {
		load, ok := v.(Loader)
		if !ok {
			return errors.New("--data-file: file parameters are only read by the CLI")
		}
		content, err := load()
		if err != nil {
			return err
		}
		b, ok := content.([]byte)
		if !ok {
			return errors.New("--data-file: loader returned no bytes")
		}
		raw = b
	} else if v, ok := args[DataParam]; ok {
		b, err := json.Marshal(v)
		if err != nil {
			return errors.New("data must be JSON")
		}
		raw = b
	} else {
		return nil
	}
	if s.rawBody && !s.dataFile {
		in.body = map[string]any{rawBodyKey: raw}
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		if _, file := args[DataFileFlag]; file {
			return errors.New("--data-file must hold a JSON object")
		}
		return errors.New("data must be a JSON object")
	}
	in.body = obj
	return nil
}

func stringArg(args Args, name string) (string, error) {
	v, ok := args[name]
	if !ok {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("--%s must be a string", name)
	}
	return s, nil
}

// queryArg accepts a string, or a number or bool that MCP clients send for counts and flags.
func queryArg(args Args, name string) (string, error) {
	v, ok := args[name]
	if !ok {
		return "", nil
	}
	switch x := v.(type) {
	case string:
		return x, nil
	case bool:
		return strconv.FormatBool(x), nil
	}
	if n, ok := integer(v); ok {
		return strconv.FormatInt(n, 10), nil
	}
	return "", fmt.Errorf("--%s must be a string", name)
}

// integer accepts the integer forms flags and JSON decoders produce.
func integer(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return int64(x), true
		}
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	}
	return 0, false
}

func convert(f field, v any) (any, error) {
	if f.file {
		if _, ok := v.(Loader); !ok {
			return nil, fmt.Errorf("--%s: file parameters are only read by the CLI", f.flag)
		}
		return v, nil
	}
	switch f.kind {
	case KindInt:
		n, ok := integer(v)
		if !ok {
			return nil, fmt.Errorf("--%s must be an integer", f.flag)
		}
		if int64(int(n)) != n {
			return nil, fmt.Errorf("--%s is out of range", f.flag)
		}
		return int(n), nil
	case KindBool:
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("--%s must be true or false", f.flag)
		}
		return b, nil
	case KindJSON:
		if raw, ok := v.(json.RawMessage); ok {
			raw = json.RawMessage(strings.TrimSpace(string(raw)))
			if !json.Valid(raw) {
				return nil, fmt.Errorf("--%s must be valid JSON", f.flag)
			}
			return raw, nil
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("--%s must be valid JSON", f.flag)
		}
		return json.RawMessage(b), nil
	case KindList:
		switch x := v.(type) {
		case string:
			return splitList(x), nil
		case []string:
			return trimList(x), nil
		case []any:
			items := make([]string, 0, len(x))
			for _, item := range x {
				s, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("--%s must be a list of strings", f.flag)
				}
				items = append(items, s)
			}
			return trimList(items), nil
		}
		return nil, fmt.Errorf("--%s must be a list of strings", f.flag)
	}
	s, ok := v.(string)
	if !ok {
		return nil, fmt.Errorf("--%s must be a string", f.flag)
	}
	return s, nil
}

func trimList(in []string) []string {
	items := []string{}
	for _, item := range in {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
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

// load runs a file parameter's Loader for a value the CLI read from a file.
func load(v any, flag string) (any, error) {
	l, ok := v.(Loader)
	if !ok {
		return nil, fmt.Errorf("--%s: file parameters are only read by the CLI", flag)
	}
	return l()
}

func contains(list []string, v string) bool {
	return slices.Contains(list, v)
}

var commitSHA = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// imageDigest is a cheap shape check; the panel validates the repository.
var imageDigest = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*@sha256:[0-9a-f]{64}$`)

// ValidID accepts the panel's ID alphabet: letters, digits, '_' and '-'.
func ValidID(id string) error {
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

func splitList(s string) []string {
	items := []string{}
	for item := range strings.SplitSeq(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

func isJSON(s string) bool { return json.Valid([]byte(s)) }

func rawJSON(s string) json.RawMessage { return json.RawMessage(strings.TrimSpace(s)) }
