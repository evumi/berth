// Package berthjson parses a repository's berth.json (crons, predeploy, worker and resources) and, when there is
// none, the crons of a vercel.json (docs/PLATFORM-SERVICES.md §2). It is shared by the agent
// (fails a build early with the parse error) and the panel (stores the result with the
// deployment), using shared cron and queue limits.
package berthjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/cronexpr"
)

// File names, at the root of the build directory.
const (
	FileName   = "berth.json"
	VercelName = "vercel.json"
)

// Limits.
const (
	MaxFileBytes   = 64 << 10
	MaxCrons       = 20 // jobs per project (the panel's quota counts UI jobs too)
	MaxArgs        = 64
	MaxArgBytes    = 4096
	MaxPathBytes   = 2048
	DefaultTimeout = time.Hour
	MaxTimeout     = 24 * time.Hour
	// HTTP targets: the request timeout.
	DefaultHTTPTimeout = 30 * time.Second
	MaxHTTPTimeout     = 15 * time.Minute
	// Predeploy commands.
	DefaultPredeployTimeout = 30 * time.Minute
)

// Sources of a job definition.
const (
	SourceUI     = "ui"
	SourceBerth  = "berth.json"
	SourceVercel = "vercel.json"
)

// Target kinds.
const (
	KindCommand = "command"
	KindHTTP    = "http"
)

// Cron is one job as declared (or as the API takes it).
type Cron struct {
	Name     string   `json:"name"`
	Schedule string   `json:"schedule"`
	Kind     string   `json:"kind"`              // command | http
	Command  []string `json:"command,omitempty"` // command
	Path     string   `json:"path,omitempty"`    // http
	Method   string   `json:"method,omitempty"`  // http: POST (default) or GET
	// TimeoutSeconds: command default 1 h (max 24 h), http default 30 s (max 15 min).
	TimeoutSeconds int  `json:"timeout_seconds"`
	Previews       bool `json:"previews,omitempty"`
	// VercelAuth: send Authorization: Bearer $CRON_SECRET (vercel.json crons).
	VercelAuth bool `json:"vercel_auth,omitempty"`
}

// Config is what a deployment declares. It is stored with the deployment and applied when the
// deployment goes live.
type Config struct {
	WAF          *core.WAFRepo    `json:"waf,omitempty"`
	OTel         *core.ServiceOTel `json:"otel,omitempty"`
	Capabilities []string         `json:"capabilities,omitempty"`
	Queues       []Queue       `json:"queues,omitempty"`
	Buckets      []Bucket      `json:"buckets,omitempty"`
	Source       string        `json:"source"` // berth.json | vercel.json | "" (no file)
	Crons        []Cron        `json:"crons"`
	Predeploy    []string      `json:"predeploy,omitempty"`
	// Worker configures a Git-sourced (full-stack) Worker's build; other services ignore it.
	Worker *WorkerApp `json:"worker,omitempty"`
	// Static configures a zero-container static site's build and edge serving rules.
	Static *StaticApp `json:"static,omitempty"`
}

// StaticApp is berth.json's "static" section. Pointer booleans distinguish omitted fields from explicit false.
type StaticApp struct {
	OutputDir    string                `json:"output_dir,omitempty"`
	BuildCommand []string              `json:"build_command,omitempty"`
	SPAFallback  *bool                 `json:"spa_fallback,omitempty"`
	CleanURLs    *bool                 `json:"clean_urls,omitempty"`
	NotFoundPage string                `json:"not_found_page,omitempty"`
	Redirects    []core.StaticRedirect `json:"redirects,omitempty"`
	Headers      []core.StaticHeader   `json:"headers,omitempty"`
}

// Worker app frameworks. A preset only supplies defaults; every field can be set explicitly.
const (
	FrameworkTanStackStart = "tanstack-start"
	FrameworkCustom        = "custom"
)

// WorkerApp is berth.json's "worker" section. Paths are relative to the build directory.
type WorkerApp struct {
	Framework string `json:"framework"`
	// Build is an argv run after `bun install --frozen-lockfile`; default bun run build.
	Build []string `json:"build,omitempty"`
	// Entry's default export is { fetch } or a fetch function (request, env, ctx).
	Entry string `json:"entry"`
	// Assets is a directory of static files served before Entry; optional.
	Assets string `json:"assets,omitempty"`
	// Events exports queue / alarm / scheduled handlers for /__berth/events; optional.
	Events string `json:"events,omitempty"`
	// Interceptor exports default / onStart / onStop / onError, as __interceptor__.ts; optional.
	Interceptor string `json:"interceptor,omitempty"`
}

