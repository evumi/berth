package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"mime"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/evumi/berth/cli/catalog"
	"github.com/evumi/berth/cli/internal/link"
)

//go:fix inline
func ptr[T any](v T) *T { return new(v) }

func obj(props map[string]any, required ...string) map[string]any {
	out := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

func prop(typ any, desc string) map[string]any {
	p := map[string]any{"description": desc}
	if typ != nil {
		p["type"] = typ
	}
	return p
}

func (s *server) register(srv *mcp.Server) {
	s.registerTools(srv)
	s.registerResources(srv)
	s.registerPrompts(srv)
}

type staticToolMeta struct {
	readOnlyAnn    *mcp.ToolAnnotations
	contextTool    *mcp.Tool
	searchTool     *mcp.Tool
	readTool       *mcp.Tool
	writeTool      *mcp.Tool
	diagnoseTool   *mcp.Tool
	overviewTool   *mcp.Tool
	deployLocal    *mcp.Tool
	deployRemote   *mcp.Tool
	logsDefault    *mcp.Tool
	publishLocal   *mcp.Tool
	publishRemote  *mcp.Tool
	deployCmd      catalog.Command
	logsCmd        catalog.Command
}

var (
	staticMetaOnce sync.Once
	staticMeta     staticToolMeta
)

func rawSchema(v map[string]any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return json.RawMessage(b)
}

func buildStaticMeta() {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: new(false), IdempotentHint: true, OpenWorldHint: new(false)}
	callProps := func(write bool) map[string]any {
		p := map[string]any{
			"command":  prop("string", `Catalog command, e.g. "service get"`),
			"args":     prop("object", "Parameters by CLI flag name"),
			"path":     prop("string", "Fallback: /api/v1-relative path"),
			"query":    prop("object", "Query parameters for path"),
			"truncate": prop("boolean", "false returns the full result (bounded)"),
		}
		if write {
			p["method"] = map[string]any{"type": "string", "enum": []string{"POST", "PUT", "PATCH", "DELETE"}, "description": "Method for path"}
			p["body"] = prop(nil, "JSON body for path")
		}
		return p
	}
	read := callProps(false)
	read["calls"] = map[string]any{"type": "array", "maxItems": maxBatch, "description": "Batch of {command, args} or {path, query}",
		"items": obj(map[string]any{"command": prop("string", ""), "args": prop("object", ""), "path": prop("string", ""), "query": prop("object", "")})}

	create, _ := catalog.Lookup("deployment create")
	logsCmd, _ := catalog.Lookup("logs")

	buildDeployTool := func(defSec, maxSec int) *mcp.Tool {
		s := &server{}
		deploy := s.schema(create, nil)
		props := deploy["properties"].(map[string]any)
		props["rollback_of"] = prop("string", "Deployment ID to roll back to (then only org is needed)")
		props["wait"] = prop("boolean", "Follow until it ends (default true)")
		props["timeout_seconds"] = prop("integer", fmt.Sprintf("Stop following after this (default %d, at most %d)", defSec, maxSec))
		props["log_lines"] = prop("integer", "Build log lines to return (default 80)")
		delete(deploy, "required")
		return &mcp.Tool{Name: toolDeploy, InputSchema: rawSchema(deploy),
			Annotations: &mcp.ToolAnnotations{Title: "Deploy", DestructiveHint: new(true), IdempotentHint: false, OpenWorldHint: new(false)},
			Description: "Deploy a service (or roll back) and follow it to the end. Cancelling stops following, not the deployment."}
	}

	buildLogsTool := func() *mcp.Tool {
		s := &server{}
		logSchema := s.schema(logsCmd, nil)
		lp := logSchema["properties"].(map[string]any)
		delete(lp, "follow")
		lp["tail"] = prop("integer", "Lines (default 200, at most 2000)")
		lp["deployment"] = prop("string", "Read this deployment's stored build log instead")
		delete(logSchema, "required")
		return &mcp.Tool{Name: toolLogs, Annotations: readOnly, InputSchema: rawSchema(logSchema),
			Description: "Recent container logs of a service, or a deployment's build log. Bounded; never follows."}
	}

	staticMeta = staticToolMeta{
		readOnlyAnn: readOnly,
		contextTool: &mcp.Tool{Name: toolContext, Annotations: readOnly, InputSchema: rawSchema(obj(map[string]any{})),
			Description: "Who you are on this Berth panel: user, granted organizations and scopes, defaults, server mode."},
		searchTool: &mcp.Tool{Name: toolSearch, Annotations: readOnly,
			Description: "Find Berth commands with their parameters, scope and tool. Empty query and group list the groups.",
			InputSchema: rawSchema(obj(map[string]any{
				"query":  prop("string", "Keywords"),
				"group":  prop("string", `Command group, e.g. "service"`),
				"method": prop("string", "GET, POST, PUT, PATCH or DELETE"),
				"limit":  prop("integer", "Default 20, at most 50"),
			}))},
		readTool: &mcp.Tool{Name: toolRead, Annotations: readOnly, InputSchema: rawSchema(obj(read)),
			Description: "Run a read-only (GET) Berth command: {command, args}, {path, query}, or up to 10 at once in calls."},
		writeTool: &mcp.Tool{Name: toolWrite, InputSchema: rawSchema(obj(callProps(true))),
			Annotations: &mcp.ToolAnnotations{Title: "Change Berth", DestructiveHint: new(true), IdempotentHint: false, OpenWorldHint: new(false)},
			Description: "Run a Berth command that changes something: {command, args} or {method, path, query, body}. One change per call."},
		diagnoseTool: &mcp.Tool{Name: toolDiagnose, Annotations: readOnly,
			Description: "Diagnose a deployment or service in one parallel turn: deployment, build log tail, service check, stderr logs.",
			InputSchema: rawSchema(obj(map[string]any{
				"org":        prop("string", "Org ID"),
				"deployment": prop("string", "Deployment ID"),
				"service":    prop("string", "Service ID"),
				"env":        prop("string", "Env ID"),
				"log_lines":  prop("integer", "Build log lines (default 80, max 500)"),
			}))},
		overviewTool: &mcp.Tool{Name: toolOverview, Annotations: readOnly,
			Description: "Read-only org/project snapshot in one parallel turn: projects, services, and domains.",
			InputSchema: rawSchema(obj(map[string]any{
				"org":     prop("string", "Org ID"),
				"project": prop("string", "Project ID"),
				"env":     prop("string", "Env ID"),
			}))},
		deployLocal:   buildDeployTool(900, 1800),
		deployRemote:  buildDeployTool(600, 600),
		logsDefault:   buildLogsTool(),
		publishLocal:  buildStaticToolDescriptor(SurfaceLocal, 1800),
		publishRemote: buildStaticToolDescriptor(SurfaceRemote, 600),
		deployCmd:     create,
		logsCmd:       logsCmd,
	}
}

