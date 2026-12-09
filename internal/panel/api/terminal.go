package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

// Terminal limits (docs/API.md "Terminal"). The agent adds its own 16 sessions per node, 15
// minutes without input and 1 hour per session.
const (
	terminalPerUser = 3
	terminalPerOrg  = 10
	// terminalPerNode mirrors the agent's default cap, so the panel refuses before it relays;
	// one org may take at most half of a node's slots, so it cannot starve the others.
	terminalPerNode    = 16
	terminalPerOrgNode = terminalPerNode / 2
	terminalMaxInput   = 64 << 10
	// Browser→agent input shares the node's control stream with every other command, so it is
	// rate-limited per session (a paste of 64 KiB goes through at once, a flood is slowed).
	terminalInputRate  = 256 << 10 // bytes per second
	terminalInputBurst = terminalMaxInput
	terminalMaxCols    = 500
	terminalMaxRows    = 200
	terminalPing       = 30 * time.Second
	terminalWrite      = 10 * time.Second
	terminalCheck      = 5 * time.Second // bound on one access re-check
)

// terminalShells maps the ?shell= choice to an argv. Nothing from the request reaches the argv
// except through this table.
var terminalShells = map[string][]string{
	"":     nil, // the agent picks /bin/sh, /bin/bash, /bin/ash or busybox sh
	"sh":   {"/bin/sh"},
	"bash": {"/bin/bash"},
	"ash":  {"/bin/ash"},
}

// terminalCounter enforces the session caps of this panel process: per user, per org, per
// node, and per org on one node.
type terminalCounter struct {
	mu        sync.Mutex
	byUser    map[string]int
	byOrg     map[string]int
	byNode    map[string]int
	byOrgNode map[[2]string]int
}

// acquire takes a slot, or returns the error that refuses it.
func (c *terminalCounter) acquire(org, user, node string) *termError {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byUser == nil {
		c.byUser, c.byOrg, c.byNode, c.byOrgNode = map[string]int{}, map[string]int{}, map[string]int{}, map[[2]string]int{}
	}
	on := [2]string{org, node}
	switch {
	case c.byUser[user] >= terminalPerUser || c.byOrg[org] >= terminalPerOrg:
		return &termError{"session_limit", "too many open terminals (3 per user, 10 per team)"}
	case c.byNode[node] >= terminalPerNode:
		return &termError{"node_session_limit", "too many terminals are open on this instance's node (16 per node)"}
	case c.byOrgNode[on] >= terminalPerOrgNode:
		return &termError{"node_share_limit", "your team already uses half of this node's terminals (8 of 16)"}
	}
	c.byUser[user]++
	c.byOrg[org]++
	c.byNode[node]++
	c.byOrgNode[on]++
	return nil
}

func (c *terminalCounter) release(org, user, node string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	dec := func(m map[string]int, k string) {
		if m[k]--; m[k] <= 0 {
			delete(m, k)
		}
	}
	dec(c.byUser, user)
	dec(c.byOrg, org)
	dec(c.byNode, node)
	on := [2]string{org, node}
	if c.byOrgNode[on]--; c.byOrgNode[on] <= 0 {
		delete(c.byOrgNode, on)
	}
}

// terminalHandle is one open terminal in the registry: who opened it with which session, and
// a channel that asks the session to re-check its access now.
type terminalHandle struct {
	org, user string
	session   []byte // session token hash
	grant     string // OAuth grant of a CLI terminal
	recheck   chan struct{}
}

// terminalRegistry lists the open terminals of this panel process, so that revoking access
// (member removed or demoted, terminal_for_members turned off, logout) reaches them at once
// instead of at the next periodic check.
type terminalRegistry struct {
	mu sync.Mutex
	m  map[*terminalHandle]struct{}
}

func (g *terminalRegistry) add(h *terminalHandle) func() {
	g.mu.Lock()
	if g.m == nil {
		g.m = map[*terminalHandle]struct{}{}
	}
	g.m[h] = struct{}{}
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		delete(g.m, h)
		g.mu.Unlock()
	}
}

// recheck asks every open terminal of (org, user) to re-check its access; "" matches any.
func (g *terminalRegistry) recheck(org, user string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for h := range g.m {
		if (org == "" || h.org == org) && (user == "" || h.user == user) {
			select {
			case h.recheck <- struct{}{}:
			default: // a re-check is already pending
			}
		}
	}
}