var appPathRE = regexp.MustCompile(`^[A-Za-z0-9_@][A-Za-z0-9_.@-]*(/[A-Za-z0-9_@][A-Za-z0-9_.@-]*)*$`)

// ValidAppPath reports whether p is a clean relative path inside the build directory that does
// not reach the platform's .berth overlay.
func ValidAppPath(p string) bool {
	if len(p) > 256 || !appPathRE.MatchString(p) || p == ".berth" || strings.HasPrefix(p, ".berth/") {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func parseWorkerApp(raw json.RawMessage) (*WorkerApp, error) {
	var w WorkerApp
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&w); err != nil {
		return nil, ferr("worker", "%s", jsonErr(err))
	}
	switch w.Framework {
	case FrameworkTanStackStart:
		if w.Entry == "" {
			w.Entry = "dist/server/server.js"
		}
		if w.Assets == "" {
			w.Assets = "dist/client"
		}
	case FrameworkCustom:
		if w.Entry == "" {
			return nil, ferr("worker.entry", "is required for a custom framework")
		}
	case "":
		return nil, ferr("worker.framework", "is required (%s or %s)", FrameworkTanStackStart, FrameworkCustom)
	default:
		return nil, ferr("worker.framework", "must be %s or %s", FrameworkTanStackStart, FrameworkCustom)
	}
	if w.Build == nil {
		w.Build = []string{"bun", "run", "build"}
	}
	if err := validArgv(w.Build, "worker.build"); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		name, path string
		module     bool
	}{{"entry", w.Entry, true}, {"assets", w.Assets, false}, {"events", w.Events, true}, {"interceptor", w.Interceptor, true}} {
		if f.path == "" {
			continue
		}
		if !ValidAppPath(f.path) {
			return nil, ferr("worker."+f.name, "must be a relative path inside the repository, outside .berth")
		}
		if f.module && !strings.HasSuffix(f.path, ".js") && !strings.HasSuffix(f.path, ".mjs") && !strings.HasSuffix(f.path, ".ts") {
			return nil, ferr("worker."+f.name, "must be a .js, .mjs or .ts module")
		}
	}
	return &w, nil
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

// ValidName reports whether name is a valid job name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// FieldError names the offending input ("crons[1].schedule").
type FieldError struct {
	Field string
	Msg   string
}

func (e *FieldError) Error() string {
	if e.Field == "" {
		return e.Msg
	}
	return e.Field + ": " + e.Msg
}

func ferr(field, format string, a ...any) error {
	return &FieldError{Field: field, Msg: fmt.Sprintf(format, a...)}
}

// Parse reads the build directory's files: berth.json when present (vercel.json is then
// ignored), else the crons of vercel.json. Absent files (nil) give an empty Config. Errors
// name the file and are safe to show.
func Parse(berth, vercel []byte, haveBerth, haveVercel bool) (*Config, error) {
	switch {
	case haveBerth:
		c, err := ParseBerth(berth)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", FileName, err)
		}
		return c, nil
	case haveVercel:
		c, err := ParseVercel(vercel)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", VercelName, err)
		}
		return c, nil
	}
	return &Config{Crons: []Cron{}}, nil
}

type rawCron struct {
	Name     string          `json:"name"`
	Schedule string          `json:"schedule"`
	Command  []string        `json:"command"`
	Path     string          `json:"path"`
	Method   string          `json:"method"`
	Timeout  json.RawMessage `json:"timeout"`
	Previews bool            `json:"previews"`
}

