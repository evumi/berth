package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/evumi/berth/cli/catalog"
	"github.com/evumi/berth/cli/internal/link"
)

const toolPublishStatic = "berth_publish_static"

// StaticUpload is prepared by the local CLI. Neither local file access nor
// binary transfer is a capability of the remote dispatcher.
type StaticUpload interface {
	Upload(ctx context.Context, req *catalog.Request) (*Response, error)
	Close()
}

type staticPreparer interface {
	PrepareStatic(ctx context.Context, path string) (StaticUpload, error)
}

func buildStaticToolDescriptor(surface string, maxTimeoutSec int) *mcp.Tool {
	str := map[string]any{"type": "string"}
	b := map[string]any{"type": "boolean"}
	file := obj(map[string]any{"path": str, "content": str, "encoding": map[string]any{"type": "string", "enum": []string{"utf8", "base64"}}}, "path", "content")
	file["additionalProperties"] = false
	props := map[string]any{
		"org": str, "project": str, "service": str, "name": str, "env": str, "message": str,
		"mode":               map[string]any{"type": "string", "enum": []string{"replace", "patch"}, "default": "replace"},
		"upsert":             map[string]any{"type": "array", "maxItems": 20000, "items": file},
		"delete":             map[string]any{"type": "array", "maxItems": 20000, "items": str},
		"artifact_kind":      map[string]any{"type": "string", "enum": []string{"", "site", "doc", "slides", "data", "diagram", "gallery"}},
		"title":              map[string]any{"type": "string", "maxLength": 120},
		"description":        map[string]any{"type": "string", "maxLength": 500},
		"tags":               map[string]any{"type": "array", "items": str, "maxItems": 10},
		"files":              map[string]any{"type": "array", "minItems": 1, "maxItems": 20000, "items": file},
		"base_deployment_id": prop("string", "Reviewed deployment ID. Patch defaults to live at start."),
		"force":              prop("boolean", "Override conflict checks and publish identical content"),
		"ttl_seconds":        map[string]any{"type": "integer", "minimum": 0, "maximum": 31536000},
		"spa_fallback":       b, "clean_urls": b, "auto_viewer": b, "directory_listing": b,
		"auto_evumi":      prop("boolean", "Enable or disable automatic Evumi analytics (needs services:write). Omit to leave unchanged."),
		"wait":            prop("boolean", "Follow deployment to completion (default true)"),
		"timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": maxTimeoutSec},
	}
	desc := "Replace files or patch a service with upsert and delete (deploy). Creating with project and name or changing metadata or settings also needs services:write."
	if surface == SurfaceLocal {
		props["dir"] = prop("string", "Local directory, archive or single file instead of files (up to 256 MiB)")
	} else {
		desc += " Remote request limit: 1 MiB."
	}
	schema := obj(props)
	schema["additionalProperties"] = false
	return &mcp.Tool{Name: toolPublishStatic, Description: desc, InputSchema: rawSchema(schema),
		Annotations: &mcp.ToolAnnotations{Title: "Publish static site", ReadOnlyHint: false, DestructiveHint: new(true), IdempotentHint: false, OpenWorldHint: new(false)}}
}

func (s *server) registerStaticTool(srv *mcp.Server) {
	tool := staticMeta.publishLocal
	if s.opts.Surface == SurfaceRemote {
		tool = staticMeta.publishRemote
	}
	srv.AddTool(tool,
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result, err := s.publishStatic(ctx, req)
			if err != nil {
				return errorResult(err), nil
			}
			return &mcp.CallToolResult{StructuredContent: result, IsError: terminalStatus[result.Status] && result.Status != "live",
				Content: []mcp.Content{&mcp.TextContent{Text: jsonText(result)}}}, nil
		})
}

// Presence matters: false disables a setting and zero clears the site's expiry.
type staticSettings struct {
	Kind        *string  `json:"artifact_kind"`
	Title       *string  `json:"title"`
	Description *string  `json:"description"`
	Tags        []string `json:"tags"`
	TTL         *int     `json:"ttl_seconds"`
	SPA         *bool    `json:"spa_fallback"`
	Clean       *bool    `json:"clean_urls"`
	Viewer      *bool    `json:"auto_viewer"`
	AutoEvumi   *bool    `json:"auto_evumi"`
	Listing     *bool    `json:"directory_listing"`
}

func (p staticSettings) changesService() bool {
	return p.Kind != nil || p.Title != nil || p.Description != nil || p.Tags != nil ||
		p.TTL != nil || p.SPA != nil || p.Clean != nil || p.Viewer != nil || p.AutoEvumi != nil || p.Listing != nil
}