func (s *server) registerTools(srv *mcp.Server) {
	staticMetaOnce.Do(buildStaticMeta)
	// Every tool sets all four hints (TestEveryToolIsAnnotated). The panel is the only
	// world the tools touch, so none is open-world.
	srv.AddTool(staticMeta.contextTool, s.handle(s.context))
	srv.AddTool(staticMeta.searchTool, s.handle(s.searchTool))
	srv.AddTool(staticMeta.readTool, s.handle(s.readTool))
	srv.AddTool(staticMeta.diagnoseTool, s.handle(func(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (*result, error) {
		return s.diagnoseTool(ctx, req, args)
	}))
	srv.AddTool(staticMeta.overviewTool, s.handle(func(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (*result, error) {
		return s.overviewTool(ctx, req, args)
	}))

	var defs map[string]string
	if s.hasDefaults {
		defs = s.defaults(context.Background())
	}

	if !s.opts.ReadOnly {
		s.registerStaticTool(srv)
		srv.AddTool(staticMeta.writeTool, s.handle(s.writeTool))
		if len(defs) == 0 {
			if s.opts.Surface == SurfaceRemote {
				srv.AddTool(staticMeta.deployRemote, s.handle(s.deployTool))
			} else {
				srv.AddTool(staticMeta.deployLocal, s.handle(s.deployTool))
			}
		} else {
			deploy := s.schema(staticMeta.deployCmd, defs)
			props := deploy["properties"].(map[string]any)
			props["rollback_of"] = prop("string", "Deployment ID to roll back to (then only org is needed)")
			props["wait"] = prop("boolean", "Follow until it ends (default true)")
			props["timeout_seconds"] = prop("integer", fmt.Sprintf("Stop following after this (default %d, at most %d)", int(s.deployDefault.Seconds()), int(s.deployMax.Seconds())))
			props["log_lines"] = prop("integer", "Build log lines to return (default 80)")
			delete(deploy, "required")
			srv.AddTool(&mcp.Tool{Name: toolDeploy, InputSchema: deploy,
				Annotations: staticMeta.deployLocal.Annotations,
				Description: staticMeta.deployLocal.Description}, s.handle(s.deployTool))
		}
	}
	if len(defs) == 0 {
		srv.AddTool(staticMeta.logsDefault, s.handle(s.logsTool))
	} else {
		logSchema := s.schema(staticMeta.logsCmd, defs)
		lp := logSchema["properties"].(map[string]any)
		delete(lp, "follow")
		lp["tail"] = prop("integer", "Lines (default 200, at most 2000)")
		lp["deployment"] = prop("string", "Read this deployment's stored build log instead")
		delete(logSchema, "required")
		srv.AddTool(&mcp.Tool{Name: toolLogs, Annotations: staticMeta.readOnlyAnn, InputSchema: logSchema,
			Description: staticMeta.logsDefault.Description}, s.handle(s.logsTool))
	}
}

// result is what a command returns: the answer and the CLI command that does the same.
type result struct {
	Status    int    `json:"status"`
	Command   string `json:"command,omitempty"`
	CLI       string `json:"cli,omitempty"`
	Data      any    `json:"data,omitempty"`
	Truncated bool   `json:"truncated"`
	Hint      string `json:"hint,omitempty"`
	Note      string `json:"note,omitempty"`
	// text is a text answer, sent as the text content.
	text    string
	isError bool
}

type handler func(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (*result, error)

// handle decodes the arguments and turns the outcome into a tool result; errors become tool
// errors the model can read and correct.
func (s *server) handle(h handler) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := map[string]any{}
		if raw := req.Params.Arguments; len(raw) > 0 && string(raw) != "null" {
			d := json.NewDecoder(bytes.NewReader(raw))
			d.UseNumber()
			if d.Decode(&args) != nil {
				return errorResult(errors.New("arguments must be a JSON object")), nil
			}
		}
		r, err := h(ctx, req, args)
		if err != nil {
			return errorResult(err), nil
		}
		out := &mcp.CallToolResult{StructuredContent: r, IsError: r.isError}
		if r.text != "" {
			out.Content = []mcp.Content{&mcp.TextContent{Text: r.text}}
		} else {
			out.Content = []mcp.Content{&mcp.TextContent{Text: jsonText(r)}}
		}
		return out, nil
	}
}

// jsonText is v as compact JSON without HTML escaping (models read "<redacted>", not "\u003c").
func jsonText(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

func errorResult(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: sanitize(err.Error())}}}
}