// ParseBerth parses berth.json. Unknown top-level keys are ignored (other platform features
// read them); inside a cron entry they are an error (a typo would silently do nothing).
func ParseBerth(b []byte) (*Config, error) {
	if len(b) > MaxFileBytes {
		return nil, fmt.Errorf("larger than %d KB", MaxFileBytes>>10)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, fmt.Errorf("not a JSON object: %s", jsonErr(err))
	}
	if top == nil {
		return nil, errors.New("not a JSON object")
	}
	c := &Config{Source: SourceBerth, Crons: []Cron{}}
	if raw, ok := top["waf"]; ok && !isNull(raw) {
		var w core.WAFRepo
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if d.Decode(&w) != nil {
			return nil, ferr("waf", "invalid configuration")
		}
		if err := w.Validate(); err != nil {
			return nil, ferr("waf", "invalid configuration")
		}
		c.WAF = &w
	}
	if raw, ok := top["otel"]; ok && !isNull(raw) {
		var o core.ServiceOTel
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&o); err != nil {
			return nil, ferr("otel", "%s", jsonErr(err))
		}
		if o.SamplingScript != "" || o.AlertScript != "" || o.ErrorGroupScript != "" {
			return nil, ferr("otel", "hook scripts must be configured in Berth settings, not berth.json")
		}
		norm, err := core.NormalizeServiceOTel(&o)
		if err != nil {
			return nil, ferr("otel", "%s", err.Error())
		}
		c.OTel = norm
	}
	if err := parseResources(top, c); err != nil {
		return nil, err
	}
	if raw, ok := top["crons"]; ok && !isNull(raw) {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, ferr("crons", "must be an array")
		}
		if len(items) > MaxCrons {
			return nil, ferr("crons", "at most %d jobs", MaxCrons)
		}
		seen := map[string]bool{}
		for i, it := range items {
			f := fmt.Sprintf("crons[%d]", i)
			var rc rawCron
			dec := json.NewDecoder(bytes.NewReader(it))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&rc); err != nil {
				return nil, ferr(f, "%s", jsonErr(err))
			}
			cr := Cron{Name: rc.Name, Schedule: rc.Schedule, Command: rc.Command, Path: rc.Path, Method: rc.Method, Previews: rc.Previews}
			switch {
			case len(rc.Command) > 0 && rc.Path != "":
				return nil, ferr(f, "set either command or path, not both")
			case len(rc.Command) > 0:
				cr.Kind = KindCommand
			case rc.Path != "":
				cr.Kind = KindHTTP
			case rc.Command != nil:
				return nil, ferr(f+".command", "must not be empty")
			default:
				return nil, ferr(f, "set command (an argv array) or path")
			}
			if len(rc.Timeout) > 0 && !isNull(rc.Timeout) {
				d, err := parseTimeout(rc.Timeout)
				if err != nil {
					return nil, ferr(f+".timeout", "%s", err.Error())
				}
				cr.TimeoutSeconds = int(d / time.Second)
			}
			if err := Validate(&cr, f); err != nil {
				return nil, err
			}
			if seen[cr.Name] {
				return nil, ferr(f+".name", "%q is used twice", cr.Name)
			}
			seen[cr.Name] = true
			c.Crons = append(c.Crons, cr)
		}
	}
	if raw, ok := top["predeploy"]; ok && !isNull(raw) {
		var argv []string
		if err := json.Unmarshal(raw, &argv); err != nil {
			return nil, ferr("predeploy", "must be an array of strings (an argv, not a shell string)")
		}
		if err := validArgv(argv, "predeploy"); err != nil {
			return nil, err
		}
		c.Predeploy = argv
	}
	if raw, ok := top["worker"]; ok && !isNull(raw) {
		w, err := parseWorkerApp(raw)
		if err != nil {
			return nil, err
		}
		c.Worker = w
	}
	if raw, ok := top["static"]; ok && !isNull(raw) {
		st, err := parseStaticApp(raw)
		if err != nil {
			return nil, err
		}
		c.Static = st
	}
	return c, nil
}

