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

// scriptProfile is a host's request script, decoded and checked once when the table is applied
// (decodeScript). Requests only read it.
type scriptProfile struct {
	source     string
	failClosed bool
	// invalid: the profile could not be decoded at all, so not even its fail policy is known.
	invalid bool
	// verified: the source matches the checksum the panel sent with it.
	verified bool
}

// decodeScript decodes and verifies a host's script profile. It used to run on every request:
// up to 128 KiB of JSON and a SHA-256 of the source each time. nil: the host has no script.
func decodeScript(raw []byte) *scriptProfile {
	if len(raw) == 0 {
		return nil
	}
	var p core.ScriptProfile
	if len(raw) > 128<<10 || json.Unmarshal(raw, &p) != nil {
		return &scriptProfile{invalid: true}
	}
	sum := sha256.Sum256([]byte(p.Source))
	return &scriptProfile{source: p.Source, failClosed: p.FailClosed, verified: p.SHA256 == hex.EncodeToString(sum[:])}
}

// scriptFor returns the decoded profile for raw, reusing the copy of the table being replaced
// (and of other hosts in this table) when the bytes are the same: the key is the content, so
// a changed profile is decoded again and one no host carries any more is dropped with next.
// The caller holds s.mu (or is New).
func (s *Server) scriptFor(raw []byte, next map[string]*scriptProfile) *scriptProfile {
	if len(raw) == 0 {
		return nil
	}
	key := string(raw)
	p := next[key]
	if p == nil {
		if p = s.scripts[key]; p == nil {
			p = decodeScript(raw)
		}
		next[key] = p
	}
	return p
}

func (s *Server) scriptRequest(w http.ResponseWriter, r *http.Request, e *hostEntry) bool {
	p := e.script
	if p == nil {
		return true
	}
	if p.invalid {
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.RequestRulesUnavailable})
		return false
	}
	unavailable := func() bool {
		if p.failClosed {
			errorpage.Write(w, r, errorpage.Page{Kind: errorpage.RequestRulesUnavailable})
			return false
		}
		return true
	}
	if !p.verified || s.cfg.Moe == nil {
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
	v, err := runner.Request(ctx, p.source, moehooks.RequestInput{Method: r.Method, Host: r.Host, Path: r.URL.EscapedPath(), ClientIP: ip, ServiceID: e.cfg.GetServiceId(), EnvironmentID: e.cfg.GetEnvId()})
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