type staticRequest struct {
	staticSettings
	Org     string               `json:"org"`
	Project string               `json:"project"`
	Service string               `json:"service"`
	Name    string               `json:"name"`
	Env     string               `json:"env"`
	Message string               `json:"message"`
	Base    *string              `json:"base_deployment_id"`
	Force   bool                 `json:"force"`
	Wait    *bool                `json:"wait"`
	Timeout *int                 `json:"timeout_seconds"`
	Dir     *string              `json:"dir"`
	Mode    string               `json:"mode"`
	Files   []catalog.StaticFile `json:"files"`
	Upsert  []catalog.StaticFile `json:"upsert"`
	Delete  []string             `json:"delete"`
}

type staticResult struct {
	URL        string `json:"url"`
	Service    string `json:"service_id"`
	Deployment string `json:"deployment_id"`
	Status     string `json:"status"`
	Unchanged  bool   `json:"unchanged"`
	Count      int    `json:"file_count"`
	Size       int64  `json:"size_bytes"`
	Tail       string `json:"log_tail"`
	Note       string `json:"note,omitempty"`
}

func (s *server) parseStatic(ctx context.Context, raw []byte) (*staticRequest, error) {
	limit := 16 << 20
	if s.opts.Surface == SurfaceRemote {
		limit = 1 << 20
	}
	if len(raw) > limit {
		return nil, fmt.Errorf("request exceeds %d MiB", limit>>20)
	}
	var in staticRequest
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&in) != nil {
		return nil, errors.New("invalid arguments for berth_publish_static")
	}
	if in.Dir != nil && s.opts.Surface != SurfaceLocal {
		return nil, errors.New("dir requires local stdio MCP, use files on remote MCP")
	}
	switch in.Mode {
	case "", "replace":
		if in.Upsert != nil || in.Delete != nil {
			return nil, errors.New("upsert and delete require patch mode")
		}
		if in.Dir != nil {
			if in.Files != nil || strings.TrimSpace(*in.Dir) == "" {
				return nil, errors.New("provide either a nonempty dir or files")
			}
		} else if err := catalog.ValidateStaticChanges(in.Files, nil); err != nil {
			return nil, err
		}
	case "patch":
		if in.Dir != nil || in.Files != nil {
			return nil, errors.New("patch mode accepts only upsert and delete for file changes")
		}
		if err := catalog.ValidateStaticChanges(in.Upsert, in.Delete); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("mode must be replace or patch")
	}
	if in.Kind != nil && !slices.Contains([]string{"", "site", "doc", "slides", "data", "diagram", "gallery"}, *in.Kind) {
		return nil, errors.New("invalid artifact_kind")
	}
	if in.Title != nil && utf8.RuneCountInString(*in.Title) > 120 || in.Description != nil && utf8.RuneCountInString(*in.Description) > 500 || len(in.Tags) > 10 {
		return nil, errors.New("artifact metadata exceeds the title, description or tag limit")
	}
	if in.Title != nil && strings.IndexFunc(strings.TrimSpace(*in.Title), unicode.IsControl) >= 0 {
		return nil, errors.New("artifact title must be on one line")
	}
	for _, tag := range in.Tags {
		tag = strings.Join(strings.Fields(tag), " ")
		if tag == "" || utf8.RuneCountInString(tag) > 64 || strings.Contains(tag, ",") || strings.IndexFunc(tag, unicode.IsControl) >= 0 {
			return nil, errors.New("use nonempty tags of up to 64 characters without commas")
		}
	}
	pinned := s.pinned(ctx)
	if in.Org == "" {
		in.Org = pinned["org"]
	}
	if in.Service == "" && in.Name == "" && in.Project == "" {
		in.Service = pinned["service"]
	}
	if in.Project == "" && in.Service == "" {
		in.Project = pinned["project"]
	}
	if in.Env == "" {
		in.Env = pinned["env"]
	}
	// Publishing replaces a site, so a project link never picks the service.
	linked := s.linked(ctx, link.IDs{Org: in.Org, Project: in.Project, Service: in.Service, Env: in.Env})
	if in.Service == "" && in.Name == "" && linked.Service != "" {
		return nil, link.ExplicitError(toolPublishStatic, "service")
	}
	in.Org, in.Env = linked.Org, linked.Env
	if in.Service == "" {
		in.Project = linked.Project
	}
	if in.Mode == "patch" && (in.Service == "" || in.Name != "") {
		return nil, errors.New("patch mode requires an existing service")
	}
	if in.Service == "" && (in.Project == "" || strings.TrimSpace(in.Name) == "") {
		return nil, errors.New("provide service or project and name to create a site")
	}
	if catalog.ValidID(in.Org) != nil {
		return nil, errors.New("provide a valid organization ID")
	}
	for _, id := range []string{in.Service, in.Project, in.Env} {
		if id != "" && catalog.ValidID(id) != nil {
			return nil, errors.New("provide valid service, project and environment IDs")
		}
	}
	if in.Force {
		in.Base = nil
	}
	if in.Base != nil && *in.Base != "" && (in.Service == "" || catalog.ValidID(*in.Base) != nil) {
		return nil, errors.New("base_deployment_id requires an existing service and valid deployment ID")
	}
	if in.TTL != nil && (*in.TTL < 0 || *in.TTL > 365*86400) {
		return nil, errors.New("ttl_seconds must be between 0 and 31536000")
	}
	if in.Timeout == nil {
		in.Timeout = new(int(s.deployDefault.Seconds()))
	}
	if *in.Timeout < 1 {
		return nil, errors.New("timeout_seconds must be positive")
	}
	return &in, nil
}

