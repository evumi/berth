package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/build"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/buildwire"
)

const headerBuilderClosing = "X-Berth-Builder-Closing"

// builderEngine abstracts *build.Builder so the HTTP/IPC layer and idle-exit lifecycle can be
// tested deterministically without requiring Docker.
type builderEngine interface {
	Build(ctx context.Context, req *agentpb.Build, log func(chunk []byte)) (*agentpb.BuildResult, error)
	PruneCache(ctx context.Context, keepBytes int64) (int64, error)
	CacheUsage(ctx context.Context) ([]build.CacheUsage, error)
	RunningDaemons(ctx context.Context) (int, error)
	SetStaticUploader(fn func(ctx context.Context, target *agentpb.StaticBundleTarget, bundlePath, sha256 string) error)
	Close() error
}

type server struct {
	ln           net.Listener
	callbackSock string
	cbClient     *http.Client
	version      string
	log          *slog.Logger

	// newBuilder constructs the underlying builderEngine from InitRequest (overridden in tests).
	newBuilder func(req buildwire.InitRequest) (builderEngine, error)

	mu         sync.Mutex
	builder    builderEngine
	idleGrace  time.Duration
	closing    bool
	lastActive time.Time
	activeRPCs int64
	shutdownCh chan struct{}
	wakeIdle   chan struct{}
	stopOnce   sync.Once
	httpSrv    *http.Server
	startedAt  atomic.Int64
}

func newServer(ln net.Listener, callbackSock, version string, log *slog.Logger) *server {
	if log == nil {
		log = slog.Default()
	}
	s := &server{
		ln:           ln,
		callbackSock: callbackSock,
		version:      version,
		log:          log,
		idleGrace:    buildwire.DefaultIdleGrace,
		lastActive:   time.Now(),
		shutdownCh:   make(chan struct{}),
		wakeIdle:     make(chan struct{}, 1),
	}
	if callbackSock != "" {
		s.cbClient = &http.Client{
			Timeout: 10 * time.Minute,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", callbackSock)
				},
			},
		}
	}
	s.newBuilder = s.defaultNewBuilder
	return s
}

func (s *server) defaultNewBuilder(req buildwire.InitRequest) (builderEngine, error) {
	ec := engine.Config{Socket: req.EngineSocket}
	if req.EngineKind != "" {
		k, err := engine.ParseKind(req.EngineKind)
		if err != nil {
			return nil, fmt.Errorf("engine kind: %w", err)
		}
		ec.Kind = k
	}
	bcfg := build.Config{
		Engine:                ec,
		Logger:                s.log,
		Mode:                  req.Mode,
		BuildkitImage:         req.BuildkitImage,
		BuildkitRootlessImage: req.BuildkitRootlessImage,
		RailpackFrontend:      req.RailpackFrontend,
		NamePrefix:            req.NamePrefix,
		Labels:                req.Labels,
		BuildkitMemoryBytes:   req.BuildkitMemoryBytes,
		BuildkitNanoCPUs:      req.BuildkitNanoCPUs,
		BuildkitPidsLimit:     req.BuildkitPidsLimit,
		BuildConcurrency:      req.BuildConcurrency,
		IdleTimeout:           time.Duration(req.IdleTimeoutNS),
		StartTimeout:          time.Duration(req.StartTimeoutNS),
		CloneTimeout:          time.Duration(req.CloneTimeoutNS),
		CloneStallTimeout:     time.Duration(req.CloneStallTimeoutNS),
		MaxRepoBytes:          req.MaxRepoBytes,
		AllowPrivateGit:       req.AllowPrivateGit,
		AllowLocalGit:         req.AllowLocalGit,
		StaticDial:            netguard.Policy{AllowPrivate: req.AllowPrivateStaticDials},
		StateDir:              req.StateDir,
		TempDir:               req.TempDir,
		NewRedactor: func(values []string) build.Redactor {
			return redact.New(values)
		},
	}
	if req.HasNetworkHook && s.cbClient != nil {
		bcfg.NetworkHook = s.callNetworkHook
	}
	if req.HasDialDeny && s.cbClient != nil {
		bcfg.DialDeny = s.callDialDeny
		bcfg.StaticDial.Deny = s.callDialDeny
	}
	b, err := build.New(bcfg)
	if err != nil {
		return nil, err
	}
	if req.HasStaticUploader && s.cbClient != nil {
		b.SetStaticUploader(s.callUploadStatic)
	}
	return b, nil
}

