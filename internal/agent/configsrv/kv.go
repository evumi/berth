package configsrv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/queues"
)

// The project KV (ARCHITECTURE "Project capabilities and Valkey"): a TCP proxy on every
// environment gateway's KV port to the project's Valkey (BERTH_KV_URL), and /v1/kv/{key} on the
// config listener for apps that prefer HTTP. The bridge a connection arrives on names the
// environment, the environment names its project's Valkey (a container never reaches another
// project's), and Valkey's ACL (one user per environment, keys and channels under e:<env id>:)
// keeps the environments of one project apart: a preview only ever gets its own password.

const (
	maxKVConnsPerEnv = 512
	maxKVValue       = 1 << 20
	maxKVKey         = 512
	maxKVTTL         = 10 * 365 * 24 * 3600
)

type kvEntry struct {
	backend, user, password, prefix string
	// redis: a Valkey with several members; connections follow the master the environment's
	// tracker reports, backend (the recorded primary) standing in until a probe answers.
	redis *redisProbe
	// cellRegion is the cell this node uses (regional.go; "": one Valkey).
	cellRegion string
	// The read-only endpoint (kvread.go): the members a read connection may go to, nearest the
	// node first, else readBackend alone. Both empty: the read port serves nothing.
	readBackend string
	readMembers []redisMember
}

func newKVEntry(k *agentpb.EnvKV) *kvEntry {
	if k == nil {
		return nil
	}
	e := &kvEntry{backend: k.GetBackend(), user: k.GetUser(), password: k.GetPassword(), prefix: k.GetPrefix(),
		redis: newRedisProbe(k.GetMembers(), k.GetProbe()), cellRegion: k.GetCellRegion(), readBackend: k.GetReadBackend()}
	for _, m := range k.GetReadMembers() {
		ap, _ := netip.ParseAddrPort(m.GetAddr()) // validated
		e.readMembers = append(e.readMembers, redisMember{addr: ap, node: m.GetNodeId()})
	}
	return e
}

// ready reports whether the Valkey can be reached at all (it may not be running yet).
func (a *kvEntry) ready() bool { return a.backend != "" || a.redis != nil }

// readReady reports whether the read port has anything to forward to.
func (a *kvEntry) readReady() bool { return a.readBackend != "" || len(a.readMembers) > 0 }

// same reports whether open connections may stay. With members, a new recorded primary or new
// probe credentials change nothing for clients: the tracker already moved them.
func (a *kvEntry) same(b *kvEntry) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.user != b.user || a.password != b.password || a.prefix != b.prefix || (a.redis == nil) != (b.redis == nil) ||
		a.cellRegion != b.cellRegion || !a.sameRead(b) {
		return false // a node that moved to another cell, or lost a read member, drops its connections
	}
	if a.redis != nil {
		return a.redis.sameMembers(b.redis)
	}
	return a.backend == b.backend
}

func validateKV(e *agentpb.EnvConfig) error {
	k := e.GetKv()
	if k == nil {
		return nil
	}
	scopeID := k.GetResourceEnvironmentId()
	if scopeID == "" {
		scopeID = e.GetEnvId()
	}
	if !queues.ValidPrefix(scopeID, k.GetPrefix()) {
		return fmt.Errorf("config: environment %s: kv prefix must be e:<env id>:", e.GetEnvId())
	}
	if b := k.GetBackend(); b != "" {
		if ap, err := netip.ParseAddrPort(b); err != nil || !ap.Addr().IsValid() || ap.Port() == 0 || ap.Addr().IsUnspecified() {
			return fmt.Errorf("config: environment %s: kv backend must be ip:port", e.GetEnvId())
		}
	}
	u := k.GetUser()
	if u == "" || len(u) > 128 || strings.ContainsAny(u, " \t\r\n") || k.GetPassword() == "" {
		return fmt.Errorf("config: environment %s: kv user and password required", e.GetEnvId())
	}
	if r := k.GetCellRegion(); r != "" && !core.ValidRegion(r) {
		return fmt.Errorf("config: environment %s: bad kv cell region", e.GetEnvId())
	}
	if b := k.GetReadBackend(); b != "" {
		if ap, err := netip.ParseAddrPort(b); err != nil || !ap.Addr().IsValid() || ap.Port() == 0 || ap.Addr().IsUnspecified() {
			return fmt.Errorf("config: environment %s: kv read backend must be ip:port", e.GetEnvId())
		}
	}
	if err := validateMembers(e.GetEnvId(), "kv read", k.GetReadMembers()); err != nil {
		return err
	}
	return validateMembers(e.GetEnvId(), "kv", k.GetMembers())
}