// Local stdio can use a refreshed token between calls. When its scopes aren't
// available in advance the panel enforces both scopes on the actual upload.
func (s *server) checkStaticGrant(publish catalog.Command, writesService bool) error {
	if s.opts.GrantedScopes == nil {
		return nil
	}
	scopes := []string{publish.Scope}
	if publish.Scope != "deploy" {
		scopes = append(scopes, "deploy")
	}
	if writesService && publish.Scope != "services:write" {
		scopes = append(scopes, "services:write")
	}
	for _, scope := range scopes {
		if !slices.Contains(s.opts.GrantedScopes, scope) {
			if s.opts.MissingScope != nil {
				s.opts.MissingScope(scope)
			}
			return errors.New(s.scopeHint(scope))
		}
	}
	return nil
}

func (s *server) publishStatic(ctx context.Context, req *mcp.CallToolRequest) (*staticResult, error) {
	in, err := s.parseStatic(ctx, req.Params.Arguments)
	if err != nil {
		return nil, err
	}
	command := "static publish-files"
	if in.Mode == "patch" {
		command = "static patch"
	}
	publish, _ := catalog.Lookup(command)
	create, _ := catalog.Lookup("service create")
	if err := s.usable(publish, toolWrite); err != nil {
		return nil, err
	}
	if in.Service == "" {
		if err := s.usable(create, toolWrite); err != nil {
			return nil, err
		}
	}
	if err := s.checkStaticGrant(publish, in.Service == "" || in.changesService()); err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var upload StaticUpload
	if in.Dir != nil {
		local, ok := s.opts.Doer.(staticPreparer)
		if !ok {
			return nil, errors.New("local file upload requires berth mcp")
		}
		upload, err = local.PrepareStatic(callCtx, *in.Dir)
		if err != nil {
			return nil, err
		}
		defer upload.Close()
	}
	if in.Service == "" {
		args := catalog.Args{"org": in.Org, "project": in.Project, "name": in.Name, "kind": "static"}
		// Short-lived sites need the expiry before the panel chooses analytics defaults.
		if in.TTL != nil && *in.TTL > 0 {
			args["static-ttl"] = strconv.Itoa(*in.TTL) + "s"
		}
		if in.AutoEvumi != nil {
			args["auto-evumi"] = *in.AutoEvumi
			in.AutoEvumi = nil // Set once on creation, before uploading any files.
		}
		r, err := create.Build(args)
		if err != nil {
			return nil, err
		}
		res, err := s.opts.Doer.Do(callCtx, r)
		if err != nil {
			return nil, s.apiError(ctx, err)
		}
		var created struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(res.Body, &created) != nil || catalog.ValidID(created.ID) != nil {
			return nil, errors.New("the panel returned a service without an ID")
		}
		in.Service = created.ID
		if !in.Force {
			in.Base = new("")
		}
	}
	r, err := in.publishRequest(publish)
	if err != nil {
		return nil, err
	}
	var res *Response
	if upload != nil {
		res, err = upload.Upload(callCtx, r)
	} else {
		res, err = s.opts.Doer.Do(callCtx, r)
	}
	if err != nil {
		return nil, fmt.Errorf("publishing to %s: %w", in.Service, s.apiError(ctx, err))
	}
	var dep struct {
		ID        string `json:"id"`
		URL       string `json:"url"`
		Status    string `json:"status"`
		Unchanged bool   `json:"unchanged"`
		Count     int    `json:"static_file_count"`
		Size      int64  `json:"static_bundle_size"`
	}
	if json.Unmarshal(res.Body, &dep) != nil || catalog.ValidID(dep.ID) != nil {
		return nil, errors.New("the panel returned a deployment without an ID")
	}
	out := &staticResult{URL: dep.URL, Service: in.Service, Deployment: dep.ID, Status: dep.Status, Unchanged: dep.Unchanged, Count: dep.Count, Size: dep.Size}
	if in.Wait != nil && !*in.Wait {
		return out, nil
	}
	const noLogs = "Accepted. Grant logs:read to follow this deployment."
	if s.opts.GrantedScopes != nil && !slices.Contains(s.opts.GrantedScopes, "logs:read") {
		out.Note = noLogs
		return out, nil
	}
	followCtx, stop := context.WithTimeout(ctx, time.Duration(min(*in.Timeout, int(s.deployMax.Seconds())))*time.Second)
	defer stop()
	f := &follower{s: s, req: req, org: in.Org, id: dep.ID}
	if terminalStatus[out.Status] {
		f.storedLog(followCtx)
	} else {
		status, msg, err := f.run(followCtx)
		switch {
		case err != nil && followCtx.Err() != nil:
			out.Note = "Stopped following. Check the deployment with berth_read deployment get."
		case missingLogScope(err):
			out.Note = noLogs
		case err != nil:
			return nil, fmt.Errorf("deployment %s was accepted: %w", dep.ID, s.apiError(ctx, err))
		default:
			out.Status = status
			out.Note = sanitize(cutString(msg, 300))
		}
	}
	out.Tail, _ = tailText(sanitize(lastLines(f.log.String(), 80)), max(128, s.opts.MaxResultBytes-size(out)-128))
	return out, nil
}