func parseStaticApp(raw json.RawMessage) (*StaticApp, error) {
	var s StaticApp
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, ferr("static", "%s", jsonErr(err))
	}
	if s.OutputDir != "" && s.OutputDir != "." {
		if !ValidAppPath(s.OutputDir) {
			return nil, ferr("static.output_dir", "must be a clean relative path without ..")
		}
	}
	if s.BuildCommand != nil {
		if err := validArgv(s.BuildCommand, "static.build_command"); err != nil {
			return nil, err
		}
	}
	if s.NotFoundPage != "" {
		if err := validPath(s.NotFoundPage); err != nil {
			return nil, ferr("static.not_found_page", "%s", err.Error())
		}
	}
	if len(s.Redirects) > 200 {
		return nil, ferr("static.redirects", "at most 200 redirect rules")
	}
	for i, r := range s.Redirects {
		f := fmt.Sprintf("static.redirects[%d]", i)
		if err := validPath(r.From); err != nil {
			return nil, ferr(f+".from", "%s", err.Error())
		}
		if strings.TrimSpace(r.To) == "" || len(r.To) > MaxPathBytes {
			return nil, ferr(f+".to", "must be non-empty and under %d bytes", MaxPathBytes)
		}
		switch r.Status {
		case 0, 200, 301, 302, 307, 308, 404:
		default:
			return nil, ferr(f+".status", "must be 200, 301, 302, 307, 308 or 404")
		}
		if r.Status == 200 && (!strings.HasPrefix(r.To, "/") || strings.HasPrefix(r.To, "//")) {
			return nil, ferr(f+".to", "200 rewrites must target a same-site path starting with /")
		}
	}
	if len(s.Headers) > 100 {
		return nil, ferr("static.headers", "at most 100 header rule groups")
	}
	for i, h := range s.Headers {
		f := fmt.Sprintf("static.headers[%d]", i)
		if err := validPath(h.Path); err != nil {
			return nil, ferr(f+".path", "%s", err.Error())
		}
		if len(h.Headers) == 0 {
			return nil, ferr(f+".headers", "must specify at least one header")
		}
	}
	return &s, nil
}

// ParseVercel reads the crons of a vercel.json ({path, schedule}); everything else in it is
// ignored. Jobs are named after their path and called with GET and Authorization: Bearer
// $CRON_SECRET, as Vercel does.
func ParseVercel(b []byte) (*Config, error) {
	if len(b) > MaxFileBytes {
		return nil, fmt.Errorf("larger than %d KB", MaxFileBytes>>10)
	}
	var top struct {
		Crons json.RawMessage `json:"crons"`
	}
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, fmt.Errorf("not a JSON object: %s", jsonErr(err))
	}
	c := &Config{Source: SourceVercel, Crons: []Cron{}}
	if len(top.Crons) == 0 || isNull(top.Crons) {
		return c, nil
	}
	var items []struct {
		Path     string `json:"path"`
		Schedule string `json:"schedule"`
	}
	if err := json.Unmarshal(top.Crons, &items); err != nil {
		return nil, ferr("crons", "must be an array of {path, schedule}")
	}
	if len(items) > MaxCrons {
		return nil, ferr("crons", "at most %d jobs", MaxCrons)
	}
	seen := map[string]int{}
	for i, it := range items {
		f := fmt.Sprintf("crons[%d]", i)
		if it.Path == "" {
			return nil, ferr(f+".path", "is required")
		}
		name := vercelName(it.Path)
		seen[name]++
		if n := seen[name]; n > 1 {
			name = trimName(name, 60) + "-" + strconv.Itoa(n)
		}
		cr := Cron{Name: name, Schedule: it.Schedule, Kind: KindHTTP, Path: it.Path, Method: "GET", VercelAuth: true}
		if err := Validate(&cr, f); err != nil {
			return nil, err
		}
		c.Crons = append(c.Crons, cr)
	}
	return c, nil
}

var nonName = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// vercelName derives a job name from a path: /api/cron/digest?x=1 → api-cron-digest.
func vercelName(p string) string {
	p, _, _ = strings.Cut(p, "?")
	n := strings.Trim(nonName.ReplaceAllString(p, "-"), "-._")
	if n == "" {
		n = "root"
	}
	return trimName(n, 63)
}

func trimName(n string, max int) string {
	if len(n) > max {
		n = strings.TrimRight(n[:max], "-._")
	}
	return n
}