// KVURL is host:port of the KV proxy on a network ("" when nothing listens there).
func (s *Server) KVURL(network string) string {
	if s.cfg.KVPort <= 0 {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, g := range s.netGWs[network] {
		if a, err := netip.ParseAddr(g); err == nil && a.Is4() && s.kvListeners[g] != nil {
			return net.JoinHostPort(g, strconv.Itoa(s.cfg.KVPort))
		}
	}
	for _, g := range s.netGWs[network] {
		if s.kvListeners[g] != nil {
			return net.JoinHostPort(g, strconv.Itoa(s.cfg.KVPort))
		}
	}
	return ""
}

func (s *Server) listenKVLocked(network, gw string) {
	if s.cfg.KVPort <= 0 || s.kvListeners[gw] != nil {
		return
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(gw, strconv.Itoa(s.cfg.KVPort)))
	if err != nil {
		s.failed[network] = "kv proxy: " + err.Error()
		s.cfg.Log.Warn("kv listener", "network", network, "addr", gw, "err", err)
		return
	}
	s.kvListeners[gw] = ln
	go s.acceptKV(ln, network, false)
	s.listenKVReadLocked(network, gw)
}

func (s *Server) acceptKV(ln net.Listener, network string, read bool) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.cfg.Log.Warn("kv listener accept", "network", network, "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go s.proxyKV(c, network, read)
	}
}

func (s *Server) dialKV(ctx context.Context, addr string) (net.Conn, error) {
	if s.cfg.KVDial != nil {
		return s.cfg.KVDial(ctx, addr)
	}
	d := net.Dialer{Timeout: 5 * time.Second, KeepAliveConfig: tcpKeepAlive}
	return d.DialContext(ctx, "tcp", addr)
}

// proxyKV forwards one client connection to its environment's Valkey. Nothing is parsed: the
// client authenticates as its environment's ACL user, and Valkey enforces the key prefix.
func (s *Server) proxyKV(c net.Conn, network string, read bool) {
	s.mu.Lock()
	id, ok := s.byNet[network]
	var kv *kvEntry
	if ok {
		kv = s.envs[id].kv
	}
	var mt *masterTracker
	if kv != nil && kv.redis != nil && !read {
		mt = s.trackers[kvTrackerKey(id)]
	}
	if s.closed || kv == nil || read && !kv.readReady() || !read && (!kv.ready() || kv.redis != nil && mt == nil) || len(s.kvConns[id]) >= maxKVConnsPerEnv {
		s.mu.Unlock()
		_ = c.Close()
		return
	}
	if s.kvConns[id] == nil {
		s.kvConns[id] = map[net.Conn]struct{}{}
	}
	s.kvConns[id][c] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.kvConns[id], c)
		if len(s.kvConns[id]) == 0 {
			delete(s.kvConns, id)
		}
		s.mu.Unlock()
		_ = c.Close()
	}()
	tuneTCP(c)
	var b net.Conn
	if read {
		conn, ok := s.connectRead(kv)
		if !ok {
			return
		}
		b = conn
	} else if mt != nil {
		// The cached master, never a probe on accept; with none, wait up to the hold.
		conn, a, ok := s.connectMaster(mt, s.dialKV)
		if !ok {
			return
		}
		if !mt.register(c, a) {
			_ = conn.Close()
			return
		}
		defer mt.unregister(c, a)
		b = conn
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := s.dialKV(ctx, kv.backend)
		cancel()
		if err != nil {
			s.cfg.Log.Debug("kv proxy dial", "environment", id, "err", err)
			return
		}
		b = conn
	}
	defer b.Close()
	tuneTCP(b)
	// The entry may have changed while dialling: Apply closed the registered client then.
	s.mu.Lock()
	_, still := s.kvConns[id][c]
	s.mu.Unlock()
	if !still {
		return
	}
	pipe(c, b) // either side ended: close both (the deferred closes end the other copy)
}

func (s *Server) closeKVConnsLocked(id string) {
	for c := range s.kvConns[id] {
		_ = c.Close()
	}
}

// ---- /v1/kv ----

func kvErr(w http.ResponseWriter, status int, code, msg string) {
	var b struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	b.Error.Code, b.Error.Message = code, msg
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(b)
}

func bearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return "", false
	}
	return strings.TrimSpace(h[7:]), true
}