func (s *server) run(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/init", s.handleInit)
	mux.HandleFunc("POST /v1/build", s.handleBuild)
	mux.HandleFunc("POST /v1/prune-cache", s.handlePruneCache)
	mux.HandleFunc("POST /v1/cache-usage", s.handleCacheUsage)
	mux.HandleFunc("POST /v1/shutdown", s.handleShutdown)

	s.httpSrv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	s.startedAt.Store(time.Now().UnixNano())

	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		s.idleLoop(ctx)
	}()

	errCh := make(chan error, 1)
	go func() {
		err := s.httpSrv.Serve(s.ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case <-ctx.Done():
		s.beginShutdown()
	case <-s.shutdownCh:
	case err := <-errCh:
		s.closeBuilder()
		s.stopOnce.Do(func() { close(s.shutdownCh) })
		<-watchDone
		return err
	}

	shCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	_ = s.httpSrv.Shutdown(shCtx)
	cancel()
	err := <-errCh
	s.closeBuilder()
	<-watchDone
	return err
}

func (s *server) beginShutdown() {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	s.stopOnce.Do(func() { close(s.shutdownCh) })
}

func (s *server) closeBuilder() {
	s.mu.Lock()
	b := s.builder
	s.builder = nil
	s.mu.Unlock()
	if b != nil {
		_ = b.Close()
	}
}

func (s *server) idleLoop(ctx context.Context) {
	for {
		s.mu.Lock()
		grace := s.idleGrace
		s.mu.Unlock()
		if grace <= 0 {
			grace = buildwire.DefaultIdleGrace
		}
		interval := min(max(grace/2, 20*time.Millisecond), 15*time.Second)
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-s.shutdownCh:
			t.Stop()
			return
		case <-s.wakeIdle:
			t.Stop()
			continue
		case <-t.C:
		}

		s.mu.Lock()
		if s.closing || s.activeRPCs > 0 || time.Since(s.lastActive) < grace {
			s.mu.Unlock()
			continue
		}
		b := s.builder
		s.mu.Unlock()

		// Only exit once every buildkitd container managed by this builder has been stopped by
		// its idle reaper (or none exists).
		if b != nil {
			chkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			running, err := b.RunningDaemons(chkCtx)
			cancel()
			if err != nil || running > 0 {
				continue
			}
		}

		// Re-check under the lock so a newly arrived request never races with shutdown.
		s.mu.Lock()
		if s.closing || s.activeRPCs > 0 || time.Since(s.lastActive) < s.idleGrace {
			s.mu.Unlock()
			continue
		}
		s.closing = true
		s.mu.Unlock()
		s.log.Info("builder idle with no running buildkitd; exiting")
		s.stopOnce.Do(func() { close(s.shutdownCh) })
		return
	}
}

// enterRPC guards every mutating/query RPC against racing with idle shutdown.
func (s *server) enterRPC(w http.ResponseWriter) (builderEngine, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		w.Header().Set(headerBuilderClosing, "1")
		writeJSON(w, http.StatusServiceUnavailable, buildwire.ErrorResponse{Error: "builder shutting down"})
		return nil, false
	}
	if s.builder == nil {
		writeJSON(w, http.StatusPreconditionFailed, buildwire.ErrorResponse{Error: "builder not initialized"})
		return nil, false
	}
	s.activeRPCs++
	s.lastActive = time.Now()
	return s.builder, true
}

func (s *server) leaveRPC() {
	s.mu.Lock()
	s.activeRPCs--
	s.lastActive = time.Now()
	s.mu.Unlock()
}

func (s *server) handleInit(w http.ResponseWriter, r *http.Request) {
	var req buildwire.InitRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, buildwire.ErrorResponse{Error: "invalid init payload: " + err.Error()})
		return
	}
	if req.Protocol != buildwire.Protocol {
		writeJSON(w, http.StatusBadRequest, buildwire.ErrorResponse{Error: fmt.Sprintf("unsupported protocol %d (want %d)", req.Protocol, buildwire.Protocol)})
		return
	}

	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		w.Header().Set(headerBuilderClosing, "1")
		writeJSON(w, http.StatusServiceUnavailable, buildwire.ErrorResponse{Error: "builder shutting down"})
		return
	}
	if s.builder != nil {
		s.lastActive = time.Now()
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, buildwire.InitResponse{Protocol: buildwire.Protocol, Version: s.version})
		return
	}
	// Count initialization as an active RPC so idleLoop cannot shut down the server while
	// newBuilder(req) is constructing the Docker/BuildKit client.
	s.activeRPCs++
	if req.IdleGraceNS > 0 {
		s.idleGrace = time.Duration(req.IdleGraceNS)
		select {
		case s.wakeIdle <- struct{}{}:
		default:
		}
	}
	s.mu.Unlock()

	b, err := s.newBuilder(req)
	if err != nil {
		s.leaveRPC()
		writeJSON(w, http.StatusInternalServerError, buildwire.ErrorResponse{Error: err.Error()})
		return
	}

	s.mu.Lock()
	if s.closing {
		s.activeRPCs--
		s.lastActive = time.Now()
		s.mu.Unlock()
		_ = b.Close()
		w.Header().Set(headerBuilderClosing, "1")
		writeJSON(w, http.StatusServiceUnavailable, buildwire.ErrorResponse{Error: "builder shutting down"})
		return
	}
	if s.builder != nil {
		s.activeRPCs--
		s.lastActive = time.Now()
		s.mu.Unlock()
		_ = b.Close()
		writeJSON(w, http.StatusOK, buildwire.InitResponse{Protocol: buildwire.Protocol, Version: s.version})
		return
	}
	s.builder = b
	s.activeRPCs--
	s.lastActive = time.Now()
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, buildwire.InitResponse{Protocol: buildwire.Protocol, Version: s.version})
}

