package edge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
	"github.com/evumi/berth/internal/moehooks"
	"github.com/evumi/berth/internal/moewire"
)

type Moe interface {
	Execute(context.Context, moewire.Request) (json.RawMessage, error)
}

func (s *Server) scriptRequest(w http.ResponseWriter, r *http.Request, e *hostEntry) bool {
	raw := e.cfg.GetScriptProfileJson()
	if len(raw) == 0 {
		return true
	}
	var p core.ScriptProfile
	if len(raw) > 128<<10 || json.Unmarshal(raw, &p) != nil {
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.RequestRulesUnavailable})
		return false
	}
	unavailable := func() bool {
		if p.FailClosed {
			errorpage.Write(w, r, errorpage.Page{Kind: errorpage.RequestRulesUnavailable})
			return false
		}
		return true
	}
	sum := sha256.Sum256([]byte(p.Source))
	if p.SHA256 != hex.EncodeToString(sum[:]) || s.cfg.Moe == nil {
		return unavailable()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 50*time.Millisecond)
	defer cancel()
	client := core.WAFClientIP{Mode: "direct"}
	if e.clientIP != nil {
		client = *e.clientIP
	} else if e.waf != nil {
		client = e.waf.ClientIP
	} else if e.geo != nil {
		client = e.geo.clientIP
	}
	ip, _ := resolveClientIP(r, client)
	runner := moehooks.Runner{Execute: func(ctx context.Context, kind, source string, input json.RawMessage) (json.RawMessage, error) {
		return s.cfg.Moe.Execute(ctx, moewire.Request{Kind: kind, Source: source, Input: input, Limits: moewire.Limits{Timeout: 50 * time.Millisecond}})
	}}
	v, err := runner.Request(ctx, p.Source, moehooks.RequestInput{Method: r.Method, Host: r.Host, Path: r.URL.EscapedPath(), ClientIP: ip, ServiceID: e.cfg.GetServiceId(), EnvironmentID: e.cfg.GetEnvId()})
	if err != nil {
		return unavailable()
	}
	switch v.Action {
	case "allow", "log":
		return true
	case "block":
		http.Error(w, "Request blocked", 403)
	case "redirect":
		http.Redirect(w, r, v.Location, v.Status)
	case "respond":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		for k, value := range v.Headers {
			w.Header().Set(k, value)
		}
		w.WriteHeader(v.Status)
		_, _ = w.Write([]byte(v.Body))
	}
	return false
}