// serveKV implements GET, PUT and DELETE /v1/kv/{key} (docs/API.md "KV from an app"). The key
// is relative to the environment's prefix; the token is the environment's config token.
func (s *Server) serveKV(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	key := strings.TrimPrefix(r.URL.Path, "/v1/kv/")
	if key == "" || len(key) > maxKVKey {
		kvErr(w, http.StatusNotFound, "not_found", "a key of 1 to 512 bytes is required: /v1/kv/{key}")
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete:
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT, DELETE")
		kvErr(w, http.StatusMethodNotAllowed, "bad_request", "use GET, PUT or DELETE")
		return
	}
	tok, ok := bearerToken(r)
	if !ok || !configdoc.WellFormed(tok) {
		kvErr(w, http.StatusUnauthorized, "unauthorized", "a Bearer token from BERTH_CONFIG_TOKEN is required")
		return
	}
	s.mu.RLock()
	id, e, err := s.authLocked(r, tok)
	var kv *kvEntry
	var mt *masterTracker
	if err == nil {
		kv = e.kv
		mt = s.trackers[kvTrackerKey(id)]
	}
	s.mu.RUnlock()
	switch {
	case errors.Is(err, configdoc.ErrUnauthorized):
		kvErr(w, http.StatusUnauthorized, "unauthorized", "the token is not valid for this environment")
		return
	case err != nil:
		kvErr(w, http.StatusServiceUnavailable, "unavailable", "not available yet; retry shortly")
		return
	case kv == nil:
		kvErr(w, http.StatusNotFound, "capability_disabled", "kv is not enabled for this project")
		return
	case !kv.ready():
		kvErr(w, http.StatusServiceUnavailable, "unavailable", "the project's Valkey is not running yet; retry shortly")
		return
	}
	if !s.cfg.Limiter.Allow(id) {
		w.Header().Set("Retry-After", "1")
		kvErr(w, http.StatusTooManyRequests, "rate_limited", "too many requests for this environment")
		return
	}
	var cmd [][]byte
	full := []byte(kv.prefix + key)
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		cmd = [][]byte{[]byte("GET"), full}
	case http.MethodDelete:
		cmd = [][]byte{[]byte("DEL"), full}
	case http.MethodPut:
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxKVValue))
		if err != nil {
			kvErr(w, http.StatusRequestEntityTooLarge, "too_large", "values are at most 1 MiB")
			return
		}
		cmd = [][]byte{[]byte("SET"), full, body}
		if v := r.URL.Query().Get("ttl"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > maxKVTTL {
				kvErr(w, http.StatusBadRequest, "bad_request", "ttl must be a number of seconds")
				return
			}
			cmd = append(cmd, []byte("EX"), []byte(strconv.Itoa(n)))
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	rep, err := s.kvDo(ctx, kv, mt, cmd)
	if err != nil {
		kvErr(w, http.StatusBadGateway, "unavailable", "the project's Valkey did not answer")
		return
	}
	if rep.GetError() != "" {
		switch {
		case strings.HasPrefix(rep.GetError(), "OOM"):
			kvErr(w, http.StatusInsufficientStorage, "kv_full", "the project's KV memory limit is reached")
		case strings.HasPrefix(rep.GetError(), "WRONGTYPE"):
			kvErr(w, http.StatusConflict, "wrong_type", "the key holds a value that is not a string")
		default:
			kvErr(w, http.StatusBadGateway, "kv_error", "the project's Valkey refused the command")
		}
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if rep.GetIsNil() {
			kvErr(w, http.StatusNotFound, "not_found", "no such key")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(rep.GetStr())))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(rep.GetStr())
		}
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// kvDo runs one /v1/kv command on a pooled Valkey connection from s.vpool (reusing
// authenticated TCP connections across HTTP requests instead of dialing+AUTHing per call).
func (s *Server) kvDo(ctx context.Context, kv *kvEntry, mt *masterTracker, cmd [][]byte) (*agentpb.ValkeyReply, error) {
	backend := kv.backend
	if kv.redis != nil {
		if mt == nil {
			return nil, errNoMaster
		}
		a, err := s.master(ctx, mt)
		if err != nil {
			return nil, err
		}
		backend = a.String()
	}
	p := &s.vpool
	c, reused, gen, err := p.get(ctx, backend, kv.user, kv.password)
	if err != nil {
		return nil, err
	}
	rep, err := c.Do(cmd...)
	if err != nil && reused && errors.Is(err, valkey.ErrNotSent) {
		_ = c.Close()
		if c, gen, err = p.fresh(ctx, backend, kv.user, kv.password); err != nil {
			return nil, err
		}
		rep, err = c.Do(cmd...)
	}
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	if mt != nil {
		if a, ok := mt.rt.Master(); !ok || a.String() != backend {
			_ = c.Close()
			return rep, nil
		}
	}
	p.put(backend, kv.user, kv.password, gen, c)
	return rep, nil
}
