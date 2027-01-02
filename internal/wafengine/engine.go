// Package wafengine is linked only into berth-waf, never the agent or panel.
package wafengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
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
	// key is compileKey(profile): profiles that differ only in what compilation does not read
	// (block mode, timeout, client IP) share one compiled waf.
	key string
}
type profiles map[string]entry
type pending struct {
	tx      types.Transaction
	profile core.WAFProfile
	expires time.Time
}

type Engine struct {
	pendingMu sync.Mutex
	pending   map[string]pending
	version   string
	tab       atomic.Pointer[profiles]
	configure sync.Mutex
	slots     chan struct{}
	// maxPending bounds the transactions kept for response inspection. It follows the
	// process's memory budget (wafwire.ResponseTransactions), as the agent's admission does.
	maxPending int
}

// memoryBudgetMB is the Go memory limit in MiB (GOMEMLIMIT, which the agent sets from the
// plugin's memory budget), 0 when there is none.
func memoryBudgetMB() int {
	limit := debug.SetMemoryLimit(-1) // a negative value only reads the limit
	if limit <= 0 || limit == math.MaxInt64 {
		return 0
	}
	return int(limit >> 20)
}

func New(version string, concurrency int) *Engine {
	e := &Engine{pending: map[string]pending{}, version: version, slots: make(chan struct{}, max(1, min(concurrency, 64))),
		maxPending: wafwire.ResponseTransactions(memoryBudgetMB())}
	p := profiles{}
	e.tab.Store(&p)
	return e
}

// compile is a var, not a plain func, so tests can inject a compile failure for a profile that
// otherwise passes Validate (there is no real input that reaches Coraza/CRS compilation while
// failing it).
// The recommended configuration that ships with the rule set predates Coraza's argument limit
// rules: the engine kept the first 1000 arguments of a source and silently dropped the rest, so
// a request padded with 1000 harmless ones was inspected without the one that matters. The
// limit is raised (JSON APIs post documents with thousands of values) and a request beyond it
// is refused by RuleArgumentsLimit, which is in the range events report and exclusions accept:
// an application that really sends more can exclude it for a path, knowingly. Rule 10902 is
// for a body cut at the inspection limit: a cut
// JSON document does not parse, and the "failed to parse the request body" rule would deny a
// request only for its size, which the limit is documented never to do.

// truncatedHeader marks, inside the engine only, a request whose body was cut at the limit. A
// header of that name sent by a client is dropped before the transaction sees it.
const truncatedHeader = "X-Berth-Waf-Truncated"

const (
	// argumentsLimit is how many arguments of one source (query, path, body) are inspected.
	argumentsLimit = 4000
	// RuleArgumentsLimit (phase 1) and the next id (phase 2) refuse a request with more.
	RuleArgumentsLimit = 999900
)

// errOverLimit: the request is beyond what the engine inspects at all (URI length, header
// count). It is refused like a rule match, never passed on by the fail policy: an attacker
// would only need a long URI or many headers to switch the inspection off.
var errOverLimit = errors.New("WAF request exceeds limit")