// Stdio learns the token's scopes only after the panel rejects the stream.
func missingLogScope(err error) bool {
	denied, ok := errors.AsType[*APIError](err)
	if !ok || denied.Status != 403 {
		return false
	}
	detail, ok := catalog.ParsePanelError(denied.ContentType, denied.Body)
	return ok && detail.Code == "forbidden" && detail.RequiredScope == "logs:read"
}

// The local binary upload uses the same options, encoded in the query instead of JSON.
func (in *staticRequest) publishRequest(cmd catalog.Command) (*catalog.Request, error) {
	args := catalog.Args{"org": in.Org, "service": in.Service, "source": "mcp"}
	if in.Message != "" {
		args["message"] = in.Message
	}
	if in.Env != "" {
		args["env"] = in.Env
	}
	if in.Force {
		args["force"] = true
	}
	if in.Base != nil {
		args["base-deployment-id"] = *in.Base
	}
	if in.TTL != nil {
		args["ttl-seconds"] = *in.TTL
	}
	for k, v := range map[string]*bool{"spa": in.SPA, "clean-urls": in.Clean, "auto-viewer": in.Viewer, "auto-evumi": in.AutoEvumi, "directory-listing": in.Listing} {
		if v != nil {
			args[k] = *v
		}
	}
	for key, val := range map[string]*string{"artifact-kind": in.Kind, "title": in.Title, "description": in.Description} {
		if val != nil {
			args[key] = *val
		}
	}
	if in.Tags != nil {
		args["tags"] = in.Tags
	}
	if in.Mode == "patch" {
		// When no version was supplied, PATCH pins the snapshot it reads.
		// An explicit empty base would instead require no live deployment.
		if len(in.Upsert) > 0 {
			args["upsert"] = in.Upsert
		}
		if len(in.Delete) > 0 {
			args["delete"] = in.Delete
		}
		return cmd.Build(args)
	}
	if in.Dir == nil {
		args["files"] = in.Files
		return cmd.Build(args)
	}
	q := url.Values{}
	for _, p := range cmd.Params {
		if v, ok := args[p.Name]; ok && p.In == catalog.InBody {
			switch x := v.(type) {
			case []string:
				q.Set(p.BodyKey, strings.Join(x, ","))
			case bool:
				q.Set(p.BodyKey, strconv.FormatBool(x))
			case int:
				q.Set(p.BodyKey, strconv.Itoa(x))
			case string:
				q.Set(p.BodyKey, x)
			}
		}
	}
	return &catalog.Request{Method: "POST", Path: "/orgs/" + in.Org + "/services/" + in.Service + "/static-upload", Query: q}, nil
}
