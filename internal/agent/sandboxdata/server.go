// Package sandboxdata implements the worker-local direct HTTP/WebSocket sandbox data plane
// (P2d). It verifies per-sandbox Ed25519 tokens (bst_v1.*) locally with zero panel round-trips,
// streams exec/PTY/large binary files/tarballs directly between the client (via Traefik node
// routing) and the local container, starts lazily only when active sandboxes > 0, and reports
// activity + transfer deltas back to the panel on Heartbeat.
package sandboxdata

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/sandboxtoken"
)

const (
	defaultMaxStreamBytes = core.DefaultSandboxStreamFileBytes
	maxStreamBytes        = core.MaxSandboxStreamFileBytes
	maxExecBodyBytes      = 2 << 20
	maxJSONFileBytes      = 6 << 20
	maxConcurrentStreams  = 64
	// Uploads and downloads, running or waiting for their turn in the backend. They last as long as
	// their client takes, so they are counted apart from the other streams.
	maxTransfers    = 64
	maxOrgTransfers = maxTransfers / 2
)

// WatchEvent represents one filesystem change event emitted by /files/watch SSE.
type WatchEvent struct {
	Type  string    `json:"type"` // "create" | "modify" | "delete" | "rename"
	Path  string    `json:"path"`
	IsDir bool      `json:"is_dir,omitempty"`
	At    time.Time `json:"at"`
}

// PTYEvent is one event from an attached interactive container PTY.
type PTYEvent struct {
	Started  bool
	Shell    string
	Data     []byte
	Exited   bool
	ExitCode int
	ErrMsg   string
}

// PTYSession is a bidirectional interactive terminal attached to a local sandbox container.
type PTYSession interface {
	Events() <-chan PTYEvent
	Write([]byte) error
	Resize(cols, rows uint32) error
	Close()
}

// Backend is what the direct sandbox data-plane server needs from the local agent runtime.
type Backend interface {
	Exec(ctx context.Context, req *agentpb.SandboxExecStart, emit func(*agentpb.SandboxExecOutput) bool) error
	FileOp(ctx context.Context, req *agentpb.SandboxFileOp) (*agentpb.SandboxFileResult, error)
	StreamReadFile(ctx context.Context, sandboxID, orgID, filePath string, archiveTarGz bool, maxBytes int64, dst io.Writer) (int64, error)
	StreamWriteFile(ctx context.Context, sandboxID, orgID, filePath string, mode int, archiveTarGz bool, maxBytes int64, src io.Reader) (int64, error)
	Usage(ctx context.Context, req *agentpb.SandboxUsage) (*agentpb.SandboxUsageResult, error)
	// Optional P2e capabilities (return nil / ErrUnsupported when not wired).
	OpenPTY(ctx context.Context, sandboxID, orgID string, argv []string, cols, rows uint32) (PTYSession, error)
	ProcessOp(ctx context.Context, req *agentpb.SandboxProcessOp) (*agentpb.SandboxProcessResult, error)
	WatchFiles(ctx context.Context, sandboxID, orgID, dirPath string, debounce time.Duration, emit func(WatchEvent) bool) error
	CodeOp(ctx context.Context, req *agentpb.SandboxCodeOp) (*agentpb.SandboxCodeResult, error)
}

// ErrUnsupported indicates an optional P2e feature is not available on this backend.
var ErrUnsupported = errors.New("operation not supported")

type deltaAccum struct {
	lastActivityUnix int64
	execCount        int64
	dataRxBytes      int64
	dataTxBytes      int64
}

type activeStream struct {
	sandboxID string
	jti       string
	epoch     int
	cancel    context.CancelFunc
}

// Server serves direct sandbox data-plane HTTP/WS requests on the worker node's mesh IP.
type Server struct {
	log     *slog.Logger
	nodeID  string
	backend Backend
	now     func() time.Time

	authMu      sync.RWMutex
	keys        sandboxtoken.Keys
	revocations *sandboxtoken.RevocationList

	streamsMu sync.Mutex
	streams   map[uint64]activeStream
	nextSID   uint64

	srvMu  sync.Mutex
	srv    *http.Server
	ln     net.Listener
	port   int
	bindIP string

	sem chan struct{}

	transfersMu  sync.Mutex
	transfers    int
	orgTransfers map[string]int

	deltaMu sync.Mutex
	deltas  map[string]*deltaAccum
}

// New creates a lazy direct sandbox data-plane Server (consumes zero ports until EnsureStarted).
func New(nodeID string, backend Backend, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		log:         log,
		nodeID:      nodeID,
		backend:     backend,
		now:         time.Now,
		keys:        sandboxtoken.Keys{},
		revocations: sandboxtoken.NewRevocationList(),
		streams:     map[uint64]activeStream{},
		sem:         make(chan struct{}, maxConcurrentStreams),
		deltas:      map[string]*deltaAccum{},

		orgTransfers: map[string]int{},
	}
}

// SetNodeID updates the expected node ID segment in /v1/n/{node}/sandboxes/{sandbox}/...
func (s *Server) SetNodeID(nodeID string) {
	if s == nil {
		return
	}
	s.authMu.Lock()
	s.nodeID = nodeID
	s.authMu.Unlock()
}

// SyncAuth atomically replaces the Ed25519 public verification keys and revocation snapshot
// pushed from berth-panel via SyncSandboxAuth.
func (s *Server) SyncAuth(pubKeys [][]byte, tokenEpochs map[string]int32, revoked []*agentpb.RevokedSandboxJTI) {
	if s == nil {
		return
	}
	keys := sandboxtoken.NewKeys(pubKeys...)
	epochs := make(map[string]int, len(tokenEpochs))
	for id, ep := range tokenEpochs {
		epochs[id] = int(ep)
	}
	jtis := make(map[string]int64, len(revoked))
	for _, r := range revoked {
		if r.GetJti() != "" {
			jtis[r.GetJti()] = r.GetExpiresUnix()
		}
	}
	s.authMu.Lock()
	s.keys = keys
	s.authMu.Unlock()
	now := s.now()
	s.revocations.Replace(epochs, jtis, now)
	s.cancelRevokedStreams(now)
}