// tokenBucket paces terminal input: take returns how long to wait before sending n bytes.
type tokenBucket struct {
	rate, burst, tokens float64
	last                time.Time
}

func (b *tokenBucket) take(n int, now time.Time) time.Duration {
	if b.last.IsZero() {
		b.tokens = b.burst
	} else {
		b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	}
	b.last = now
	b.tokens -= float64(n)
	if b.tokens >= 0 {
		return 0
	}
	return time.Duration(-b.tokens / b.rate * float64(time.Second))
}

// terminalAllowed checks whether role may open a terminal in envKind under org o.
func terminalAllowed(role core.Role, envKind core.EnvKind, o *core.Org) bool {
	return core.CanOperateTerminal(role, envKind, o.TerminalForMembers)
}

// termError is a failure reported inside the socket: {"type":"error","code","message"}.
type termError struct{ code, message string }

func (e *termError) Error() string { return e.code + ": " + e.message }

// sameOrigin is the WebSocket CSRF defence next to the token: browsers always send Origin on
// WebSocket handshakes, and a page on another origin must not reach a terminal with the
// user's cookies. The origin must be a panel origin (--panel-url's, the panel domain's, also
// the one being switched to or from) or the request's own host.
func (s *server) sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return false
	}
	u, err := url.Parse(o)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.Path != "" {
		return false
	}
	if s.secure(r) && u.Scheme != "https" {
		return false
	}
	for _, o := range s.panelOrigins() {
		if strings.EqualFold(o, u.Scheme+"://"+u.Host) {
			return true
		}
	}
	return strings.EqualFold(u.Host, r.Host)
}

const (
	terminalSubprotocol = "berth-terminal.v1"
	terminalCSRFPrefix  = "berth-csrf."
)

// csrfQuery is the double-submit check for the WebSocket handshake. Browsers send the CSRF token
// in Sec-WebSocket-Protocol ("berth-csrf.<token>") so it stays out of reverse-proxy URL logs;
// legacy ?csrf=<token> remains accepted for compatibility.
func (s *server) csrfQuery(r *http.Request) bool {
	cv := auth.CSRFTokenFor(r, s.secure(r))
	if cv == "" {
		return false
	}
	for _, hdr := range r.Header.Values("Sec-WebSocket-Protocol") {
		for part := range strings.SplitSeq(hdr, ",") {
			if tok, ok := strings.CutPrefix(strings.TrimSpace(part), terminalCSRFPrefix); ok && tok != "" {
				return subtle.ConstantTimeCompare([]byte(tok), []byte(cv)) == 1
			}
		}
	}
	q := r.URL.Query().Get("csrf")
	return q != "" && subtle.ConstantTimeCompare([]byte(q), []byte(cv)) == 1
}

func sizeParam(r *http.Request, name string, def, max int) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > max {
		return 0, &termError{"invalid", name + " must be between 1 and " + strconv.Itoa(max)}
	}
	return n, nil
}

type terminalPlan struct {
	inst *core.Instance
	argv []string
	cols int
	rows int
}