// compileKey identifies what compile builds a rule set from. A profile's id hashes every field,
// so flipping log to block, changing the timeout or a Cloudflare range refresh would otherwise
// compile (and hold in memory) a second CRS instance for the same rules. Block and the timeout
// act in verdict/the caller, never in the compiled directives. TestCompileKeyCoversProfileFields
// fails when a profile field is added without deciding which side it is on.
func compileKey(p core.WAFProfile) string {
	b, _ := json.Marshal(struct {
		Paranoia, Threshold, BodyLimitKB int
		ResponseHeaders, APICompat       bool
		SSRF                             string
		Exclusions                       []core.WAFExclusion
	}{p.Paranoia, p.AnomalyThreshold, p.BodyLimitKB, p.ResponseHeaders, p.APICompat, p.SSRFMode(), p.Exclusions})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// apiCompatDirective widens the CRS allow-lists in crs-setup (it must run before the rules are
// included: rule 901 only fills these variables when they are unset). Both values are fixed
// constants; TRACE and CONNECT stay refused, as do all other content types.
const apiCompatDirective = `SecAction "id:10300,phase:1,pass,nolog,setvar:'tx.allowed_methods=GET HEAD POST OPTIONS PUT PATCH DELETE',setvar:'tx.allowed_request_content_type=|application/x-www-form-urlencoded| |multipart/form-data| |text/xml| |application/xml| |application/soap+xml| |application/json| |application/merge-patch+json| |application/json-patch+json| |application/vnd.api+json| |application/x-ndjson| |application/graphql| |application/octet-stream| |text/plain|'"
`

var compile = func(p core.WAFProfile) (coraza.WAF, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	// Directives contain only validated integers and regexp-quoted/escaped literals.
	// No SecRxPreFilter: it would cost a third less on JSON bodies, but Coraza 3.8.1 skips patterns
	// that do match (TestCRSBlocksWhatALiteralFilterWouldSkip).
	var directives strings.Builder
	fmt.Fprintf(&directives, `Include @coraza.conf-recommended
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
SecArgumentsLimit %d
SecRule ARGUMENTS_LIMIT_REACHED "@eq 1" "id:%d,phase:1,t:none,deny,status:400,nolog,tag:'attack-generic'"
SecRule ARGUMENTS_LIMIT_REACHED "@eq 1" "id:%d,phase:2,t:none,deny,status:400,nolog,tag:'attack-generic'"
SecRule REQUEST_HEADERS:`+truncatedHeader+` "@streq 1" "id:10902,phase:1,t:none,pass,nolog,ctl:ruleRemoveById=200002"
`, max(p.BodyLimitKB*1024, 1), max(p.BodyLimitKB*1024, 1), max(p.BodyLimitKB*1024, 1), p.Paranoia, p.Paranoia, p.AnomalyThreshold, argumentsLimit, RuleArgumentsLimit, RuleArgumentsLimit+1)
	if p.APICompat {
		directives.WriteString(apiCompatDirective)
	}
	for i, x := range p.Exclusions {
		action := fmt.Sprintf("ctl:ruleRemoveById=%d", x.RuleID)
		if x.Target != "" {
			action = fmt.Sprintf("ctl:ruleRemoveTargetById=%d;%s", x.RuleID, x.Target)
		}
		if x.PathPrefix == "" {
			fmt.Fprintf(&directives, "SecAction \"id:%d,phase:1,pass,nolog,%s\"\n", 10001+i, action)
		} else {
			// Match the decoded URI path boundary, rather than interpolating an operator supplied by a tenant.
			// Coraza's quoted-string unescaper only turns \" into "; it leaves \\ alone (seclang
			// has no other escape). So the pattern must only escape the quote delimiter, never
			// double backslashes, or every metacharacter regexp.QuoteMeta backslash-escapes
			// (., (, ), etc.) ends up as a literal backslash in the compiled @rx and the
			// exclusion never matches.
			pattern := "^" + regexp.QuoteMeta(x.PathPrefix)
			pattern = strings.ReplaceAll(pattern, `"`, `\"`)
			fmt.Fprintf(&directives, "SecRule REQUEST_FILENAME \"@rx %s\" \"id:%d,phase:1,pass,nolog,%s\"\n", pattern, 10001+i, action)
		}
	}
	directives.WriteString(ssrfDirectives(p.SSRFMode()))
	directives.WriteString("Include @owasp_crs/*.conf\n")
	if p.ResponseHeaders {
		directives.WriteString(`SecRule TX:BLOCKING_OUTBOUND_ANOMALY_SCORE "@ge 4" "id:10250,phase:3,deny,status:403,nolog"` + "\n")
	}
	return coraza.NewWAF(coraza.NewWAFConfig().WithRootFS(coreruleset.FS).WithDirectives(directives.String()))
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
	// Compiled rule sets by compileKey, from the previous table and from this call, so a profile
	// that differs only in uncompiled fields reuses one instead of compiling its own.
	compiled := map[string]coraza.WAF{}
	for _, v := range old {
		compiled[v.key] = v.waf
	}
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
		// Validate covers fields the key leaves out (timeout, client IP), so a profile is
		// checked even when it reuses another's compiled rules.
		if p.Validate() != nil {
			failed = append(failed, core.WAFConfigureFailure{ProfileID: p.ID, Reason: "invalid profile"})
			continue
		}
		key := compileKey(p)
		w, ok := compiled[key]
		if !ok {
			var err error
			if w, err = compile(p); err != nil {
				// The directives hold only validated settings, so the error carries no request data;
				// saying why beats a bare "invalid profile" (an unwritable temp dir looked like one).
				failed = append(failed, core.WAFConfigureFailure{ProfileID: p.ID, Reason: compileReason(err)})
				continue
			}
			compiled[key] = w
		}
		next[p.ID] = entry{p, w, key}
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
	if len(r.Body) > v.profile.BodyLimitKB*1024 {
		return wafwire.Verdict{}, errOverLimit // the edge cuts bodies at the limit: a caller's bug
	}
	if len(r.URI) > 16384 || len(r.Method) > 32 || len(r.Headers) > 100 {
		// A verdict, not an error: blocked in block mode, logged otherwise, whatever the
		// fail policy is.
		out := wafwire.Verdict{Action: "log", Matches: []core.WAFMatch{}}
		if v.profile.Block {
			out.Action = "block"
		}
		return out, nil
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
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, truncatedHeader) {
			continue
		}
		for _, value := range vs {
			tx.AddRequestHeader(k, value)
		}
	}
	if r.Truncated {
		tx.AddRequestHeader(truncatedHeader, "1")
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
		now := time.Now()
		var expired []types.Transaction
		e.pendingMu.Lock()
		if len(e.pending) >= e.maxPending {
			expired = e.pruneLocked(now)
		}
		if _, exists := e.pending[r.Transaction]; exists || len(e.pending) >= e.maxPending {
			e.pendingMu.Unlock()
			closeTransactions(expired)
			return wafwire.Verdict{}, errors.New("WAF response capacity exhausted")
		}
		e.pending[r.Transaction] = pending{tx: tx, profile: v.profile, expires: now.Add(10 * time.Minute)}
		retained = true
		e.pendingMu.Unlock()
		closeTransactions(expired)
	}

	return out, nil
}