// pinned are the defaults the user set for the whole session (BERTH_*).
func (s *server) pinned(ctx context.Context) map[string]string {
	out := map[string]string{}
	for k, v := range s.opts.Defaults(ctx) {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

// linked are the values the project link adds next to the IDs in given.
func (s *server) linked(ctx context.Context, given link.IDs) link.IDs {
	if s.opts.Linked == nil {
		return given
	}
	m := s.opts.Linked(ctx)
	return link.IDs{Org: m["org"], Project: m["project"], Service: m["service"], Env: m["env"]}.Fill(given)
}

// defaults are the values a call that names nothing gets.
func (s *server) defaults(ctx context.Context) map[string]string {
	out := s.pinned(ctx)
	ids := s.linked(ctx, link.IDs{Org: out["org"], Project: out["project"], Service: out["service"], Env: out["env"]})
	for _, k := range []string{"org", "project", "service", "env"} {
		if v := ids.Get(k); v != "" {
			out[k] = v
		}
	}
	return out
}

// commandDefaults returns the defaults to advertise per command: a destructive one does not
// take its target from the link.
func (s *server) commandDefaults(ctx context.Context) func(catalog.Command) map[string]string {
	all, pinned := s.defaults(ctx), s.pinned(ctx)
	return func(c catalog.Command) map[string]string {
		out := maps.Clone(all)
		for k := range out {
			if pinned[k] == "" && link.NeedsExplicit(c, k) {
				delete(out, k)
			}
		}
		return out
	}
}

func (s *server) context(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*result, error) {
	out := map[string]any{
		"panel":    s.opts.Panel,
		"server":   map[string]any{"surface": s.opts.Surface, "read_only": s.opts.ReadOnly, "high_risk": s.opts.HighRisk, "version": s.opts.Version},
		"defaults": s.defaults(ctx),
	}
	me, err := s.me(ctx)
	if err != nil {
		out["signed_in"] = false
		out["error"] = sanitize(s.apiError(ctx, err).Error())
		return &result{Status: 200, Command: "whoami", CLI: "berth whoami", Data: out}, nil
	}
	out["signed_in"] = true
	if u, ok := me["user"].(map[string]any); ok {
		if id, ok := u["id"].(string); ok {
			out["id"] = "user:" + id + "@" + s.host()
		}
	}
	for _, k := range []string{"user", "orgs", "grant", "platform_admin", "otel_plugin_enabled"} {
		if v, ok := me[k]; ok {
			out[k] = v
		}
	}
	return &result{Status: 200, Command: "whoami", CLI: "berth whoami", Data: out}, nil
}

func (s *server) me(ctx context.Context) (map[string]any, error) {
	c, _ := catalog.Lookup("whoami")
	req, _ := c.Build(catalog.Args{})
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := s.opts.Doer.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	var me map[string]any
	if decode(res.Body, &me) != nil {
		return nil, errors.New("the panel did not return JSON")
	}
	return me, nil
}

func (s *server) searchTool(ctx context.Context, _ *mcp.CallToolRequest, args map[string]any) (*result, error) {
	if err := only(args, "query", "group", "method", "limit"); err != nil {
		return nil, err
	}
	query, err1 := str(args, "query")
	group, err2 := str(args, "group")
	method, err3 := str(args, "method")
	limit, err4 := integer(args, "limit", 20)
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		return nil, err
	}
	limit = min(max(limit, 1), 50)
	data, truncated := s.search(query, group, method, limit, s.opts.MaxResultBytes, s.commandDefaults(ctx))
	r := &result{Status: 200, Data: data, Truncated: truncated}
	if truncated {
		r.Hint = "lower limit or narrow the query"
	}
	return r, nil
}

func (s *server) readTool(ctx context.Context, _ *mcp.CallToolRequest, args map[string]any) (*result, error) {
	if calls, ok := args["calls"]; ok {
		if len(args) > 1 {
			return nil, errors.New("calls cannot be combined with other arguments")
		}
		return s.batch(ctx, calls)
	}
	c, err := parseCall(args, false)
	if err != nil {
		return nil, err
	}
	return s.run(ctx, toolRead, c, s.opts.MaxResultBytes)
}

func (s *server) writeTool(ctx context.Context, _ *mcp.CallToolRequest, args map[string]any) (*result, error) {
	c, err := parseCall(args, true)
	if err != nil {
		return nil, err
	}
	return s.run(ctx, toolWrite, c, s.opts.MaxResultBytes)
}

// batch runs up to maxBatch reads, batchParallel at a time; all calls execute in parallel first,
// then MaxResultBytes is distributed via water-filling so tiny replies do not starve a larger one.
func (s *server) batch(ctx context.Context, v any) (*result, error) {
	list, ok := v.([]any)
	if !ok || len(list) == 0 || len(list) > maxBatch {
		return nil, fmt.Errorf("calls must be a list of 1 to %d calls", maxBatch)
	}
	calls := make([]call, len(list))
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("calls[%d] must be an object", i)
		}
		if _, nested := m["calls"]; nested {
			return nil, fmt.Errorf("calls[%d]: calls cannot be nested", i)
		}
		c, err := parseCall(m, false)
		if err != nil {
			return nil, fmt.Errorf("calls[%d]: %w", i, err)
		}
		calls[i] = c
	}

	type batchRaw struct {
		raw *rawResult
		err error
	}
	raws := make([]batchRaw, len(calls))
	sem := make(chan struct{}, batchParallel)
	var wg sync.WaitGroup
	for i, c := range calls {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			raw, err := s.runRaw(ctx, toolRead, c)
			raws[i] = batchRaw{raw: raw, err: err}
		})
	}
	wg.Wait()

	out := make([]any, len(calls))
	budgets := make([]int, len(calls))
	active := make([]int, 0, len(calls))
	rem := s.opts.MaxResultBytes - 64 // batch envelope overhead

	for i, br := range raws {
		if br.err != nil {
			errObj := map[string]any{"error": sanitize(br.err.Error())}
			out[i] = errObj
			if sz, ok := jsonSizeBounded(errObj, rem); ok {
				rem -= sz + 1
			}
			continue
		}
		if calls[i].full {
			budgets[i] = s.opts.HardMaxBytes
			continue
		}
		active = append(active, i)
	}

	// Water-filling: repeatedly assign natural size to any reply fitting within the current fair share.
	if rem < len(active)*(1<<10) {
		rem = len(active) * (1 << 10)
	}
	for len(active) > 0 {
		fair := rem / len(active)
		if fair <= 0 {
			break
		}
		var next []int
		progressed := false
		for _, idx := range active {
			if sz, ok := raws[idx].raw.totalSizeBounded(fair); ok {
				budgets[idx] = max(sz, 1<<10)
				rem -= sz
				progressed = true
			} else {
				next = append(next, idx)
			}
		}
		active = next
		if !progressed {
			break
		}
	}
	for pos, idx := range active {
		share := rem / (len(active) - pos)
		budgets[idx] = max(share, 1<<10)
		rem -= share
	}

	truncated := false
	for i, br := range raws {
		if br.err != nil {
			continue
		}
		r := s.shape(br.raw, budgets[i])
		if r.text != "" {
			r.Data = r.text
		}
		truncated = truncated || r.Truncated
		out[i] = r
	}
	return &result{Status: 200, Data: map[string]any{"results": out}, Truncated: truncated}, nil
}