func (s *Server) registerStream(parent context.Context, claims *sandboxtoken.Claims) (context.Context, func()) {
	var ctx context.Context
	var cancel context.CancelFunc
	if claims != nil && claims.Exp > 0 {
		exp := time.Unix(claims.Exp, 0)
		// Respect s.now() for deterministic tests as well as wall-clock expiry.
		if rem := exp.Sub(s.now()); rem <= 0 {
			ctx, cancel = context.WithCancel(parent)
			cancel()
		} else {
			ctx, cancel = context.WithTimeout(parent, rem)
		}
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	s.streamsMu.Lock()
	if s.streams == nil {
		s.streams = map[uint64]activeStream{}
	}
	s.nextSID++
	sid := s.nextSID
	if claims != nil {
		s.streams[sid] = activeStream{
			sandboxID: claims.Sandbox,
			jti:       claims.JTI,
			epoch:     claims.Epoch,
			cancel:    cancel,
		}
	}
	s.streamsMu.Unlock()
	return ctx, func() {
		cancel()
		s.streamsMu.Lock()
		delete(s.streams, sid)
		s.streamsMu.Unlock()
	}
}

func (s *Server) cancelRevokedStreams(now time.Time) {
	s.streamsMu.Lock()
	var toCancel []context.CancelFunc
	for id, st := range s.streams {
		c := &sandboxtoken.Claims{Sandbox: st.sandboxID, JTI: st.jti, Epoch: st.epoch}
		if s.revocations.Check(c, now) != nil {
			toCancel = append(toCancel, st.cancel)
			delete(s.streams, id)
		}
	}
	s.streamsMu.Unlock()
	for _, fn := range toCancel {
		fn()
	}
}

func (s *Server) tokenStillValid(claims *sandboxtoken.Claims) bool {
	if claims == nil {
		return false
	}
	now := s.now()
	if claims.Exp <= now.Unix() {
		return false
	}
	return s.revocations.Check(claims, now) == nil
}

// EnsureStarted lazily binds and starts the HTTP server on bindIP:0 (reusing existing listener
// when already running on the same IP) and returns the active TCP port.
func (s *Server) EnsureStarted(bindIP string) (int, error) {
	if s == nil {
		return 0, nil
	}
	if bindIP == "" {
		bindIP = "127.0.0.1"
	}
	s.srvMu.Lock()
	defer s.srvMu.Unlock()
	if s.srv != nil && s.bindIP == bindIP && s.port > 0 {
		return s.port, nil
	}
	if s.srv != nil {
		_ = s.srv.Close()
		s.srv, s.ln, s.port = nil, nil, 0
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bindIP, "0"))
	if err != nil {
		return 0, fmt.Errorf("listen sandbox data plane on %s: %w", bindIP, err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	s.srv, s.ln, s.port, s.bindIP = srv, ln, port, bindIP
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Warn("sandbox data plane server exited", "err", err)
		}
	}()
	return port, nil
}

// Port returns the currently bound TCP port (0 when stopped).
func (s *Server) Port() int {
	if s == nil {
		return 0
	}
	s.srvMu.Lock()
	defer s.srvMu.Unlock()
	return s.port
}

// Stop shuts down the data-plane listener cleanly so idle nodes keep zero extra sockets/RAM.
func (s *Server) Stop() {
	if s == nil {
		return
	}
	s.srvMu.Lock()
	srv := s.srv
	s.srv, s.ln, s.port, s.bindIP = nil, nil, 0, ""
	s.srvMu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
}

// DrainUsageDeltas returns and clears accumulated per-sandbox activity/transfer deltas for Heartbeat.
func (s *Server) DrainUsageDeltas() []*agentpb.SandboxUsageDelta {
	if s == nil {
		return nil
	}
	s.deltaMu.Lock()
	if len(s.deltas) == 0 {
		s.deltaMu.Unlock()
		return nil
	}
	out := make([]*agentpb.SandboxUsageDelta, 0, len(s.deltas))
	for id, d := range s.deltas {
		out = append(out, &agentpb.SandboxUsageDelta{
			SandboxId:        id,
			LastActivityUnix: d.lastActivityUnix,
			ExecCount:        d.execCount,
			DataRxBytes:      d.dataRxBytes,
			DataTxBytes:      d.dataTxBytes,
		})
	}
	s.deltas = map[string]*deltaAccum{}
	s.deltaMu.Unlock()
	return out
}

func (s *Server) recordDelta(sandboxID string, execs, rxBytes, txBytes int64) {
	if sandboxID == "" {
		return
	}
	nowUnix := s.now().Unix()
	s.deltaMu.Lock()
	d := s.deltas[sandboxID]
	if d == nil {
		d = &deltaAccum{}
		s.deltas[sandboxID] = d
	}
	if nowUnix > d.lastActivityUnix {
		d.lastActivityUnix = nowUnix
	}
	d.execCount += execs
	d.dataRxBytes += rxBytes
	d.dataTxBytes += txBytes
	s.deltaMu.Unlock()
}