// Validate checks and normalizes a job definition (defaults for method and timeout). field
// prefixes error fields ("" for the API's top level).
func Validate(c *Cron, field string) error {
	pre := field
	if pre != "" {
		pre += "."
	}
	c.Name = strings.TrimSpace(c.Name)
	if !nameRE.MatchString(c.Name) {
		return ferr(pre+"name", "must be 1-63 letters, digits, '_', '.' or '-', starting with a letter or digit")
	}
	if _, err := cronexpr.Parse(c.Schedule); err != nil {
		return ferr(pre+"schedule", "%s", err.Error())
	}
	c.Schedule = strings.Join(strings.Fields(c.Schedule), " ")
	switch c.Kind {
	case KindCommand:
		if c.Path != "" || c.Method != "" || c.VercelAuth {
			return ferr(pre+"path", "a command job has no path or method")
		}
		if err := validArgv(c.Command, pre+"command"); err != nil {
			return err
		}
		if c.TimeoutSeconds == 0 {
			c.TimeoutSeconds = int(DefaultTimeout / time.Second)
		}
		if c.TimeoutSeconds < 1 || c.TimeoutSeconds > int(MaxTimeout/time.Second) {
			return ferr(pre+"timeout", "must be between 1 second and 24 hours")
		}
	case KindHTTP:
		if len(c.Command) > 0 {
			return ferr(pre+"command", "an HTTP job has no command")
		}
		if err := validPath(c.Path); err != nil {
			return ferr(pre+"path", "%s", err.Error())
		}
		c.Method = strings.ToUpper(strings.TrimSpace(c.Method))
		if c.Method == "" {
			c.Method = "POST"
		}
		if c.Method != "POST" && c.Method != "GET" {
			return ferr(pre+"method", "must be POST or GET")
		}
		if c.TimeoutSeconds == 0 {
			c.TimeoutSeconds = int(DefaultHTTPTimeout / time.Second)
		}
		if c.TimeoutSeconds < 1 || c.TimeoutSeconds > int(MaxHTTPTimeout/time.Second) {
			return ferr(pre+"timeout", "must be between 1 second and 15 minutes for an HTTP job")
		}
	default:
		return ferr(pre+"kind", "must be command or http")
	}
	return nil
}

func validArgv(argv []string, field string) error {
	if len(argv) == 0 {
		return ferr(field, "must not be empty")
	}
	if len(argv) > MaxArgs {
		return ferr(field, "at most %d arguments", MaxArgs)
	}
	for i, a := range argv {
		if len(a) > MaxArgBytes || strings.ContainsRune(a, 0) || !utf8.ValidString(a) {
			return ferr(fmt.Sprintf("%s[%d]", field, i), "must be valid UTF-8 without NUL, at most %d bytes", MaxArgBytes)
		}
	}
	if strings.TrimSpace(argv[0]) == "" {
		return ferr(field+"[0]", "the program must not be empty")
	}
	return nil
}

func validPath(p string) error {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return errors.New("must start with a single /")
	}
	if len(p) > MaxPathBytes {
		return fmt.Errorf("at most %d bytes", MaxPathBytes)
	}
	for _, r := range p {
		if r <= ' ' || r == 0x7f || r == '#' || r == '\\' {
			return errors.New("must not contain spaces, control characters, '#' or '\\'")
		}
	}
	return nil
}

// parseTimeout accepts "1h", "30m", "90s" (Go durations) or a number of seconds.
func parseTimeout(raw json.RawMessage) (time.Duration, error) {
	var n float64
	if err := json.Unmarshal(raw, &n); err == nil {
		if n < 1 || n != float64(int64(n)) {
			return 0, errors.New("must be a whole number of seconds, at least 1")
		}
		return time.Duration(n) * time.Second, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, errors.New(`must be a duration like "30m" or a number of seconds`)
	}
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil || d < time.Second || d%time.Second != 0 {
		return 0, errors.New(`must be a duration like "30m" or "1h" (whole seconds, at least 1s)`)
	}
	return d, nil
}

func isNull(b json.RawMessage) bool { return string(bytes.TrimSpace(b)) == "null" }

func jsonErr(err error) string {
	if se, ok := errors.AsType[*json.SyntaxError](err); ok {
		return fmt.Sprintf("invalid JSON at byte %d", se.Offset)
	}
	if te, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		if te.Field != "" {
			return fmt.Sprintf("%s has the wrong type (want %s)", te.Field, te.Type)
		}
		return fmt.Sprintf("wrong type (want %s)", te.Type)
	}
	msg := err.Error()
	msg = strings.TrimPrefix(msg, "json: ")
	return msg
}
