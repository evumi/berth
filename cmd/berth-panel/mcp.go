package main

// ---- remote MCP endpoint (owner: panel-core) ----

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"strconv"

	"github.com/evumi/berth/internal/panel/mcp"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/panelurl"
)

type mcpFlags struct {
	enabled        bool
	maxResultBytes int
	scopeChallenge bool
	dcr            bool
	rateLimit      int
}

func (m *mcpFlags) register() {
	flag.BoolVar(&m.enabled, "mcp", envBool("BERTH_MCP", true), "serve the remote MCP endpoint /mcp and its OAuth metadata (env BERTH_MCP)")
	flag.IntVar(&m.maxResultBytes, "mcp-max-result-bytes", 24<<10, "where /mcp truncates a tool result (at most 1 MiB)")
	flag.BoolVar(&m.scopeChallenge, "mcp-scope-challenge", envBool("BERTH_MCP_SCOPE_CHALLENGE", false),
		"answer a /mcp call that lacks a scope with HTTP 403 and an insufficient_scope challenge instead of a tool error")
	flag.BoolVar(&m.dcr, "mcp-dcr", envBool("BERTH_MCP_DCR", true), "allow OAuth dynamic client registration (/oauth/register) for MCP clients")
	flag.IntVar(&m.rateLimit, "mcp-rate-limit", 120, "/mcp tool calls per user per minute")
}

func envBool(name string, def bool) bool {
	if v, err := strconv.ParseBool(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

// mountMCP serves /mcp, dispatching every tool call into apiHandler, and the protected
// resource metadata that tells MCP clients where to sign in.
func mountMCP(mux *http.ServeMux, m mcpFlags, apiHandler http.Handler, svc *oauth.Service, pu *panelurl.Provider, log *slog.Logger) {
	h := mcp.New(mcp.Config{
		API: apiHandler, Bearer: svc, PanelURL: pu.URL, Version: version, Log: log,
		Settings: mcp.Settings{Enabled: m.enabled, MaxResultBytes: min(m.maxResultBytes, 1<<20), ScopeChallenge: m.scopeChallenge, RateLimit: m.rateLimit},
	})
	mux.Handle(mcp.Path, h)
	mux.Handle(mcp.MetadataPath, h.MetadataHandler())
	mux.Handle(mcp.MetadataPath+mcp.Path, h.MetadataHandler())
	// RFC 8414 metadata of the issuer <panel>/oauth, next to the OpenID discovery under it.
	mux.Handle(oauth.ASMetadataPath, svc.MetadataHandler())
}

// ---- end remote MCP endpoint ----