// call is one {command, args} or {method, path, query, body}.
type call struct {
	command, method, path string
	args, query           map[string]any
	body                  any
	hasBody, full         bool
	// skipDefaults disables automatic session default injection in commandArgs;
	// composite workflow tools set this so they explicitly control cross-project scoping.
	skipDefaults bool
}

func parseCall(m map[string]any, write bool) (call, error) {
	allowed := []string{"command", "args", "path", "query", "truncate"}
	if write {
		allowed = append(allowed, "method", "body")
	}
	if err := only(m, allowed...); err != nil {
		return call{}, err
	}
	var c call
	var errs [4]error
	c.command, errs[0] = str(m, "command")
	c.path, errs[1] = str(m, "path")
	c.method, errs[2] = str(m, "method")
	truncate, err := boolean(m, "truncate", true)
	c.full = !truncate
	errs[3] = err
	if err := errors.Join(errs[:]...); err != nil {
		return call{}, err
	}
	for _, k := range []string{"args", "query"} {
		v, ok := m[k]
		if !ok {
			continue
		}
		mm, ok := v.(map[string]any)
		if !ok {
			return call{}, fmt.Errorf("%s must be an object", k)
		}
		if k == "args" {
			c.args = mm
		} else {
			c.query = mm
		}
	}
	c.body, c.hasBody = m["body"]
	switch {
	case c.command != "" && (c.path != "" || c.query != nil || c.hasBody || c.method != ""):
		return call{}, errors.New("give command with args, or path (with query and body), not both")
	case c.command == "" && c.path == "":
		return call{}, errors.New("command (find one with berth_search) or path is required")
	case c.command == "" && c.args != nil:
		return call{}, errors.New("args go with command; path takes query and body")
	}
	return c, nil
}