// planTerminal runs every check that does not need the socket. Errors are *termError.
func (s *server) planTerminal(ctx context.Context, r *http.Request, os store.OrgStore) (*terminalPlan, error) {
	o, err := os.Get(ctx)
	if err != nil {
		return nil, &termError{"internal", "could not load the team"}
	}
	inst, err := os.Instance(ctx, chi.URLParam(r, "instance"))
	if errors.Is(err, core.ErrNotFound) {
		return nil, &termError{"not_found", "instance not found"}
	}
	if err != nil {
		return nil, &termError{"internal", "could not load the instance"}
	}
	svc, err := os.Service(ctx, inst.ServiceID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, &termError{"not_found", "instance not found"}
	}
	if err != nil {
		return nil, &termError{"internal", "could not load the service"}
	}
	env, err := os.Environment(ctx, inst.EnvironmentID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, &termError{"not_found", "instance not found"}
	}
	if err != nil {
		return nil, &termError{"internal", "could not load the environment"}
	}
	effRole := s.effectiveRole(r, svc.ProjectID)
	if !terminalAllowed(effRole, env.Kind, o) {
		msg := "only owners can open terminals in this team"
		switch core.NormalizeRole(effRole) {
		case core.RoleViewer:
			msg = "viewers cannot open terminals"
		case core.RoleQA:
			if env.Kind == core.EnvProduction {
				msg = "QA cannot open terminals in production"
			}
		}
		return nil, &termError{"forbidden", msg}
	}
	argv, ok := terminalShells[r.URL.Query().Get("shell")]
	if !ok {
		return nil, &termError{"invalid", "shell must be sh, bash or ash"}
	}
	p := &terminalPlan{argv: argv}
	if p.cols, err = sizeParam(r, "cols", 80, terminalMaxCols); err != nil {
		return nil, err
	}
	if p.rows, err = sizeParam(r, "rows", 24, terminalMaxRows); err != nil {
		return nil, err
	}
	// Database proxy containers may hold shared platform TLS keys (/etc/berth-tls/) and
	// are managed infrastructure, never interactive user shells.
	if inst.Member == databases.ProxyMember {
		return nil, &termError{"forbidden", "database proxy instances do not support terminal access"}
	}
	switch inst.State {
	case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
	default:
		return nil, &termError{"not_found", "the instance is not running"}
	}
	if inst.ContainerID == "" || inst.NodeID == "" {
		return nil, &termError{"not_found", "the instance is not running"}
	}
	if s.d.Terminals == nil {
		return nil, &termError{"unavailable", "terminals are not available on this panel"}
	}
	n, err := s.d.Store.System().Node(ctx, inst.NodeID)
	if err != nil || n.Status != core.NodeOnline {
		return nil, &termError{"node_offline", "the instance's node is offline"}
	}
	p.inst = inst
	return p, nil
}

func isWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

type termControl struct {
	Type string `json:"type"`
	Cols int    `json:"cols,omitempty"`
	Rows int    `json:"rows,omitempty"`
}

type termServerMsg struct {
	Type  string `json:"type"`
	Shell string `json:"shell,omitempty"`
	Code  *int   `json:"code,omitempty"` // exit
}

func writeTermJSON(ctx context.Context, c *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, terminalWrite)
	defer cancel()
	return c.Write(wctx, websocket.MessageText, b)
}

func termErrorFrame(code, message string) map[string]string {
	return map[string]string{"type": "error", "code": code, "message": message}
}

// terminal relays a TTY exec session between the browser (WebSocket) and the instance's node
// agent. Handshake failures (session, Origin, CSRF token, membership) are plain HTTP errors and
// the socket never opens; everything after that is reported in the socket (docs/API.md).
// Neither input nor output is logged or audited.
func (s *server) terminal(w http.ResponseWriter, r *http.Request) {
	// An id that is not this org's is "not found" before anything else (AGENTS.md rule 2).
	if _, err := s.org(r).Instance(r.Context(), chi.URLParam(r, "instance")); err != nil {
		s.writeError(w, r, err)
		return
	}
	// Origin and the double-submit token guard ambient cookies. A bearer token is never ambient:
	// browsers cannot put Authorization on a WebSocket handshake, so only the CLI sends one.
	bearer := auth.BearerFrom(r.Context())
	if bearer == nil {
		if !s.sameOrigin(r) {
			s.writeError(w, r, forbidden("cross-origin terminal request"))
			return
		}
		if !s.csrfQuery(r) {
			s.writeError(w, r, auth.ErrCSRF)
			return
		}
	}
	ctx := r.Context()
	os := s.org(r)
	user := s.user(r)
	plan, planErr := s.planTerminal(ctx, r, os)
	if !isWebSocket(r) {
		if planErr != nil {
			s.writeError(w, r, termHTTPError(planErr))
			return
		}
		s.writeError(w, r, &Error{Status: http.StatusBadRequest, Code: codeInvalid, Message: "a WebSocket upgrade is required"})
		return
	}
	// Origin was checked above, with the panel origin as an extra allowed value. Negotiate only
	// terminalSubprotocol so any berth-csrf.<token> offer is never echoed back in the response.
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{terminalSubprotocol}})
	if err != nil {
		return
	}
	c.SetReadLimit(terminalMaxInput + 1)
	// The request context is not cancelled when a hijacked connection closes; the session's own
	// context is, by the reader below.
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	fail := func(code, msg string) {
		_ = writeTermJSON(sctx, c, termErrorFrame(code, msg))
		_ = c.Close(websocket.StatusPolicyViolation, code)
	}
	if planErr != nil {
		var te *termError
		if !errors.As(planErr, &te) {
			te = &termError{"internal", "internal error"}
		}
		fail(te.code, te.message)
		return
	}
	if te := s.terms.acquire(os.OrgID(), user.ID, plan.inst.NodeID); te != nil {
		fail(te.code, te.message)
		return
	}
	defer s.terms.release(os.OrgID(), user.ID, plan.inst.NodeID)
	h := &terminalHandle{org: os.OrgID(), user: user.ID, session: auth.SessionHashFrom(ctx), recheck: make(chan struct{}, 1)}
	if bearer != nil {
		h.grant = bearer.GrantID
	}
	defer s.termReg.add(h)()

	sess, err := s.d.Terminals.OpenTerminal(sctx, plan.inst.NodeID, core.TerminalRequest{
		InstanceID: plan.inst.ID, ContainerID: plan.inst.ContainerID, Argv: plan.argv, Cols: plan.cols, Rows: plan.rows,
	})
	if err != nil {
		fail("node_offline", "the instance's node is offline")
		return
	}
	defer sess.Close()
	s.relayTerminal(sctx, cancel, c, sess, plan, h, r, os)
}

