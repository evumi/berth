// Package mcpserver serves Berth to MCP clients: a few meta tools over the catalog instead of
// one tool per route. Every call goes through a Doer, so the CLI (stdio, OAuth HTTP client) and
// the panel (/mcp, in-process dispatch into /api/v1) share this implementation and the panel
// keeps deciding what a caller may do. The package reads no files and runs no processes.
package mcpserver

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/evumi/berth/cli/catalog"
)

// Surface is where the server runs; it decides the exclusions and the hints.
const (
	SurfaceLocal  = "local"
	SurfaceRemote = "remote"
)

// Response is a 2xx answer to one request.
type Response struct {
	Status      int
	ContentType string
	Body        []byte
}

// APIError is a non-2xx answer. Its message never carries the body: only documented panel
// errors (catalog.ParsePanelError) reach the model.
type APIError struct {
	Status      int
	ContentType string
	Body        []byte
	RetryAfter  string
}

func (e *APIError) Error() string { return fmt.Sprintf("panel returned HTTP %d", e.Status) }

// EventReader reads a server-sent event stream; Next returns io.EOF when it ends.
type EventReader interface {
	Next() (event string, data []byte, err error)
	Close() error
}

// Doer sends /api/v1-relative requests. Errors must be safe to show: an *APIError for an
// answer, or a message that carries no token, value or response body.
type Doer interface {
	// Do sends one request and reads the whole answer; it never follows redirects.
	Do(ctx context.Context, r *catalog.Request) (*Response, error)
	// Stream opens an SSE route (logs, deployment stream).
	Stream(ctx context.Context, r *catalog.Request) (EventReader, error)
}

// Options configure a server.
type Options struct {
	Doer    Doer
	Version string
	// Panel is the panel origin, for the identity and hints.
	Panel string
	// The remote dispatcher can check the grant before an auto-create makes changes.
	// Each API call still enforces scope and project membership independently.
	GrantedScopes []string
	MissingScope  func(string)
	// ReadOnly leaves out changing tools. HighRisk shows high-risk commands.
	ReadOnly, HighRisk bool
	// Defaults are org/project/service/env values a call may leave out (local: BERTH_*).
	Defaults func(ctx context.Context) map[string]string
	// Linked are the same values from a project link file. They are weaker: used only next to
	// matching IDs, and never as the target of a destructive command.
	Linked func(ctx context.Context) map[string]string
	// MaxResultBytes is where results are truncated (default 24 KiB); HardMaxBytes bounds a
	// call with truncate:false (default 8 MiB local, 1 MiB remote).
	MaxResultBytes, HardMaxBytes int
	Surface                      string
	Logger                       *slog.Logger
}

const (
	defaultMaxResult = 24 << 10
	maxBatch         = 10
	batchParallel    = 4
)

type server struct {
	opts        Options
	hasDefaults bool
	// deployDefault and deployMax bound berth_deploy's following.
	deployDefault, deployMax time.Duration
}

// New builds the MCP server with Berth's tools.
func New(opts Options) *mcp.Server {
	if opts.Surface != SurfaceRemote {
		opts.Surface = SurfaceLocal
	}
	if opts.MaxResultBytes <= 0 {
		opts.MaxResultBytes = defaultMaxResult
	}
	if opts.HardMaxBytes <= 0 {
		opts.HardMaxBytes = 8 << 20
		if opts.Surface == SurfaceRemote {
			opts.HardMaxBytes = 1 << 20
		}
	}
	opts.MaxResultBytes = min(opts.MaxResultBytes, opts.HardMaxBytes)
	hasDefaults := opts.Defaults != nil || opts.Linked != nil
	if opts.Defaults == nil {
		opts.Defaults = func(context.Context) map[string]string { return nil }
	}
	s := &server{opts: opts, hasDefaults: hasDefaults, deployDefault: 900 * time.Second, deployMax: 1800 * time.Second}
	if opts.Surface == SurfaceRemote {
		s.deployDefault, s.deployMax = 600*time.Second, 600*time.Second
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "berth", Title: "Berth", Version: opts.Version},
		&mcp.ServerOptions{Instructions: s.instructions(), Logger: opts.Logger, Capabilities: &mcp.ServerCapabilities{}})
	s.register(srv)
	return srv
}

func (s *server) instructions() string {
	text := "Berth is a self-hosted PaaS. Call berth_context first for your organizations and defaults, then " +
		"berth_search to find a command and its parameters. IDs are explicit (org_, prj_, env_, svc_, dep_ ...), never names. " +
		"Parameters are the CLI's flag names. berth_read runs GET commands, berth_write changes things, berth_deploy deploys " +
		"and follows, berth_publish_static publishes static files, berth_logs reads bounded logs."
	if s.opts.Surface == SurfaceLocal {
		text += " For large output, files, uploads and interactive sessions use the berth CLI in a shell; each result's cli field is the equivalent command."
	}
	return text
}

// host is the panel's host for the identity ("user:usr_1@panel.example").
func (s *server) host() string {
	u, err := url.Parse(s.opts.Panel)
	if err != nil || u.Host == "" {
		return s.opts.Panel
	}
	return u.Host
}