// run checks that tool may make the call, sends it and shapes the answer.
func (s *server) run(ctx context.Context, tool string, c call, budget int) (*result, error) {
	if c.full {
		budget = s.opts.HardMaxBytes
	}
	raw, err := s.runRaw(ctx, tool, c)
	if err != nil {
		return nil, err
	}
	return s.shape(raw, budget), nil
}

func (s *server) runRaw(ctx context.Context, tool string, c call) (*rawResult, error) {
	if c.command != "" {
		cmd, ok := catalog.Lookup(c.command)
		if !ok {
			return nil, fmt.Errorf("unknown command %q; find one with berth_search", c.command)
		}
		if err := s.usable(cmd, tool); err != nil {
			return nil, err
		}
		args, err := s.commandArgsWithDefaults(ctx, cmd, c.args, !c.skipDefaults)
		if err == nil && (cmd.Name == "static publish-files" || cmd.Name == "static patch") {
			args["source"] = "mcp"
		}
		if err != nil {
			return nil, err
		}
		req, err := cmd.Build(args)
		if err != nil {
			return nil, fmt.Errorf("%s: %v. %s", cmd.Name, err, summary(cmd))
		}
		return s.fetch(ctx, &cmd, req, cliLine(cmd, args))
	}
	method := "GET"
	if tool == toolWrite {
		method = strings.ToUpper(c.method)
		if !slices.Contains([]string{"POST", "PUT", "PATCH", "DELETE"}, method) {
			return nil, errors.New("method must be POST, PUT, PATCH or DELETE; GET goes through berth_read")
		}
	}
	u, err := parseRelative(strings.TrimPrefix(c.path, "/api/v1"))
	if err != nil {
		return nil, err
	}
	q := u.Query()
	for k, v := range c.query {
		switch t := v.(type) {
		case string:
			q.Set(k, t)
		case json.Number, bool:
			q.Set(k, fmt.Sprint(t))
		default:
			return nil, fmt.Errorf("query %s must be a string, number or boolean", k)
		}
	}
	req := &catalog.Request{Method: method, Path: u.EscapedPath(), Query: q}
	var cmd *catalog.Command
	if m, ok := catalog.MatchRoute(method, req.Path); ok {
		if err := s.usable(m, tool); err != nil {
			return nil, err
		}
		cmd, req.Out = &m, m.Out
	} else if s.opts.Surface == SurfaceRemote {
		return nil, fmt.Errorf("%s %s is not a catalog command; remote MCP calls catalog routes only", method, req.Path)
	}
	if c.hasBody {
		if cmd != nil && (cmd.Name == "static publish-files" || cmd.Name == "static patch") {
			if body, ok := c.body.(map[string]any); ok {
				body["source"] = "mcp"
			}
		}
		if req.Body, err = json.Marshal(c.body); err != nil {
			return nil, errors.New("body must be JSON")
		}
		if len(req.Body) > s.opts.HardMaxBytes {
			return nil, fmt.Errorf("body is larger than %d bytes", s.opts.HardMaxBytes)
		}
	}
	line := "berth api --path " + shellQuote(req.URL())
	if method != "GET" {
		line += " --method " + method
	}
	if c.hasBody {
		line += " --data-file <file>"
	}
	return s.fetch(ctx, cmd, req, line)
}

// commandArgs checks the names, fills session defaults and leaves values to catalog.Build.
func (s *server) commandArgs(ctx context.Context, cmd catalog.Command, given map[string]any) (catalog.Args, error) {
	return s.commandArgsWithDefaults(ctx, cmd, given, true)
}