// errRevoked: the caller lost access to an open terminal.
var errRevoked = &termError{"revoked", "your access to this terminal was revoked"}

// terminalAccess re-checks an open terminal: the login session is still valid and the same
// user's, the membership still exists with a role that may open terminals (owners, members
// while terminal_for_members is on), and the instance is still the live container the session
// was opened on. Only a definite answer revokes; a failing store keeps the session.
func (s *server) terminalAccess(ctx context.Context, h *terminalHandle, inst *core.Instance) *termError {
	ctx, cancel := context.WithTimeout(ctx, terminalCheck)
	defer cancel()
	gone := func(err error) bool { return errors.Is(err, core.ErrNotFound) }
	if h.session != nil {
		u, err := s.d.Store.System().SessionUser(ctx, h.session, s.now())
		if gone(err) || (err == nil && u.ID != h.user) {
			return errRevoked
		}
	}
	if h.grant != "" {
		// A revoked grant, an expired high-risk window or an org removed from the grant ends it.
		g, err := s.d.Store.System().OAuthGrant(ctx, h.grant)
		if gone(err) || (err == nil && (g.UserID != h.user || !g.HasOrg(h.org) ||
			!slices.Contains(oauth.EffectiveScopes(g, s.now()), oauth.ScopeTerminal))) {
			return errRevoked
		}
	}
	os := s.d.Store.Org(h.org)
	o, oerr := os.Get(ctx)
	if gone(oerr) {
		return errRevoked
	}
	svc, serr := os.Service(ctx, inst.ServiceID)
	if gone(serr) {
		return errRevoked
	}
	env, eerr := os.Environment(ctx, inst.EnvironmentID)
	if gone(eerr) {
		return errRevoked
	}
	if serr == nil && eerr == nil && oerr == nil {
		_, effRole, merr := s.effectiveProjectRoleForUser(ctx, h.org, svc.ProjectID, h.user)
		if gone(merr) || (merr == nil && !terminalAllowed(effRole, env.Kind, o)) {
			return errRevoked
		}
	}
	in, err := os.Instance(ctx, inst.ID)
	if gone(err) {
		return errRevoked
	}
	if err == nil {
		switch in.State {
		case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
			if in.ContainerID == inst.ContainerID && in.NodeID == inst.NodeID {
				return nil
			}
		}
		return &termError{"not_found", "the instance is not running any more"}
	}
	return nil
}

func termHTTPError(err error) error {
	var te *termError
	if !errors.As(err, &te) {
		return err
	}
	switch te.code {
	case "forbidden":
		return forbidden(te.message)
	case "not_found":
		return &Error{Status: http.StatusNotFound, Code: codeNotFound, Message: te.message}
	case "invalid":
		return invalid("", te.message)
	case "unavailable", "node_offline":
		return &Error{Status: http.StatusServiceUnavailable, Code: te.code, Message: te.message}
	}
	return errors.New(te.message)
}