// Handler returns the http.Handler for direct sandbox data-plane routes (also used directly in unit tests).
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// Strict CORS for browser/SDK direct access without cookies.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Berth-Sandbox-Token")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Expected path: /v1/n/{node}/sandboxes/{sandbox}/{subpath...}
	nodeID, sbxID, sub, ok := parseDataPath(r.URL.Path)
	if !ok {
		writeErrJSON(w, http.StatusNotFound, "not_found", "route not found")
		return
	}
	s.authMu.RLock()
	expectedNode := s.nodeID
	s.authMu.RUnlock()
	if expectedNode != "" && nodeID != expectedNode {
		writeErrJSON(w, http.StatusNotFound, "not_found", "node mismatch")
		return
	}

	allowQueryTok := (sub == "exec/ws" || sub == "terminal" || sub == "files/watch") && r.Method == http.MethodGet
	claims, status, code, msg := s.authenticate(r, nodeID, sbxID, allowQueryTok)
	if claims == nil {
		writeErrJSON(w, status, code, msg)
		return
	}

	switch {
	case sub == "exec" && r.Method == http.MethodPost:
		if !requireCap(w, claims, sandboxtoken.CapExec) {
			return
		}
		s.handleExec(w, r, claims)
	case sub == "exec/ws" && r.Method == http.MethodGet:
		if !requireCap(w, claims, sandboxtoken.CapExec) {
			return
		}
		s.handleExecWS(w, r, claims)
	case sub == "terminal" && r.Method == http.MethodGet:
		if !requireCap(w, claims, sandboxtoken.CapPTY) {
			return
		}
		s.handleTerminalWS(w, r, claims)
	case sub == "stats" && r.Method == http.MethodGet:
		if !requireCap(w, claims, sandboxtoken.CapStats) {
			return
		}
		s.handleStats(w, r, claims)
	case sub == "files" && r.Method == http.MethodGet:
		if !requireCap(w, claims, sandboxtoken.CapFilesRead) {
			return
		}
		s.handleFilesGet(w, r, claims)
	case sub == "files" && r.Method == http.MethodPut:
		if !requireCap(w, claims, sandboxtoken.CapFilesWrite) {
			return
		}
		s.handleFilesPut(w, r, claims)
	case sub == "files" && r.Method == http.MethodDelete:
		if !requireCap(w, claims, sandboxtoken.CapFilesWrite) {
			return
		}
		s.handleFilesDelete(w, r, claims)
	case sub == "files/stream" && r.Method == http.MethodGet:
		if !requireCap(w, claims, sandboxtoken.CapFilesRead) {
			return
		}
		s.handleFilesStreamGet(w, r, claims)
	case sub == "files/stream" && r.Method == http.MethodPut:
		if !requireCap(w, claims, sandboxtoken.CapFilesWrite) {
			return
		}
		s.handleFilesStreamPut(w, r, claims)
	case sub == "files/watch" && r.Method == http.MethodGet:
		if !requireCap(w, claims, sandboxtoken.CapWatch) {
			return
		}
		s.handleFilesWatch(w, r, claims)
	case sub == "processes" || strings.HasPrefix(sub, "processes/"):
		if !requireCap(w, claims, sandboxtoken.CapProcesses) {
			return
		}
		s.handleProcesses(w, r, claims, sub)
	case sub == "code/contexts" || strings.HasPrefix(sub, "code/contexts/") || sub == "code/run":
		if !requireCap(w, claims, sandboxtoken.CapInterpreter) {
			return
		}
		s.handleCode(w, r, claims, sub)
	default:
		writeErrJSON(w, http.StatusNotFound, "not_found", "route not found")
	}
}

func parseDataPath(p string) (nodeID, sandboxID, sub string, ok bool) {
	rest, found := strings.CutPrefix(p, "/v1/n/")
	if !found {
		return "", "", "", false
	}
	node, afterNode, found := strings.Cut(rest, "/sandboxes/")
	if !found || node == "" {
		return "", "", "", false
	}
	sbx, tail, found := strings.Cut(afterNode, "/")
	if !found || sbx == "" || tail == "" {
		return "", "", "", false
	}
	return node, sbx, strings.TrimSuffix(tail, "/"), true
}

func extractToken(r *http.Request, allowQuery bool) string {
	if h := strings.TrimSpace(r.Header.Get("Authorization")); h != "" {
		if scheme, tok, ok := strings.Cut(h, " "); ok && strings.EqualFold(scheme, "Bearer") {
			return strings.TrimSpace(tok)
		}
	}
	if h := strings.TrimSpace(r.Header.Get("X-Berth-Sandbox-Token")); h != "" {
		return h
	}
	if allowQuery {
		if q := strings.TrimSpace(r.URL.Query().Get("token")); q != "" {
			return q
		}
	}
	return ""
}

func (s *Server) authenticate(r *http.Request, nodeID, sandboxID string, allowQuery bool) (*sandboxtoken.Claims, int, string, string) {
	raw := extractToken(r, allowQuery)
	if raw == "" {
		return nil, http.StatusUnauthorized, "unauthorized", "sandbox token required"
	}
	s.authMu.RLock()
	keys := s.keys
	s.authMu.RUnlock()
	now := s.now()
	claims, err := sandboxtoken.Verify(raw, keys, now)
	if err != nil {
		return nil, http.StatusUnauthorized, "unauthorized", "invalid or expired sandbox token"
	}
	if err := s.revocations.Check(claims, now); err != nil {
		return nil, http.StatusUnauthorized, "unauthorized", "sandbox token revoked"
	}
	if claims.Sandbox != sandboxID {
		return nil, http.StatusForbidden, "forbidden", "token is scoped to a different sandbox"
	}
	if claims.Node != "" && nodeID != "" && claims.Node != nodeID {
		return nil, http.StatusForbidden, "forbidden", "token is scoped to a different node"
	}
	return claims, http.StatusOK, "", ""
}

func requireCap(w http.ResponseWriter, c *sandboxtoken.Claims, capName string) bool {
	if !c.HasCapability(capName) {
		writeErrJSON(w, http.StatusForbidden, "forbidden", "sandbox token lacks capability "+capName)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func safeBackendError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "not found"):
		return "resource not found"
	case strings.Contains(low, "read-only"):
		return "workspace /home/user is read-only"
	case strings.Contains(low, "escapes") || strings.Contains(low, "outside allowed") || strings.Contains(low, "symlink"):
		return "path is not allowed"
	case strings.Contains(low, "exceeds maximum") || strings.Contains(low, "too large") || strings.Contains(low, "limit"):
		return msg
	case strings.Contains(low, "must be") || strings.Contains(low, "required") || strings.Contains(low, "invalid") || strings.Contains(low, "unsupported") || strings.Contains(low, "not a regular") || strings.Contains(low, "not a directory") || strings.Contains(low, "no longer running"):
		return msg
	default:
		return "sandbox operation failed"
	}
}

func writeErrJSON(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	})
}

func (s *Server) acquireStream(w http.ResponseWriter) (func(), bool) {
	select {
	case s.sem <- struct{}{}:
		return func() { <-s.sem }, true
	default:
		writeErrJSON(w, http.StatusTooManyRequests, "rate_limited", "too many concurrent data-plane streams on this node")
		return nil, false
	}
}

