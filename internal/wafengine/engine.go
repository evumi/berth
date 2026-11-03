// Package wafengine is linked only into berth-waf, never the agent or panel.
package wafengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	coreruleset "github.com/corazawaf/coraza-coreruleset/v4"
	"github.com/corazawaf/coraza/v3"
	"github.com/corazawaf/coraza/v3/types"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

type entry struct {
	profile core.WAFProfile
	waf     coraza.WAF
}
type profiles map[string]entry
type pending struct {
	tx      types.Transaction
	profile core.WAFProfile
	expires time.Time
}

const maxTransactions = 128

type Engine struct {
	pendingMu sync.Mutex
	pending   map[string]pending
	version   string
	tab       atomic.Pointer[profiles]
	configure sync.Mutex
	slots     chan struct{}
}

func New(version string, concurrency int) *Engine {
	e := &Engine{pending: map[string]pending{}, version: version, slots: make(chan struct{}, max(1, min(concurrency, 64)))}
	p := profiles{}
	e.tab.Store(&p)
	return e
}
// compile is a var, not a plain func, so tests can inject a compile failure for a profile that
// otherwise passes Validate (there is no real input that reaches Coraza/CRS compilation while
// failing it).
var compile = func(p core.WAFProfile) (coraza.WAF, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	// Directives contain only validated integers and regexp-quoted/escaped literals.
	directives := fmt.Sprintf(`Include @coraza.conf-recommended
SecRuleEngine On
SecAuditEngine Off
SecDebugLogLevel 0
SecRequestBodyAccess On
SecResponseBodyAccess Off
SecRequestBodyLimit %d
SecRequestBodyInMemoryLimit %d
SecRequestBodyNoFilesLimit %d
SecRequestBodyLimitAction ProcessPartial
Include @crs-setup.conf.example
SecAction "id:10000,phase:1,pass,nolog,setvar:tx.blocking_paranoia_level=%d,setvar:tx.detection_paranoia_level=%d,setvar:tx.inbound_anomaly_score_threshold=%d"
`, max(p.BodyLimitKB*1024, 1), max(p.BodyLimitKB*1024, 1), max(p.BodyLimitKB*1024, 1), p.Paranoia, p.Paranoia, p.AnomalyThreshold)
	for i, x := range p.Exclusions {
		action := fmt.Sprintf("ctl:ruleRemoveById=%d", x.RuleID)
		if x.Target != "" {
			action = fmt.Sprintf("ctl:ruleRemoveTargetById=%d;%s", x.RuleID, x.Target)
		}
		if x.PathPrefix == "" {
			directives += fmt.Sprintf("SecAction \"id:%d,phase:1,pass,nolog,%s\"\n", 10001+i, action)
		} else {
			// Match the decoded URI path boundary, rather than interpolating an operator supplied by a tenant.
			// Coraza's quoted-string unescaper only turns \" into "; it leaves \\ alone (seclang
			// has no other escape). So the pattern must only escape the quote delimiter, never
			// double backslashes, or every metacharacter regexp.QuoteMeta backslash-escapes
			// (., (, ), etc.) ends up as a literal backslash in the compiled @rx and the
			// exclusion never matches.
			pattern := "^" + regexp.QuoteMeta(x.PathPrefix)
			pattern = strings.ReplaceAll(pattern, `"`, `\"`)
			directives += fmt.Sprintf("SecRule REQUEST_FILENAME \"@rx %s\" \"id:%d,phase:1,pass,nolog,%s\"\n", pattern, 10001+i, action)
		}
	}
	directives += "Include @owasp_crs/*.conf\n"
	if p.ResponseHeaders {
		directives += `SecRule TX:BLOCKING_OUTBOUND_ANOMALY_SCORE "@ge 4" "id:10250,phase:3,deny,status:403,nolog"` + "\n"
	}
	return coraza.NewWAF(coraza.NewWAFConfig().WithRootFS(coreruleset.FS).WithDirectives(directives))
}
// Configure compiles and applies every profile that compiles, independent of the others: one
// bad profile (or a hash collision between two different profiles claiming the same id) must
// not keep every other, perfectly good profile off the node. Failures are returned, not raised,
// so the caller never has a transport-level reason to restart the process over bad data — see
// wafwire.StatusError and the /configure handler below. Only structural problems that are not
// about any one profile's content (too many profiles, a cancelled request) are errors.
func (e *Engine) Configure(ctx context.Context, ps []core.WAFProfile) ([]core.WAFConfigureFailure, error) {
	if len(ps) > wafwire.MaxProfiles {
		return nil, errors.New("too many WAF profiles")
	}
	e.configure.Lock()
	defer e.configure.Unlock()
	next := profiles{}
	old := *e.tab.Load()
	var failed []core.WAFConfigureFailure
	for _, p := range ps {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if _, ok := next[p.ID]; ok {
			continue
		}
		if v, ok := old[p.ID]; ok {
			a, _ := json.Marshal(v.profile)
			b, _ := json.Marshal(p)
			if string(a) != string(b) {
				failed = append(failed, core.WAFConfigureFailure{ProfileID: p.ID, Reason: "profile id conflict"})
				continue
			}
			next[p.ID] = v
			continue
		}
		w, err := compile(p)
		if err != nil {
			failed = append(failed, core.WAFConfigureFailure{ProfileID: p.ID, Reason: "invalid profile"})
			continue
		}
		next[p.ID] = entry{p, w}
	}
	e.tab.Store(&next)
	return failed, nil
}
// acquire reserves an engine slot. When every slot is busy it waits, bounded by ctx's deadline,
// instead of rejecting instantly: a short burst above the configured concurrency (edge may admit
// more concurrent inspections than the engine has slots for) should queue briefly rather than
// fail the request. A context with no deadline has nothing to bound the wait by, so it is
// treated the same as an instantly full queue. The caller must release the slot via <-e.slots.
func (e *Engine) acquire(ctx context.Context) error {
	select {
	case e.slots <- struct{}{}:
		return nil
	default:
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("WAF busy")
	}
	select {
	case e.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (e *Engine) Inspect(ctx context.Context, r wafwire.Request) (wafwire.Verdict, error) {
	// There is no unbounded queue. The slot remains held even after the caller cancels, until Coraza returns.
	if err := e.acquire(ctx); err != nil {
		return wafwire.Verdict{}, err
	}
	defer func() { <-e.slots }()
	if ctx.Err() != nil {
		return wafwire.Verdict{}, ctx.Err()
	}
	v, ok := (*e.tab.Load())[r.ProfileID]
	if !ok {
		return wafwire.Verdict{}, errors.New("unknown WAF profile")
	}
	if len(r.URI) > 16384 || len(r.Method) > 32 || len(r.Headers) > 100 || len(r.Body) > v.profile.BodyLimitKB*1024 {
		return wafwire.Verdict{}, errors.New("WAF request exceeds limit")
	}
	if _, err := url.ParseRequestURI(r.URI); err != nil {
		return wafwire.Verdict{}, errors.New("invalid URI")
	}
	tx := v.waf.NewTransaction()
	retained := false
	defer func() {
		if !retained {
			_ = tx.Close()
		}
	}()
	tx.ProcessConnection(r.ClientIP, 0, "127.0.0.1", 0)
	tx.ProcessURI(r.URI, r.Method, r.Protocol)
	tx.SetServerName(r.Host)
	tx.AddRequestHeader("Host", r.Host)
	for k, vs := range r.Headers {
		if strings.EqualFold(k, "Host") {
			continue
		}
		for _, value := range vs {
			tx.AddRequestHeader(k, value)
		}
	}
	interruption := tx.ProcessRequestHeaders()
	if interruption == nil {
		if len(r.Body) > 0 {
			var err error
			interruption, _, err = tx.WriteRequestBody(r.Body)
			if err != nil {
				return wafwire.Verdict{}, errors.New("WAF body processing failed")
			}
		}
		if interruption == nil {
			var err error
			interruption, err = tx.ProcessRequestBody()
			if err != nil {
				return wafwire.Verdict{}, errors.New("WAF body processing failed")
			}
		}
	}
	out := verdict(tx, v.profile, interruption)
	if ctx.Err() != nil {
		return wafwire.Verdict{}, ctx.Err()
	}
	if v.profile.ResponseHeaders && r.Transaction != "" && out.Action != "block" {
		if len(r.Transaction) != 64 {
			return wafwire.Verdict{}, errors.New("invalid transaction")
		}
		e.pendingMu.Lock()
		e.pruneLocked(time.Now())
		if _, exists := e.pending[r.Transaction]; exists || len(e.pending) >= maxTransactions {
			e.pendingMu.Unlock()
			return wafwire.Verdict{}, errors.New("WAF response capacity exhausted")
		}
		e.pending[r.Transaction] = pending{tx: tx, profile: v.profile, expires: time.Now().Add(10 * time.Minute)}
		retained = true
		e.pendingMu.Unlock()
	}

	return out, nil
}
func verdict(tx types.Transaction, p core.WAFProfile, interruption *types.Interruption) wafwire.Verdict {
	out := wafwire.Verdict{Action: "allow", Matches: []core.WAFMatch{}}
	seen := map[int]bool{}
	for _, m := range tx.MatchedRules() {
		id := m.Rule().ID()
		security := false
		for _, tag := range m.Rule().Tags() {
			if strings.HasPrefix(tag, "attack-") {
				security = true
			}
		}
		if id < 900000 || seen[id] || !security {
			continue
		}
		seen[id] = true
		out.Matches = append(out.Matches, core.WAFMatch{RuleID: id})
		if len(out.Matches) == 32 {
			break
		}
	}
	if len(out.Matches) > 0 || interruption != nil {
		out.Action = "log"
	}
	if interruption != nil && p.Block {
		out.Action = "block"
	}
	return out
}
func (e *Engine) pruneLocked(now time.Time) {
	for key, v := range e.pending {
		if !now.Before(v.expires) {
			delete(e.pending, key)
			_ = v.tx.Close()
		}
	}
}
func (e *Engine) take(token, profile string) (pending, bool) {
	e.pendingMu.Lock()
	defer e.pendingMu.Unlock()
	e.pruneLocked(time.Now())
	v, ok := e.pending[token]
	if !ok || v.profile.ID != profile {
		return pending{}, false
	}
	delete(e.pending, token)
	return v, true
}
func (e *Engine) Release(r wafwire.Release) {
	if v, ok := e.take(r.Transaction, r.ProfileID); ok {
		_ = v.tx.Close()
	}
}
func (e *Engine) Reap() { e.pendingMu.Lock(); defer e.pendingMu.Unlock(); e.pruneLocked(time.Now()) }
func (e *Engine) Close() {
	e.pendingMu.Lock()
	defer e.pendingMu.Unlock()
	for key, v := range e.pending {
		delete(e.pending, key)
		_ = v.tx.Close()
	}
}
func (e *Engine) InspectResponse(ctx context.Context, r wafwire.Response) (wafwire.Verdict, error) {
	if err := e.acquire(ctx); err != nil {
		return wafwire.Verdict{}, err
	}
	defer func() { <-e.slots }()
	v, ok := e.take(r.Transaction, r.ProfileID)
	if !ok {
		return wafwire.Verdict{}, errors.New("WAF response transaction unavailable")
	}
	defer v.tx.Close()
	if ctx.Err() != nil {
		return wafwire.Verdict{}, ctx.Err()
	}
	if r.Status < 100 || r.Status > 599 || len(r.Headers) > 100 {
		return wafwire.Verdict{}, errors.New("invalid response")
	}
	for key, values := range r.Headers {
		for _, value := range values {
			v.tx.AddResponseHeader(key, value)
		}
	}
	interruption := v.tx.ProcessResponseHeaders(r.Status, r.Protocol)
	return verdict(v.tx, v.profile, interruption), nil
}
func (e *Engine) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /hello", func(w http.ResponseWriter, r *http.Request) {
		write(w, wafwire.Hello{Protocol: wafwire.Protocol, Version: e.version})
	})
	mux.HandleFunc("POST /configure", func(w http.ResponseWriter, r *http.Request) {
		var req wafwire.Configure
		if !decode(w, r, &req) {
			return
		}
		failed, err := e.Configure(r.Context(), req.Profiles)
		if err != nil {
			// A structural failure (too many profiles, a cancelled request), not about any one
			// profile's content. Per-profile failures are never a non-200: see ConfigureResult.
			http.Error(w, "invalid profiles", 422)
			return
		}
		write(w, wafwire.ConfigureResult{Failed: failed})
	})
	mux.HandleFunc("POST /response", func(w http.ResponseWriter, r *http.Request) {
		var req wafwire.Response
		if !decode(w, r, &req) {
			return
		}
		v, err := e.InspectResponse(r.Context(), req)
		if err != nil {
			http.Error(w, "inspection unavailable", 503)
			return
		}
		write(w, v)
	})
	mux.HandleFunc("POST /release", func(w http.ResponseWriter, r *http.Request) {
		var req wafwire.Release
		if !decode(w, r, &req) {
			return
		}
		e.Release(req)
		write(w, struct{}{})
	})
	mux.HandleFunc("POST /inspect", func(w http.ResponseWriter, r *http.Request) {
		var req wafwire.Request
		if !decode(w, r, &req) {
			return
		}
		v, err := e.Inspect(r.Context(), req)
		if err != nil {
			http.Error(w, "inspection unavailable", 503)
			return
		}
		write(w, v)
	})
	return mux
}
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, wafwire.MaxMessage))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil {
		http.Error(w, "invalid request", 400)
		return false
	}
	if d.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid request", 400)
		return false
	}
	return true
}
func write(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