func (s *server) relayTerminal(ctx context.Context, cancel context.CancelFunc, c *websocket.Conn, sess core.TerminalSession,
	plan *terminalPlan, h *terminalHandle, r *http.Request, os store.OrgStore) {
	var (
		started time.Time
		shell   string
		reason  string      // why the browser side ended, for the audit entry
		revoked *termError  // set when a re-check ended the session
		stopped atomic.Bool // revoked: no more input reaches the session
		mu      sync.Mutex
	)
	setReason := func(v string) {
		mu.Lock()
		if reason == "" {
			reason = v
		}
		mu.Unlock()
	}

	// browser → agent, paced by a token bucket: waiting for tokens stops reading the socket,
	// so a flood backs up to the browser instead of onto the node's stream.
	cfg := s.termCfg.Load()
	bucket := &tokenBucket{rate: cfg.rate, burst: cfg.burst}
	go func() {
		defer cancel()
		for {
			typ, b, err := c.Read(ctx)
			if err != nil {
				if websocket.CloseStatus(err) == websocket.StatusMessageTooBig {
					setReason("too_large")
				} else {
					setReason("closed")
				}
				return
			}
			switch typ {
			case websocket.MessageBinary:
				if len(b) > terminalMaxInput {
					setReason("too_large")
					_ = writeTermJSON(ctx, c, termErrorFrame("too_large", "terminal input is limited to 64 KiB per message"))
					return
				}
				if d := bucket.take(len(b), time.Now()); d > 0 {
					t := time.NewTimer(d)
					select {
					case <-ctx.Done():
						t.Stop()
						return
					case <-t.C:
					}
				}
				if stopped.Load() {
					return
				}
				if err := sess.Input(b); err != nil {
					return
				}
			case websocket.MessageText:
				var m termControl
				if json.Unmarshal(b, &m) != nil || m.Type != "resize" {
					continue // unknown control messages are ignored
				}
				if m.Cols < 1 || m.Rows < 1 {
					continue
				}
				if stopped.Load() {
					return
				}
				_ = sess.Resize(min(m.Cols, terminalMaxCols), min(m.Rows, terminalMaxRows))
			}
		}
	}()
	// Keepalive through proxies (a dead browser also ends the session here) and access
	// re-checks: on every tick, and at once when a revocation asks (terminalRegistry).
	go func() {
		t := time.NewTicker(cfg.check)
		defer t.Stop()
		check := func() bool {
			if te := s.terminalAccess(ctx, h, plan.inst); te != nil && ctx.Err() == nil {
				mu.Lock()
				revoked = te
				stopped.Store(true)
				mu.Unlock()
				setReason(te.code)
				// Tell the browser before cancelling: a cancelled read closes the socket.
				_ = writeTermJSON(ctx, c, termErrorFrame(te.code, te.message))
				_ = c.Close(websocket.StatusPolicyViolation, te.code)
				cancel()
				return false
			}
			return true
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-h.recheck:
				if !check() {
					return
				}
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, terminalWrite)
				err := c.Ping(pctx)
				pcancel()
				if err != nil {
					setReason("closed")
					cancel()
					return
				}
				if !check() {
					return
				}
			}
		}
	}()

	audit := func(action string, meta map[string]any) {
		meta["instance"] = plan.inst.ID
		meta["service"] = plan.inst.ServiceID
		meta["environment"] = plan.inst.EnvironmentID
		meta["shell"] = shell
		ar := r.WithContext(context.WithoutCancel(r.Context()))
		s.audit(ar, os, action, "instance:"+plan.inst.ID, meta)
	}

	ended := false