var emptyWAFMatches = []core.WAFMatch{}

func verdict(tx types.Transaction, p core.WAFProfile, interruption *types.Interruption) wafwire.Verdict {
	out := wafwire.Verdict{Action: "allow", Matches: emptyWAFMatches}
	var seen map[int]bool
	for _, m := range tx.MatchedRules() {
		id := m.Rule().ID()
		if id < 900000 || seen[id] {
			continue
		}
		security := false
		for _, tag := range m.Rule().Tags() {
			if strings.HasPrefix(tag, "attack-") {
				security = true
				break
			}
		}
		if !security {
			continue
		}
		if seen == nil {
			seen = make(map[int]bool, 4)
			out.Matches = make([]core.WAFMatch, 0, 4)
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
func closeTransactions(txs []types.Transaction) {
	for _, tx := range txs {
		_ = tx.Close()
	}
}
func (e *Engine) pruneLocked(now time.Time) []types.Transaction {
	var expired []types.Transaction
	for key, v := range e.pending {
		if !now.Before(v.expires) {
			delete(e.pending, key)
			expired = append(expired, v.tx)
		}
	}
	return expired
}
func (e *Engine) take(token, profile string) (pending, bool) {
	e.pendingMu.Lock()
	v, ok := e.pending[token]
	if !ok || v.profile.ID != profile {
		e.pendingMu.Unlock()
		return pending{}, false
	}
	delete(e.pending, token)
	e.pendingMu.Unlock()
	if !time.Now().Before(v.expires) {
		_ = v.tx.Close()
		return pending{}, false
	}
	return v, true
}
func (e *Engine) Release(r wafwire.Release) {
	if v, ok := e.take(r.Transaction, r.ProfileID); ok {
		_ = v.tx.Close()
	}
}
func (e *Engine) Reap() {
	e.pendingMu.Lock()
	expired := e.pruneLocked(time.Now())
	e.pendingMu.Unlock()
	closeTransactions(expired)
}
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

// compileReason is a bounded, single-line description of a compile failure.
func compileReason(err error) string {
	r := strings.Join(strings.Fields("compile failed: "+err.Error()), " ")
	if len(r) > 200 {
		r = r[:200]
	}
	return r
}