// acquireTransfer counts an upload or download. The backend runs only a few at once, so one
// organization with many stalled clients would otherwise fill the queue and turn everybody away.
func (s *Server) acquireTransfer(w http.ResponseWriter, orgID string) (func(), bool) {
	s.transfersMu.Lock()
	ok := s.transfers < maxTransfers && s.orgTransfers[orgID] < maxOrgTransfers
	if ok {
		s.transfers++
		s.orgTransfers[orgID]++
	}
	s.transfersMu.Unlock()
	if !ok {
		writeErrJSON(w, http.StatusTooManyRequests, "rate_limited", "too many concurrent file transfers on this node")
		return nil, false
	}
	return func() {
		s.transfersMu.Lock()
		defer s.transfersMu.Unlock()
		s.transfers--
		if s.orgTransfers[orgID]--; s.orgTransfers[orgID] == 0 {
			delete(s.orgTransfers, orgID)
		}
	}, true
}

// ---- Exec ----

type execReq struct {
	Argv           []string          `json:"argv"`
	Cmd            string            `json:"cmd"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	Stdin          string            `json:"stdin"`
	StdinEncoding  string            `json:"stdin_encoding"`
	TimeoutMS      int               `json:"timeout_ms"`
	MaxOutputBytes int               `json:"max_output_bytes"`
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims) {
	rel, ok := s.acquireStream(w)
	if !ok {
		return
	}
	defer rel()

	var req execReq
	if err := json.NewDecoder(io.LimitReader(r.Body, maxExecBodyBytes)).Decode(&req); err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid", "invalid JSON body")
		return
	}
	stdin, err := decodeStdin(req.Stdin, req.StdinEncoding)
	if err != nil {
		writeErrJSON(w, http.StatusUnprocessableEntity, "invalid", err.Error())
		return
	}
	timeoutMS := req.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = core.DefaultSandboxExecTimeoutMS
	}
	maxOut := req.MaxOutputBytes
	if maxOut <= 0 || maxOut > core.MaxSandboxSyncOutputBytes {
		maxOut = core.MaxSandboxSyncOutputBytes
	}

	var stdout, stderr bytes.Buffer
	var exitCode int32 = -1
	var timedOut, truncated bool
	var errCode, errMsg string
	started := s.now()

	pbReq := &agentpb.SandboxExecStart{
		SandboxId:      claims.Sandbox,
		OrgId:          claims.Org,
		Argv:           req.Argv,
		Cmd:            req.Cmd,
		Cwd:            req.Cwd,
		Env:            req.Env,
		Stdin:          stdin,
		TimeoutMs:      int32(timeoutMS),
		MaxOutputBytes: int32(maxOut),
	}
	execErr := s.backend.Exec(r.Context(), pbReq, func(o *agentpb.SandboxExecOutput) bool {
		if o.GetEof() {
			exitCode = o.GetExitCode()
			timedOut = o.GetTimedOut()
			truncated = o.GetTruncated()
			errCode = o.GetErrorCode()
			errMsg = o.GetErrorMessage()
			return true
		}
		if len(o.GetData()) > 0 {
			if o.GetStream() == "stderr" {
				stderr.Write(o.GetData())
			} else {
				stdout.Write(o.GetData())
			}
		}
		return true
	})
	if execErr != nil {
		writeErrJSON(w, http.StatusBadGateway, "exec_failed", safeBackendError(execErr))
		return
	}
	s.recordDelta(claims.Sandbox, 1, int64(len(stdin)), int64(stdout.Len()+stderr.Len()))
	writeJSON(w, http.StatusOK, map[string]any{
		"exit_code":     exitCode,
		"stdout":        stdout.String(),
		"stderr":        stderr.String(),
		"duration_ms":   s.now().Sub(started).Milliseconds(),
		"timed_out":     timedOut,
		"truncated":     truncated,
		"error_code":    errCode,
		"error_message": errMsg,
	})
}

func (s *Server) handleExecWS(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims) {
	rel, ok := s.acquireStream(w)
	if !ok {
		return
	}
	defer rel()

	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       []string{"berth-sandbox.v1"},
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(maxExecBodyBytes)

	ctx, releaseStream := s.registerStream(r.Context(), claims)
	defer releaseStream()
	var writeMu sync.Mutex
	writeFrame := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, wcancel := context.WithTimeout(ctx, 15*time.Second)
		defer wcancel()
		return c.Write(wctx, websocket.MessageText, b)
	}
	_ = writeFrame(map[string]any{"type": "ready"})

	var activeMu sync.Mutex
	var activeCancel context.CancelFunc
	var wg sync.WaitGroup
	defer func() {
		releaseStream()
		activeMu.Lock()
		if activeCancel != nil {
			activeCancel()
		}
		activeMu.Unlock()
		wg.Wait()
	}()

	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		var frame struct {
			Type string `json:"type"`
			execReq
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			_ = writeFrame(map[string]any{"type": "error", "code": "invalid", "message": "invalid JSON frame"})
			continue
		}
		switch frame.Type {
		case "cancel":
			activeMu.Lock()
			if activeCancel != nil {
				activeCancel()
			}
			activeMu.Unlock()
		case "exec":
			if !s.tokenStillValid(claims) {
				_ = writeFrame(map[string]any{"type": "error", "code": "revoked", "message": "sandbox token expired or revoked"})
				_ = c.Close(websocket.StatusPolicyViolation, "revoked")
				return
			}
			stdin, err := decodeStdin(frame.Stdin, frame.StdinEncoding)
			if err != nil {
				_ = writeFrame(map[string]any{"type": "error", "code": "invalid", "message": err.Error()})
				continue
			}
			activeMu.Lock()
			if activeCancel != nil {
				activeMu.Unlock()
				_ = writeFrame(map[string]any{"type": "error", "code": "conflict", "message": "command already running"})
				continue
			}
			ectx, ecancel := context.WithCancel(ctx)
			activeCancel = ecancel
			activeMu.Unlock()

			wg.Add(1)
			go func(req execReq, stdinBytes []byte) {
				defer wg.Done()
				defer func() {
					ecancel()
					activeMu.Lock()
					activeCancel = nil
					activeMu.Unlock()
				}()
				started := s.now()
				var txBytes int64
				timeoutMS := req.TimeoutMS
				if timeoutMS <= 0 {
					timeoutMS = core.DefaultSandboxExecTimeoutMS
				}
				maxOut := req.MaxOutputBytes
				if maxOut <= 0 || maxOut > core.MaxSandboxStreamOutputBytes {
					maxOut = core.MaxSandboxStreamOutputBytes
				}
				pbReq := &agentpb.SandboxExecStart{
					SandboxId:      claims.Sandbox,
					OrgId:          claims.Org,
					Argv:           req.Argv,
					Cmd:            req.Cmd,
					Cwd:            req.Cwd,
					Env:            req.Env,
					Stdin:          stdinBytes,
					TimeoutMs:      int32(timeoutMS),
					MaxOutputBytes: int32(maxOut),
				}
				var exitFrame map[string]any
				execErr := s.backend.Exec(ectx, pbReq, func(o *agentpb.SandboxExecOutput) bool {
					if o.GetEof() {
						exitFrame = map[string]any{
							"type":        "exit",
							"exit_code":   o.GetExitCode(),
							"timed_out":   o.GetTimedOut(),
							"truncated":   o.GetTruncated(),
							"duration_ms": s.now().Sub(started).Milliseconds(),
						}
						if o.GetErrorCode() != "" {
							exitFrame["error_code"] = o.GetErrorCode()
							exitFrame["error_message"] = o.GetErrorMessage()
						}
						return true
					}
					if len(o.GetData()) > 0 {
						txBytes += int64(len(o.GetData()))
						kind := "stdout"
						if o.GetStream() == "stderr" {
							kind = "stderr"
						}
						if err := writeFrame(map[string]any{"type": kind, "data": string(o.GetData())}); err != nil {
							return false
						}
					}
					return true
				})
				s.recordDelta(claims.Sandbox, 1, int64(len(stdinBytes)), txBytes)
				if execErr != nil && exitFrame == nil {
					exitFrame = map[string]any{"type": "exit", "exit_code": -1, "error_code": "internal", "error_message": safeBackendError(execErr)}
				}
				if exitFrame != nil {
					_ = writeFrame(exitFrame)
				}
			}(frame.execReq, stdin)
		default:
			_ = writeFrame(map[string]any{"type": "error", "code": "invalid", "message": "expected exec or cancel"})
		}
	}
}

func (s *Server) handleTerminalWS(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims) {
	rel, ok := s.acquireStream(w)
	if !ok {
		return
	}
	defer rel()

	cols := uint32(80)
	rows := uint32(24)
	if v, err := strconv.Atoi(r.URL.Query().Get("cols")); err == nil && v >= 10 && v <= 500 {
		cols = uint32(v)
	}
	if v, err := strconv.Atoi(r.URL.Query().Get("rows")); err == nil && v >= 4 && v <= 200 {
		rows = uint32(v)
	}

	sess, err := s.backend.OpenPTY(r.Context(), claims.Sandbox, claims.Org, nil, cols, rows)
	if err != nil {
		if errors.Is(err, ErrUnsupported) {
			writeErrJSON(w, http.StatusNotImplemented, "unsupported", "direct PTY is not available on this worker")
			return
		}
		writeErrJSON(w, http.StatusBadGateway, "pty_failed", safeBackendError(err))
		return
	}
	defer sess.Close()

	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       []string{"berth-terminal.v1"},
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(64 << 10)

	streamCtx, releaseStream := s.registerStream(r.Context(), claims)
	defer releaseStream()
	ctx, cancel := context.WithTimeout(streamCtx, 2*time.Hour)
	defer cancel()

	// Unblock sess.Events() promptly whenever the client disconnects, token expires, or SyncAuth revokes (B3/B7).
	stopClose := context.AfterFunc(ctx, func() {
		sess.Close()
	})
	defer stopClose()

	idleReset := make(chan struct{}, 1)
	touchIdle := func() {
		select {
		case idleReset <- struct{}{}:
		default:
		}
	}

	writeFrame := func(typ websocket.MessageType, payload []byte) error {
		wctx, wcancel := context.WithTimeout(ctx, 15*time.Second)
		defer wcancel()
		return c.Write(wctx, typ, payload)
	}

	go func() {
		defer cancel()
		for {
			typ, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			touchIdle()
			if typ == websocket.MessageBinary {
				s.recordDelta(claims.Sandbox, 0, int64(len(data)), 0)
				if err := sess.Write(data); err != nil {
					return
				}
				continue
			}
			var ctrl struct {
				Type string `json:"type"`
				Cols uint32 `json:"cols"`
				Rows uint32 `json:"rows"`
			}
			if json.Unmarshal(data, &ctrl) == nil && ctrl.Type == "resize" && ctrl.Cols > 0 && ctrl.Rows > 0 {
				_ = sess.Resize(min(ctrl.Cols, 500), min(ctrl.Rows, 200))
			}
		}
	}()

	idleTimer := time.NewTimer(10 * time.Minute)
	defer idleTimer.Stop()
	exitCode := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-idleReset:
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(10 * time.Minute)
		case <-idleTimer.C:
			b, _ := json.Marshal(map[string]any{"type": "error", "code": "idle_timeout", "message": "terminal idle timeout"})
			_ = writeFrame(websocket.MessageText, b)
			_ = c.Close(websocket.StatusNormalClosure, "idle_timeout")
			return
		case ev, ok := <-sess.Events():
			if !ok {
				goto exited
			}
			touchIdle()
			if ev.Started {
				b, _ := json.Marshal(map[string]any{"type": "ready", "shell": ev.Shell})
				if err := writeFrame(websocket.MessageText, b); err != nil {
					return
				}
				continue
			}
			if len(ev.Data) > 0 {
				s.recordDelta(claims.Sandbox, 0, 0, int64(len(ev.Data)))
				if err := writeFrame(websocket.MessageBinary, ev.Data); err != nil {
					return
				}
			}
			if ev.ErrMsg != "" {
				b, _ := json.Marshal(map[string]any{"type": "error", "message": ev.ErrMsg})
				_ = writeFrame(websocket.MessageText, b)
				return
			}
			if ev.Exited {
				exitCode = ev.ExitCode
				goto exited
			}
		}
	}
exited:
	b, _ := json.Marshal(map[string]any{"type": "exit", "code": exitCode})
	_ = writeFrame(websocket.MessageText, b)
	_ = c.Close(websocket.StatusNormalClosure, "")
}

// ---- Stats ----

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims) {
	res, err := s.backend.Usage(r.Context(), &agentpb.SandboxUsage{
		SandboxId: claims.Sandbox,
		OrgId:     claims.Org,
	})
	if err != nil {
		writeErrJSON(w, http.StatusBadGateway, "stats_failed", safeBackendError(err))
		return
	}
	mounts := make([]core.SandboxMountUsage, 0, len(res.GetMounts()))
	for _, m := range res.GetMounts() {
		mounts = append(mounts, core.SandboxMountUsage{
			Path:       m.GetPath(),
			Label:      m.GetLabel(),
			FSType:     m.GetFstype(),
			ReadOnly:   m.GetReadOnly(),
			UsedBytes:  m.GetUsedBytes(),
			LimitBytes: m.GetLimitBytes(),
		})
	}
	writeJSON(w, http.StatusOK, core.SandboxStats{
		CPUMilli:   int(res.GetCpuMilli()),
		MemoryMB:   int(res.GetMemoryMb()),
		NetRxBytes: res.GetNetRxBytes(),
		NetTxBytes: res.GetNetTxBytes(),
		SampledAt:  s.now().UTC(),
		Mounts:     mounts,
	})
}

// ---- JSON & Binary Streaming Files ----

func (s *Server) handleFilesGet(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims) {
	q := r.URL.Query()
	listFlag := strings.ToLower(strings.TrimSpace(q.Get("list")))
	if listFlag == "1" || listFlag == "true" {
		p := q.Get("path")
		if p == "" {
			p = "/home/user"
		}
		depth := 1
		if v, err := strconv.Atoi(q.Get("depth")); err == nil && v >= 1 && v <= 4 {
			depth = v
		}
		res, err := s.backend.FileOp(r.Context(), &agentpb.SandboxFileOp{
			SandboxId: claims.Sandbox,
			OrgId:     claims.Org,
			Op:        "list",
			Path:      p,
			Depth:     int32(depth),
		})
		if err != nil {
			writeErrJSON(w, http.StatusBadRequest, "invalid", safeBackendError(err))
			return
		}
		entries := make([]core.SandboxFileEntry, 0, len(res.GetEntries()))
		for _, e := range res.GetEntries() {
			var mt time.Time
			if e.GetModTimeUnix() > 0 {
				mt = time.Unix(e.GetModTimeUnix(), 0).UTC()
			}
			entries = append(entries, core.SandboxFileEntry{
				Name:    e.GetName(),
				Path:    e.GetPath(),
				IsDir:   e.GetIsDir(),
				Size:    e.GetSize(),
				Mode:    e.GetMode(),
				ModTime: mt,
			})
		}
		s.recordDelta(claims.Sandbox, 0, 0, 0)
		writeJSON(w, http.StatusOK, map[string]any{"path": p, "entries": entries, "truncated": res.GetTruncated()})
		return
	}
	p := q.Get("path")
	if p == "" {
		writeErrJSON(w, http.StatusUnprocessableEntity, "invalid", "path is required")
		return
	}
	res, err := s.backend.FileOp(r.Context(), &agentpb.SandboxFileOp{
		SandboxId: claims.Sandbox,
		OrgId:     claims.Org,
		Op:        "read",
		Path:      p,
	})
	if err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	enc := strings.ToLower(strings.TrimSpace(q.Get("encoding")))
	content := string(res.GetData())
	if enc == "base64" {
		content = base64.StdEncoding.EncodeToString(res.GetData())
	} else {
		enc = "utf8"
	}
	s.recordDelta(claims.Sandbox, 0, 0, int64(len(res.GetData())))
	writeJSON(w, http.StatusOK, map[string]any{
		"path":      p,
		"content":   content,
		"encoding":  enc,
		"size":      res.GetSize(),
		"truncated": res.GetTruncated(),
	})
}

func (s *Server) handleFilesPut(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims) {
	var body struct {
		Path     string `json:"path"`
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		Mode     int    `json:"mode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxJSONFileBytes)).Decode(&body); err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid", "invalid JSON body")
		return
	}
	data, err := decodeStdin(body.Content, body.Encoding)
	if err != nil {
		writeErrJSON(w, http.StatusUnprocessableEntity, "invalid", err.Error())
		return
	}
	res, err := s.backend.FileOp(r.Context(), &agentpb.SandboxFileOp{
		SandboxId: claims.Sandbox,
		OrgId:     claims.Org,
		Op:        "write",
		Path:      body.Path,
		Data:      data,
		Mode:      int32(body.Mode),
	})
	if err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	s.recordDelta(claims.Sandbox, 0, int64(len(data)), 0)
	writeJSON(w, http.StatusOK, map[string]any{"path": body.Path, "size": res.GetSize()})
}