func (s *server) handleBuild(w http.ResponseWriter, r *http.Request) {
	b, ok := s.enterRPC(w)
	if !ok {
		return
	}
	defer s.leaveRPC()

	var req buildwire.BuildRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, buildwire.MaxRequestBytes)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, buildwire.ErrorResponse{Error: "invalid build payload: " + err.Error()})
		return
	}
	var pbReq agentpb.Build
	if err := proto.Unmarshal(req.BuildPB, &pbReq); err != nil {
		writeJSON(w, http.StatusBadRequest, buildwire.ErrorResponse{Error: "invalid build protobuf: " + err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	var writeMu sync.Mutex
	emit := func(ev buildwire.BuildEvent) {
		writeMu.Lock()
		defer writeMu.Unlock()
		line, err := json.Marshal(ev)
		if err != nil {
			return
		}
		_, _ = w.Write(append(line, '\n'))
		if flusher != nil {
			flusher.Flush()
		}
	}

	res, err := b.Build(r.Context(), &pbReq, func(chunk []byte) {
		if len(chunk) == 0 {
			return
		}
		cp := append([]byte(nil), chunk...)
		emit(buildwire.BuildEvent{Type: "log", Chunk: cp})
	})
	if err != nil {
		emit(buildwire.BuildEvent{Type: "error", Error: err.Error()})
		return
	}
	raw, err := proto.Marshal(res)
	if err != nil {
		emit(buildwire.BuildEvent{Type: "error", Error: "marshal build result: " + err.Error()})
		return
	}
	emit(buildwire.BuildEvent{Type: "result", ResultPB: raw})
}

func (s *server) handlePruneCache(w http.ResponseWriter, r *http.Request) {
	b, ok := s.enterRPC(w)
	if !ok {
		return
	}
	defer s.leaveRPC()

	var req buildwire.PruneCacheRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, buildwire.ErrorResponse{Error: "invalid prune payload: " + err.Error()})
		return
	}
	freed, err := b.PruneCache(r.Context(), req.KeepBytes)
	resp := buildwire.PruneCacheResponse{FreedBytes: freed}
	if err != nil {
		resp.Error = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) handleCacheUsage(w http.ResponseWriter, r *http.Request) {
	b, ok := s.enterRPC(w)
	if !ok {
		return
	}
	defer s.leaveRPC()

	usage, err := b.CacheUsage(r.Context())
	resp := buildwire.CacheUsageResponse{Usage: usage}
	if err != nil {
		resp.Error = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	s.stopOnce.Do(func() { close(s.shutdownCh) })
}

// ---- callbacks to berth-agent ----

func (s *server) callNetworkHook(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://agent/v1/network-hook", nil)
	if err != nil {
		return err
	}
	resp, err := s.cbClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	var er buildwire.ErrorResponse
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&er)
	if er.Error != "" {
		return errors.New(er.Error)
	}
	return fmt.Errorf("network hook: HTTP %d", resp.StatusCode)
}

func (s *server) callDialDeny() ([]netguard.Rule, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://agent/v1/dial-deny", nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.cbClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out buildwire.DialDenyResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		if out.Error != "" {
			return nil, errors.New(out.Error)
		}
		return nil, fmt.Errorf("dial deny: HTTP %d", resp.StatusCode)
	}
	if out.Error != "" {
		return nil, errors.New(out.Error)
	}
	rules := make([]netguard.Rule, 0, len(out.Rules))
	for _, r := range out.Rules {
		pfx, err := netip.ParsePrefix(r.Prefix)
		if err != nil {
			return nil, fmt.Errorf("invalid dial deny prefix %q: %w", r.Prefix, err)
		}
		rules = append(rules, netguard.Rule{Prefix: pfx, MinPort: r.MinPort, MaxPort: r.MaxPort})
	}
	return rules, nil
}

func (s *server) callUploadStatic(ctx context.Context, target *agentpb.StaticBundleTarget, bundlePath, sha256 string) error {
	raw, err := proto.Marshal(target)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(buildwire.UploadStaticRequest{
		TargetPB:   raw,
		BundlePath: bundlePath,
		SHA256:     sha256,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://agent/v1/upload-static", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.cbClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	var er buildwire.ErrorResponse
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&er)
	if er.Error != "" {
		return errors.New(er.Error)
	}
	return fmt.Errorf("upload static bundle: HTTP %d", resp.StatusCode)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