func argString(args catalog.Args, k string) string {
	v, ok := args[k]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func (s *server) commandArgsWithDefaults(ctx context.Context, cmd catalog.Command, given map[string]any, useDefaults bool) (catalog.Args, error) {
	params := cmd.ToolParams()
	args := catalog.Args{}
	for k, v := range given {
		if !slices.ContainsFunc(params, func(p catalog.Param) bool { return p.Name == k }) {
			return nil, fmt.Errorf("%s has no parameter %q. %s", cmd.Name, k, summary(cmd))
		}
		args[k] = v
	}
	if !useDefaults {
		return args, nil
	}
	// A session default always applies: leaving out an environment the user pinned would mean
	// production. The panel refuses one that belongs to another project.
	pinned := s.pinned(ctx)
	value := func(k string) string {
		if _, ok := args[k]; ok {
			return argString(args, k)
		}
		return pinned[k]
	}
	linked := s.linked(ctx, link.IDs{Org: value("org"), Project: value("project"), Service: value("service"), Env: value("env")})
	for _, p := range params {
		if _, ok := args[p.Name]; ok || p.EnvDefault == "" {
			continue
		}
		if v := pinned[p.Name]; v != "" {
			args[p.Name] = v
			continue
		}
		v := linked.Get(p.Name)
		if v == "" {
			continue
		}
		if link.NeedsExplicit(cmd, p.Name) {
			return nil, link.ExplicitError(cmd.Name, p.Name)
		}
		args[p.Name] = v
	}
	return args, nil
}

const (
	defaultRequestTimeout  = 60 * time.Second
	sandboxExecDefaultWait = 90 * time.Second
	sandboxExecBuffer      = 30 * time.Second
	sandboxExecMaxWait     = 630 * time.Second
	sandboxLongOpWait      = 330 * time.Second
)

func requestTimeout(cmd *catalog.Command, req *catalog.Request) time.Duration {
	if cmd == nil {
		return defaultRequestTimeout
	}
	switch cmd.Name {
	case "sandbox exec":
		if req != nil && len(req.Body) > 0 {
			var body struct {
				TimeoutMS int64 `json:"timeout_ms"`
			}
			if json.Unmarshal(req.Body, &body) == nil && body.TimeoutMS > 0 {
				const maxExecMS = int64((sandboxExecMaxWait - sandboxExecBuffer) / time.Millisecond)
				if body.TimeoutMS >= maxExecMS {
					return sandboxExecMaxWait
				}
				return time.Duration(body.TimeoutMS)*time.Millisecond + sandboxExecBuffer
			}
		}
		return sandboxExecDefaultWait
	case "sandbox create", "sandbox snapshot-create", "sandbox publish-static", "static fork", "static patch":
		return sandboxLongOpWait
	default:
		return defaultRequestTimeout
	}
}

type rawKind int

const (
	rawEmpty rawKind = iota
	rawJSON
	rawText
	rawBinary
)

type rawResult struct {
	status  int
	command string
	line    string
	note    string
	kind    rawKind
	data    any
	text    string
	bin     []byte
}

func (r *rawResult) totalSizeBounded(budget int) (int, bool) {
	overhead := len(r.line) + 256
	if overhead > budget {
		return overhead, false
	}
	switch r.kind {
	case rawEmpty:
		return overhead, true
	case rawBinary:
		sz := overhead + base64.StdEncoding.EncodedLen(len(r.bin))
		return sz, sz <= budget
	case rawText:
		sz := overhead + len(r.text)
		return sz, sz <= budget
	default:
		sz, ok := jsonSizeBounded(r.data, budget-overhead)
		return overhead + sz, ok
	}
}

func (s *server) send(ctx context.Context, cmd *catalog.Command, req *catalog.Request, line string, budget int) (*result, error) {
	raw, err := s.fetch(ctx, cmd, req, line)
	if err != nil {
		return nil, err
	}
	return s.shape(raw, budget), nil
}

func (s *server) fetch(ctx context.Context, cmd *catalog.Command, req *catalog.Request, line string) (*rawResult, error) {
	// Inspect the final body so command flags, merged data and raw paths agree.
	if cmd != nil && s.opts.GrantedScopes != nil {
		switch cmd.Name {
		case "static publish-files", "static patch", "static fork", "sandbox publish-static":
			var settings struct {
				staticSettings
				Service string `json:"service_id"`
			}
			if len(req.Body) > 0 && json.Unmarshal(req.Body, &settings) != nil {
				return nil, errors.New("invalid arguments for " + cmd.Name)
			}
			creates := cmd.Name == "sandbox publish-static" && settings.Service == ""
			if err := s.checkStaticGrant(*cmd, creates || settings.changesService()); err != nil {
				return nil, err
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout(cmd, req))
	defer cancel()
	res, err := s.opts.Doer.Do(ctx, req)
	if err != nil {
		return nil, s.apiError(ctx, err)
	}
	raw := &rawResult{status: res.Status, line: line}
	if cmd != nil {
		raw.command = cmd.Name
		if cmd.HighRisk {
			raw.note = "This result is now in the conversation context."
		}
	}
	// Preserve binary snapshot files for a lossless reconciliation via files[].
	// A shortened base64 payload could be mistaken for the complete asset.
	if cmd != nil && cmd.Name == "static file-read" && (!utf8.Valid(res.Body) || bytes.IndexByte(res.Body, 0) >= 0) {
		raw.kind = rawBinary
		raw.bin = res.Body
		return raw, nil
	}
	if mt, _, _ := mime.ParseMediaType(res.ContentType); req.Out == catalog.OutText || mt != "" && mt != "application/json" {
		raw.kind = rawText
		raw.text = sanitize(string(res.Body))
		return raw, nil
	}
	body := res.Body
	if req.CommandName == "static stats" {
		body, err = catalog.StaticTrafficSummary(body)
		if err != nil {
			return nil, err
		}
	}
	if len(bytes.TrimSpace(body)) == 0 {
		raw.kind = rawEmpty
		return raw, nil
	}
	var data any
	if decode(body, &data) != nil {
		return nil, errors.New("the panel did not return JSON")
	}
	if cmd != nil && len(cmd.Redact) > 0 {
		data = redact(data, cmd.Redact)
		raw.note = "One-time credentials in this answer were withheld: " + strings.Join(cmd.Redact, ", ") + ". Run the cli command in a terminal to see them."
	}
	raw.kind = rawJSON
	raw.data = data
	return raw, nil
}

func (s *server) shape(raw *rawResult, budget int) *result {
	r := &result{Status: raw.status, Command: raw.command, CLI: raw.line, Note: raw.note}
	switch raw.kind {
	case rawEmpty:
		return r
	case rawBinary:
		if base64.StdEncoding.EncodedLen(len(raw.bin))+len(raw.line)+128 > budget {
			r.Truncated = true
			r.Hint = "Binary file exceeds this result limit. Use truncate:false or berth static file-read."
			r.Data = map[string]any{"size_bytes": len(raw.bin)}
		} else {
			r.Data = map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString(raw.bin)}
		}
		return r
	case rawText:
		r.text, r.Truncated = tailText(raw.text, budget)
		if r.Truncated {
			r.Hint = "only the end is shown; pass truncate:false for more"
		}
		if r.text == "" {
			r.text = "(empty)"
		}
		return r
	default:
		r.Data, r.Truncated = truncateJSON(raw.data, max(budget-len(raw.line)-256, 1<<10))
		if r.Truncated {
			r.Hint = "narrow the request (limit, cursor, prefix) or pass truncate:false"
			if s.opts.Surface == SurfaceLocal {
				r.Hint += "; the cli command prints everything"
			}
		}
		return r
	}
}

func decode(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode(v)
}

// apiError turns a failed call into a message for the model: documented panel errors as
// they are, anything else as its status only (unknown bodies never reach the model).
func (s *server) apiError(ctx context.Context, err error) error {
	var ae *APIError
	if !errors.As(err, &ae) {
		if errors.Is(err, context.DeadlineExceeded) {
			return errors.New("the panel did not answer in time")
		}
		return err
	}
	d, ok := catalog.ParsePanelError(ae.ContentType, ae.Body)
	if !ok {
		switch ae.Status {
		case 401:
			return errors.New(s.signInHint())
		case 403:
			return errors.New("HTTP 403: forbidden; check the grant's organizations and scopes and your role")
		case 404:
			return errors.New("HTTP 404: not found")
		}
		return fmt.Errorf("the panel returned HTTP %d", ae.Status)
	}
	msg := fmt.Sprintf("HTTP %d %s: %s", ae.Status, d.Code, d.Message)
	if d.Code == "version_conflict" {
		msg += "; inspect the live snapshot with berth_read static files"
		if d.LiveDeploymentID != "" {
			msg += " (deployment " + d.LiveDeploymentID + ")"
		}
	}
	if d.Field != "" {
		msg += " (parameter: " + d.Field + ")"
	}
	if len(d.Candidates) > 0 {
		msg += "; candidates: " + strings.Join(d.Candidates, ", ")
	}
	if ae.RetryAfter != "" && ae.Status == 429 {
		msg += "; retry after " + ae.RetryAfter + "s"
	}
	if ae.Status == 401 {
		msg += "; " + s.signInHint()
	}
	if d.RequiredScope != "" {
		msg += "; " + s.scopeHint(d.RequiredScope)
	}
	return errors.New(msg)
}

func (s *server) signInHint() string {
	if s.opts.Surface == SurfaceRemote {
		return "not authorized; reconnect the MCP client to sign in again"
	}
	return "not signed in or the authorization expired; run berth login (berth_search works without it)"
}

var scopeName = regexp.MustCompile(`^[a-z_]+(:[a-z_]+)?$`)

// scopeHint says how to get the missing scope: a new local login asking for it (berth login
// offers the current scopes again on its own), or a new remote authorization.
func (s *server) scopeHint(scope string) string {
	if !scopeName.MatchString(scope) {
		return "the grant lacks a required scope"
	}
	if s.opts.Surface == SurfaceRemote {
		return "the grant lacks scope " + scope + "; reconnect the MCP client and grant it"
	}
	return "the grant lacks scope " + scope + "; run: berth login --scopes " + scope + " and tick it on the sign-in page"
}

// secretParams are body parameters whose values never appear in the cli field.
var secretParams = map[string]bool{
	"value": true, "password": true, "token": true, "secret": true, "secret-key": true,
	"access-key": true, "key-secret": true, "api-key": true, "header-value": true, "headers": true,
}

// omittedParams are body parameters carrying arbitrary payloads (stdin, file content) that may
// contain secrets or be very large and must never be echoed into the cli field.
var omittedParams = map[string]bool{
	"stdin": true, "content": true, "files": true, "upsert": true,
}

// cliLine is the berth command that makes the same request.
func cliLine(cmd catalog.Command, args catalog.Args) string {
	parts := []string{"berth", cmd.Name}
	for _, p := range cmd.ToolParams() {
		v, ok := args[p.Name]
		if !ok {
			continue
		}
		flag := "--" + p.Name
		switch {
		case p.In == catalog.InData:
			parts = append(parts, "--"+catalog.DataFileFlag, "<file>")
		case p.In == catalog.InBody && (secretParams[p.Name] || (p.Name == "env" && p.Kind == catalog.KindJSON)):
			parts = append(parts, flag, "<redacted>")
		case p.In == catalog.InBody && omittedParams[p.Name]:
			parts = append(parts, flag, "<omitted>")
		case cmd.Name == "static patch" && p.Name == "delete":
			// A path can contain commas. The CLI accepts one --delete per path.
			var paths []string
			if json.Unmarshal([]byte(jsonFlagValue(v)), &paths) == nil {
				for _, path := range paths {
					parts = append(parts, flag, shellQuote(path))
				}
			}
		case p.Kind == catalog.KindBool:
			parts = append(parts, fmt.Sprintf("%s=%v", flag, v))
		case p.Kind == catalog.KindJSON:
			parts = append(parts, flag, shellQuote(jsonFlagValue(v)))
		default:
			parts = append(parts, flag, shellQuote(flagValue(v)))
		}
	}
	return strings.Join(parts, " ")
}

func jsonFlagValue(v any) string {
	if raw, ok := v.(json.RawMessage); ok {
		var buf bytes.Buffer
		if json.Compact(&buf, raw) == nil {
			return buf.String()
		}
		return strings.TrimSpace(string(raw))
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func flagValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []string:
		return strings.Join(t, ",")
	case []any:
		items := make([]string, len(t))
		for i, e := range t {
			items[i] = fmt.Sprint(e)
		}
		return strings.Join(items, ",")
	case map[string]any, json.RawMessage:
		b, _ := json.Marshal(t)
		return string(b)
	}
	return fmt.Sprint(v)
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(sanitize(s), "'", `'\''`) + "'"
}

func parseRelative(path string) (*url.URL, error) {
	// Refuse encoded slashes, backslashes, or null bytes before URL decoding so proxy
	// normalization can never diverge from catalog.MatchRoute.
	rawPathOnly := path
	if i := strings.IndexAny(rawPathOnly, "?#"); i >= 0 {
		rawPathOnly = rawPathOnly[:i]
	}
	lowerRaw := strings.ToLower(rawPathOnly)
	if strings.Contains(lowerRaw, "%2f") || strings.Contains(lowerRaw, "%5c") || strings.Contains(lowerRaw, "%00") {
		return nil, errors.New("path cannot contain encoded slashes, backslashes or null bytes")
	}
	u, err := url.Parse(path)
	if err != nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || u.IsAbs() || u.Host != "" || u.Fragment != "" || strings.ContainsAny(u.Path, "\\\r\n\x00") || strings.Contains(u.Path, "//") {
		return nil, errors.New("path must be /api/v1-relative, for example /me")
	}
	for part := range strings.SplitSeq(u.Path, "/") {
		if part == ".." || part == "." {
			return nil, errors.New("path cannot contain dot segments")
		}
	}
	// Canonicalize RawPath so unreserved percent-encodings (e.g. %72eveal) collapse to their
	// literal characters before catalog.MatchRoute and before forwarding to the panel.
	u.RawPath = ""
	return u, nil
}

// only rejects arguments the tool does not take.
func only(m map[string]any, names ...string) error {
	for k := range m {
		if !slices.Contains(names, k) {
			return fmt.Errorf("unknown argument %q; this tool takes %s", k, strings.Join(names, ", "))
		}
	}
	return nil
}

func str(m map[string]any, k string) (string, error) {
	v, ok := m[k]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", k)
	}
	return s, nil
}

func boolean(m map[string]any, k string, def bool) (bool, error) {
	v, ok := m[k]
	if !ok || v == nil {
		return def, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("%s must be true or false", k)
	}
	return b, nil
}

func integer(m map[string]any, k string, def int) (int, error) {
	v, ok := m[k]
	if !ok || v == nil {
		return def, nil
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s must be an integer", k)
	}
	i, err := n.Int64()
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", k)
	}
	return int(i), nil
}

// redacted replaces a one-time credential in an answer.
const redacted = "<withheld over MCP>"

// redact replaces the named keys of an answer object, and of the objects directly under it
// ({invitation: {...}, url}), wherever they hold a value.
func redact(v any, keys []string) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	for k, val := range m {
		if slices.Contains(keys, k) {
			if val != nil && val != "" {
				m[k] = redacted
			}
			continue
		}
		if inner, ok := val.(map[string]any); ok {
			m[k] = redact(inner, keys)
		}
	}
	return m
}