func (s *Server) handleFilesDelete(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims) {
	p := r.URL.Query().Get("path")
	if p == "" {
		writeErrJSON(w, http.StatusUnprocessableEntity, "invalid", "path is required")
		return
	}
	if _, err := s.backend.FileOp(r.Context(), &agentpb.SandboxFileOp{
		SandboxId: claims.Sandbox,
		OrgId:     claims.Org,
		Op:        "delete",
		Path:      p,
	}); err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	s.recordDelta(claims.Sandbox, 0, 0, 0)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleFilesStreamGet(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims) {
	rel, ok := s.acquireTransfer(w, claims.Org)
	if !ok {
		return
	}
	defer rel()

	q := r.URL.Query()
	p := strings.TrimSpace(q.Get("path"))
	if p == "" {
		writeErrJSON(w, http.StatusUnprocessableEntity, "invalid", "path is required")
		return
	}
	archive := strings.EqualFold(strings.TrimSpace(q.Get("archive")), "tar.gz") || strings.EqualFold(strings.TrimSpace(q.Get("format")), "tar.gz")
	if archive {
		w.Header().Set("Content-Type", "application/gzip")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	streamCtx, releaseStream := s.registerStream(r.Context(), claims)
	defer releaseStream()
	n, err := s.backend.StreamReadFile(streamCtx, claims.Sandbox, claims.Org, p, archive, maxStreamBytes, newPatientWriter(w))
	if err != nil {
		if n == 0 {
			writeErrJSON(w, http.StatusBadRequest, "invalid", safeBackendError(err))
		}
		return
	}
	s.recordDelta(claims.Sandbox, 0, 0, n)
}

func (s *Server) handleFilesStreamPut(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims) {
	rel, ok := s.acquireTransfer(w, claims.Org)
	if !ok {
		return
	}
	defer rel()

	q := r.URL.Query()
	p := strings.TrimSpace(q.Get("path"))
	if p == "" {
		writeErrJSON(w, http.StatusUnprocessableEntity, "invalid", "path is required")
		return
	}
	archive := strings.EqualFold(strings.TrimSpace(q.Get("archive")), "tar.gz") || strings.EqualFold(strings.TrimSpace(q.Get("format")), "tar.gz")
	mode := 0
	if ms := strings.TrimSpace(q.Get("mode")); ms != "" {
		if v, err := strconv.ParseInt(ms, 8, 32); err == nil && v >= 0 && v <= 0o777 {
			mode = int(v)
		}
	}
	streamCtx, releaseStream := s.registerStream(r.Context(), claims)
	defer releaseStream()
	src := newPatientReader(w, r.Body)
	n, err := s.backend.StreamWriteFile(streamCtx, claims.Sandbox, claims.Org, p, mode, archive, maxStreamBytes, src)
	if err != nil && src.gaveUp.Load() {
		writeErrJSON(w, http.StatusRequestTimeout, "timeout", "the upload stopped or was too slow")
		return
	}
	if err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid", safeBackendError(err))
		return
	}
	s.recordDelta(claims.Sandbox, 0, n, 0)
	writeJSON(w, http.StatusOK, map[string]any{"path": p, "size": n, "archive": archive})
}

// ---- P2e Hooks: File Watch, Background Processes, Code Interpreter ----

func (s *Server) handleFilesWatch(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims) {
	rel, ok := s.acquireStream(w)
	if !ok {
		return
	}
	defer rel()

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErrJSON(w, http.StatusInternalServerError, "internal", "streaming unsupported")
		return
	}
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	if p == "" {
		p = "/home/user"
	}
	debounce := 100 * time.Millisecond
	if ms, err := strconv.Atoi(r.URL.Query().Get("debounce_ms")); err == nil && ms >= 20 && ms <= 5000 {
		debounce = time.Duration(ms) * time.Millisecond
	}

	streamCtx, releaseStream := s.registerStream(r.Context(), claims)
	defer releaseStream()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	err := s.backend.WatchFiles(streamCtx, claims.Sandbox, claims.Org, p, debounce, func(ev WatchEvent) bool {
		if streamCtx.Err() != nil {
			return false
		}
		b, err := json.Marshal(ev)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: change\ndata: %s\n\n", b); err != nil {
			return false
		}
		flusher.Flush()
		s.recordDelta(claims.Sandbox, 0, 0, int64(len(b)))
		return true
	})
	if err != nil && streamCtx.Err() == nil {
		b, _ := json.Marshal(map[string]string{"error": safeBackendError(err)})
		_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", b)
		flusher.Flush()
	}
}

