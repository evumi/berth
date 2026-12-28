package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/evumi/berth/cli/catalog"
	"github.com/evumi/berth/cli/mcpserver"
)

// mcpTransport is stdio; tests swap it.
var mcpTransport = func() mcp.Transport { return &mcp.StdioTransport{} }

// mcpCommand serves the panel to an MCP client on stdin/stdout. Stdout carries only the
// protocol; the one log line goes to errOut. It starts without credentials so that
// berth_search works before berth login.
func mcpCommand(ctx context.Context, args []string, errOut io.Writer, version string) error {
	link := readProjectLink()
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(errOut)
	panel := fs.String("panel", envOrDefault("BERTH_PANEL", link.Panel), "Panel origin URL (default: BERTH_PANEL, .berth/project.json, or saved default)")
	dir := fs.String("config-dir", os.Getenv("BERTH_CONFIG_DIR"), "Credential directory")
	readOnly := fs.Bool("read-only", false, "Offer only read tools")
	highRisk := fs.Bool("enable-high-risk", false, "Show high-risk commands (secret reveal, database data, nodes, platform); the grant's scopes still apply")
	if err := fs.Parse(args); err != nil {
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
	d := &localDoer{s: s, h: transport(), ua: "berth-cli/" + version + " mcp"}
	if *panel == "" {
		*panel, d.err = s.defaultPanel(ctx)
	}
	if d.err == nil {
		if d.panel, err = normalizePanel(*panel); err != nil {
			return err
		}
	}
	maxResult := 0
	if v := os.Getenv("BERTH_MCP_MAX_RESULT_BYTES"); v != "" {
		if maxResult, err = strconv.Atoi(v); err != nil || maxResult < 1024 {
			return errors.New("BERTH_MCP_MAX_RESULT_BYTES must be a number of bytes, at least 1024")
		}
	}
	log := slog.New(slog.NewTextHandler(errOut, &slog.HandlerOptions{Level: slog.LevelWarn}))
	srv := mcpserver.New(mcpserver.Options{
		Doer: d, Version: version, Panel: d.panel, ReadOnly: *readOnly, HighRisk: *highRisk,
		Surface: mcpserver.SurfaceLocal, MaxResultBytes: maxResult, Logger: log,
		Defaults: func(context.Context) map[string]string {
			link := readProjectLink()
			org := envOrDefault("BERTH_ORG", link.Org)
			sameOrg := link.Org == "" || org == link.Org
			project := os.Getenv("BERTH_PROJECT")
			if project == "" && sameOrg {
				project = link.Project
			}
			sameProject := sameOrg && (link.Project == "" || project == link.Project)
			service := os.Getenv("BERTH_SERVICE")
			if service == "" && sameProject {
				service = link.Service
			}
			sameService := sameProject && (link.Service == "" || service == link.Service)
			env := os.Getenv("BERTH_ENV")
			if env == "" && sameService {
				env = link.Environment
			}
			return map[string]string{
				"org":     org,
				"project": project,
				"service": service,
				"env":     env,
			}
		},
	})
	if d.err != nil {
		log.Warn("berth mcp: no panel; only berth_search works until berth login", "reason", d.err.Error())
	}
	err = srv.Run(ctx, mcpTransport())
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// localDoer sends catalog requests with the saved OAuth credentials.
type localDoer struct {
	s     store
	panel string
	h     *http.Client
	ua    string
	// err is why there is no panel to call (no saved default, invalid URL).
	err error
	// mu serializes token reads so that concurrent tool calls refresh at most once; the
	// credential file lock does the same across processes.
	mu sync.Mutex
}

func (d *localDoer) token(ctx context.Context) (string, error) {
	if d.err != nil {
		return "", d.err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return accessToken(ctx, d.s, d.panel, d.h)
}

func (d *localDoer) send(ctx context.Context, h *http.Client, r *catalog.Request, accept string) (*http.Response, error) {
	var body io.Reader
	if len(r.Body) > 0 {
		body = bytes.NewReader(r.Body)
	}
	return d.sendBody(ctx, h, r, accept, body, "application/json", int64(len(r.Body)))
}

func (d *localDoer) sendBody(ctx context.Context, h *http.Client, r *catalog.Request, accept string, body io.Reader, contentType string, size int64) (*http.Response, error) {
	path := r.URL()
	if err := checkPath(path); err != nil {
		return nil, err
	}
	token, err := d.token(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, d.panel+"/api/v1"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", d.ua)
	if body != nil {
		req.ContentLength = size
		req.Header.Set("Content-Type", contentType)
	}
	res, err := h.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("API request failed; check the panel connection")
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if res.StatusCode == http.StatusUnauthorized {
			invalidateTokenCache(d.s, d.panel)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		return nil, &mcpserver.APIError{Status: res.StatusCode, ContentType: res.Header.Get("Content-Type"), Body: b, RetryAfter: res.Header.Get("Retry-After")}
	}
	return res, nil
}

func (d *localDoer) Do(ctx context.Context, r *catalog.Request) (*mcpserver.Response, error) {
	accept := "application/json"
	if r.Out == catalog.OutText {
		accept = "text/plain, application/json"
	}
	h := *d.h
	h.Timeout = 0 // the server bounds each call with its context
	res, err := d.send(ctx, &h, r, accept)
	if err != nil {
		return nil, err
	}
	return readMCPResponse(res)
}

func readMCPResponse(res *http.Response) (*mcpserver.Response, error) {
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
	if err != nil {
		return nil, errors.New("could not read API response")
	}
	if len(b) > 8<<20 {
		return nil, errors.New("API response exceeds 8 MiB; use the berth CLI")
	}
	return &mcpserver.Response{Status: res.StatusCode, ContentType: res.Header.Get("Content-Type"), Body: b}, nil
}

func (d *localDoer) Stream(ctx context.Context, r *catalog.Request) (mcpserver.EventReader, error) {
	h := *d.h
	h.Timeout = 0
	res, err := d.send(ctx, &h, r, "text/event-stream")
	if err != nil {
		return nil, err
	}
	return mcpserver.NewSSEReader(res.Body), nil
}

// Only the CLI can prepare a local snapshot. Remote MCP never has this capability.
func (d *localDoer) PrepareStatic(ctx context.Context, path string) (mcpserver.StaticUpload, error) {
	i, err := openStaticInput(ctx, path)
	if err != nil {
		return nil, err
	}
	return &localStaticUpload{staticInput: i, doer: d}, nil
}

type localStaticUpload struct {
	*staticInput
	doer *localDoer
}

func (u *localStaticUpload) Upload(ctx context.Context, req *catalog.Request) (*mcpserver.Response, error) {
	h := *u.doer.h
	h.Timeout = 0
	res, err := u.doer.sendBody(ctx, &h, req, "application/json", u.reader(req.Query), u.contentType, u.size)
	if err != nil {
		return nil, err
	}
	return readMCPResponse(res)
}