loop:
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				ended = true
				break loop
			}
			if ev.Started {
				started, shell = s.now(), ev.Shell
				audit("terminal.open", map[string]any{})
				if writeTermJSON(ctx, c, termServerMsg{Type: "ready", Shell: ev.Shell}) != nil {
					break loop
				}
				continue
			}
			if stopped.Load() {
				break loop
			}
			wctx, wcancel := context.WithTimeout(ctx, terminalWrite)
			err := c.Write(wctx, websocket.MessageBinary, ev.Data)
			wcancel()
			if err != nil {
				setReason("closed")
				break loop
			}
		case <-ctx.Done():
			break loop
		}
	}

	if !ended {
		// The browser went away: hang up and wait (bounded) for the exit status.
		sess.Close()
	}
	end := sess.End()
	mu.Lock()
	why, rev := reason, revoked
	mu.Unlock()
	if end.Code != "" && rev == nil {
		why = end.Code
	}
	if rev != nil {
		_ = c.CloseNow() // the error frame and close were sent by the re-check
	} else if ended && ctx.Err() == nil {
		if end.Code != "" {
			_ = writeTermJSON(ctx, c, termErrorFrame(end.Code, endMessage(end)))
		} else {
			code := end.ExitCode
			_ = writeTermJSON(ctx, c, termServerMsg{Type: "exit", Code: &code})
		}
		if end.Code != "" && started.IsZero() {
			_ = c.Close(websocket.StatusPolicyViolation, end.Code)
		} else {
			_ = c.Close(websocket.StatusNormalClosure, "")
		}
	} else {
		_ = c.CloseNow()
	}
	if !started.IsZero() {
		if why == "" {
			why = "exit"
		}
		audit("terminal.close", map[string]any{
			"duration_seconds": int(s.now().Sub(started).Seconds()),
			"exit_code":        end.ExitCode,
			"reason":           why,
		})
	}
}

// endMessage is a safe English sentence for an end code (agent messages are already safe, but
// the panel words the ones it knows itself).
func endMessage(e core.TerminalEnd) string {
	switch e.Code {
	case "node_offline":
		return "the instance's node is offline"
	case "session_limit":
		return "too many terminals are open on this node"
	case "idle_timeout":
		return "the terminal was closed after 15 minutes without input"
	case "max_duration":
		return "the terminal was closed after 1 hour"
	case "no_shell":
		return "no shell was found in the container; GET /orgs/{org}/instances/{instance}/diagnostics shows what the engine reports about it"
	case "not_found":
		return "the instance's container is not running"
	case "output_overflow":
		return "the connection was too slow for the terminal output"
	case "input_overflow":
		return "the process is not reading its input"
	case "node_busy":
		return "the instance's node did not accept terminal input in time"
	}
	if e.Message != "" {
		return e.Message
	}
	return "the terminal ended"
}

type instanceView struct {
	ID           string             `json:"id"`
	DeploymentID string             `json:"deployment_id"`
	NodeID       string             `json:"node_id"`
	NodeName     string             `json:"node_name"`
	NodeOnline   bool               `json:"node_online"`
	State        core.InstanceState `json:"state"`
	// Routed is false when an instance with a backend has no routing weight: the runtime-health
	// check withdrew it from traffic, so "healthy" alone does not mean it serves. Absent for
	// instances nothing is routed to (background services).
	Routed *bool `json:"routed,omitempty"`
	// HealthReason is why a healthy-state instance is failing right now (see core.Instance).
	HealthReason string    `json:"health_reason,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	// Member and Role label the instances of a replicated database: a member's ordinal and
	// replication role, or role "proxy" (no member).
	Member *int   `json:"member,omitempty"`
	Role   string `json:"role,omitempty"`
}

// serviceInstances lists the running instances (starting, healthy, draining) of a service in an
// environment, newest first, with their node's name and state (the terminal's picker).
func (s *server) serviceInstances(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, env, err := s.serviceEnv(ctx, r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ins, err := os.ServiceInstances(ctx, svc.ID, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	roles, err := memberRoles(ctx, os, svc, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	nodes := map[string]*core.Node{}
	out := make([]instanceView, 0, len(ins))
	for _, in := range slices.Backward(ins) {
		v := instanceView{ID: in.ID, DeploymentID: in.DeploymentID, NodeID: in.NodeID, State: in.State, HealthReason: in.HealthReason, CreatedAt: in.CreatedAt.UTC()}
		if in.BackendAddr != "" {
			routed := in.Weight > 0
			v.Routed = &routed
		}
		if roles != nil {
			if in.Member == databases.ProxyMember {
				v.Role = "proxy"
			} else {
				m := in.Member
				v.Member, v.Role = &m, string(roles[m])
			}
		}
		if in.NodeID != "" {
			n, ok := nodes[in.NodeID]
			if !ok {
				// nodes are platform rows (store.System); only the name and state are shown
				n, _ = s.d.Store.System().Node(ctx, in.NodeID)
				nodes[in.NodeID] = n
			}
			if n != nil {
				v.NodeName, v.NodeOnline = n.Name, n.Status == core.NodeOnline
			}
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, items(out))
}