func (s *Server) handleProcesses(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims, sub string) {
	rel, ok := s.acquireStream(w)
	if !ok {
		return
	}
	defer rel()

	op := &agentpb.SandboxProcessOp{
		SandboxId: claims.Sandbox,
		OrgId:     claims.Org,
	}
	rest := strings.TrimPrefix(sub, "processes")
	rest = strings.TrimPrefix(rest, "/")
	switch {
	case rest == "" && r.Method == http.MethodGet:
		op.Op = "list"
	case rest == "" && r.Method == http.MethodPost:
		var body struct {
			Argv []string          `json:"argv"`
			Cmd  string            `json:"cmd"`
			Cwd  string            `json:"cwd"`
			Env  map[string]string `json:"env"`
			Tag  string            `json:"tag"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxExecBodyBytes)).Decode(&body); err != nil {
			writeErrJSON(w, http.StatusBadRequest, "invalid", "invalid JSON body")
			return
		}
		op.Op = "start"
		op.Argv, op.Cmd, op.Cwd, op.Env, op.Tag = body.Argv, body.Cmd, body.Cwd, body.Env, body.Tag
	default:
		procID, action, _ := strings.Cut(rest, "/")
		op.ProcessId = procID
		switch {
		case action == "" && r.Method == http.MethodGet:
			op.Op = "get"
		case action == "" && r.Method == http.MethodDelete:
			op.Op = "kill"
		case action == "logs" && r.Method == http.MethodGet:
			op.Op = "logs"
			if v, err := strconv.Atoi(r.URL.Query().Get("tail_bytes")); err == nil && v > 0 {
				op.TailBytes = int32(v)
			} else if v, err := strconv.Atoi(r.URL.Query().Get("tail")); err == nil && v > 0 {
				op.TailBytes = int32(v)
			}
		case action == "input" && r.Method == http.MethodPost:
			var body struct {
				Data     string `json:"data"`
				Encoding string `json:"encoding"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
				writeErrJSON(w, http.StatusBadRequest, "invalid", "invalid JSON body")
				return
			}
			b, err := decodeStdin(body.Data, body.Encoding)
			if err != nil {
				writeErrJSON(w, http.StatusUnprocessableEntity, "invalid", err.Error())
				return
			}
			op.Op = "input"
			op.StdinData = b
		case action == "signal" && r.Method == http.MethodPost:
			var body struct {
				Signal string `json:"signal"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
				writeErrJSON(w, http.StatusBadRequest, "invalid", "invalid JSON body")
				return
			}
			op.Op = "signal"
			op.Signal = body.Signal
		default:
			writeErrJSON(w, http.StatusNotFound, "not_found", "route not found")
			return
		}
	}
	res, err := s.backend.ProcessOp(r.Context(), op)
	if err != nil {
		if errors.Is(err, ErrUnsupported) {
			writeErrJSON(w, http.StatusNotImplemented, "unsupported", err.Error())
			return
		}
		writeErrJSON(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	s.recordDelta(claims.Sandbox, 0, int64(len(op.StdinData)), int64(len(res.GetLogs())))
	if op.Op == "logs" {
		writeJSON(w, http.StatusOK, map[string]any{"logs": string(res.GetLogs())})
		return
	}
	if op.Op == "list" {
		writeJSON(w, http.StatusOK, map[string]any{"items": protoProcsToCore(res.GetProcesses())})
		return
	}
	if op.Op == "kill" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if op.Op == "input" || op.Op == "signal" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	code := http.StatusOK
	if op.Op == "start" {
		code = http.StatusCreated
	}
	writeJSON(w, code, protoProcToCore(res.GetProcess()))
}

func (s *Server) handleCode(w http.ResponseWriter, r *http.Request, claims *sandboxtoken.Claims, sub string) {
	rel, ok := s.acquireStream(w)
	if !ok {
		return
	}
	defer rel()

	op := &agentpb.SandboxCodeOp{
		SandboxId: claims.Sandbox,
		OrgId:     claims.Org,
	}
	switch {
	case sub == "code/contexts" && r.Method == http.MethodGet:
		op.Op = "list_contexts"
	case sub == "code/contexts" && r.Method == http.MethodPost:
		var body struct {
			Language string            `json:"language"`
			Cwd      string            `json:"cwd"`
			Env      map[string]string `json:"env"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeErrJSON(w, http.StatusBadRequest, "invalid", "invalid JSON body")
			return
		}
		op.Op = "create_context"
		op.Language, op.Cwd, op.Env = body.Language, body.Cwd, body.Env
	case strings.HasPrefix(sub, "code/contexts/") && strings.HasSuffix(sub, "/restart") && r.Method == http.MethodPost:
		op.Op = "restart_context"
		op.ContextId = strings.TrimSuffix(strings.TrimPrefix(sub, "code/contexts/"), "/restart")
	case strings.HasPrefix(sub, "code/contexts/") && r.Method == http.MethodDelete:
		op.Op = "delete_context"
		op.ContextId = strings.TrimPrefix(sub, "code/contexts/")
	case sub == "code/run" && r.Method == http.MethodPost:
		var body struct {
			ContextID string            `json:"context_id"`
			Language  string            `json:"language"`
			Code      string            `json:"code"`
			Env       map[string]string `json:"env"`
			TimeoutMS int               `json:"timeout_ms"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxExecBodyBytes)).Decode(&body); err != nil {
			writeErrJSON(w, http.StatusBadRequest, "invalid", "invalid JSON body")
			return
		}
		op.Op = "run_code"
		op.ContextId, op.Language, op.Code, op.Env, op.TimeoutMs = body.ContextID, body.Language, body.Code, body.Env, int32(body.TimeoutMS)
	default:
		writeErrJSON(w, http.StatusNotFound, "not_found", "route not found")
		return
	}
	res, err := s.backend.CodeOp(r.Context(), op)
	if err != nil {
		if errors.Is(err, ErrUnsupported) {
			writeErrJSON(w, http.StatusNotImplemented, "unsupported", err.Error())
			return
		}
		writeErrJSON(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	if op.Op == "run_code" {
		s.recordDelta(claims.Sandbox, 1, int64(len(op.Code)), int64(len(res.GetStdout())+len(res.GetStderr())))
		writeJSON(w, http.StatusOK, protoCodeRunToCore(res))
		return
	}
	if op.Op == "restart_context" {
		writeJSON(w, http.StatusOK, protoCodeCtxToCore(res.GetContext()))
		return
	}
	if op.Op == "list_contexts" {
		ctxs := make([]core.SandboxCodeContext, 0, len(res.GetContexts()))
		for _, c := range res.GetContexts() {
			ctxs = append(ctxs, protoCodeCtxToCore(c))
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": ctxs})
		return
	}
	if op.Op == "delete_context" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusCreated, protoCodeCtxToCore(res.GetContext()))
}

func decodeStdin(s, enc string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "", "utf8", "utf-8":
		return []byte(s), nil
	case "base64":
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil, errors.New("invalid base64 payload")
		}
		return b, nil
	default:
		return nil, errors.New("encoding must be utf8 or base64")
	}
}

func protoProcToCore(p *agentpb.SandboxProcessInfo) *core.SandboxProcess {
	if p == nil {
		return nil
	}
	out := &core.SandboxProcess{
		ID:         p.GetId(),
		Tag:        p.GetTag(),
		CmdSummary: p.GetCmdSummary(),
		Status:     p.GetStatus(),
		ExitCode:   int(p.GetExitCode()),
	}
	if p.GetStartedUnix() > 0 {
		out.StartedAt = time.Unix(p.GetStartedUnix(), 0).UTC()
	}
	if p.GetExitedUnix() > 0 {
		out.ExitedAt = time.Unix(p.GetExitedUnix(), 0).UTC()
	}
	return out
}

func protoProcsToCore(list []*agentpb.SandboxProcessInfo) []core.SandboxProcess {
	out := make([]core.SandboxProcess, 0, len(list))
	for _, p := range list {
		if cp := protoProcToCore(p); cp != nil {
			out = append(out, *cp)
		}
	}
	return out
}

func protoCodeCtxToCore(c *agentpb.SandboxCodeContext) core.SandboxCodeContext {
	if c == nil {
		return core.SandboxCodeContext{}
	}
	var created time.Time
	if c.GetCreatedUnix() > 0 {
		created = time.Unix(c.GetCreatedUnix(), 0).UTC()
	}
	return core.SandboxCodeContext{
		ID:        c.GetId(),
		Language:  c.GetLanguage(),
		Cwd:       c.GetCwd(),
		Status:    c.GetStatus(),
		CreatedAt: created,
	}
}

func protoCodeRunToCore(r *agentpb.SandboxCodeResult) core.SandboxCodeRunResult {
	out := core.SandboxCodeRunResult{
		Stdout:         r.GetStdout(),
		Stderr:         r.GetStderr(),
		ExecutionCount: int(r.GetExecutionCount()),
		DurationMS:     r.GetDurationMs(),
	}
	if r.GetContext() != nil {
		out.ContextID = r.GetContext().GetId()
	}
	for _, it := range r.GetResults() {
		out.Results = append(out.Results, core.SandboxCodeOutputItem{
			Text:       it.GetText(),
			HTML:       it.GetHtml(),
			Markdown:   it.GetMarkdown(),
			SVG:        it.GetSvg(),
			PNGBase64:  it.GetPngBase64(),
			JPEGBase64: it.GetJpegBase64(),
			JSON:       it.GetJson(),
		})
	}
	if e := r.GetError(); e != nil {
		out.Error = &core.SandboxCodeError{
			Name:      e.GetName(),
			Value:     e.GetValue(),
			Traceback: e.GetTraceback(),
		}
	}
	return out
}
