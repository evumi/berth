package configsrv

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"
)

// OtelGRPCURL returns host:port of the OTLP/gRPC bridge listener on network ("" when disabled or not listening).
func (s *Server) OtelGRPCURL(network string) string {
	if s.cfg.OtelGRPCPort <= 0 {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, g := range s.netGWs[network] {
		if a, err := netip.ParseAddr(g); err == nil && a.Is4() && s.otelGRPCListeners[g] != nil {
			return net.JoinHostPort(g, strconv.Itoa(s.cfg.OtelGRPCPort))
		}
	}
	for _, g := range s.netGWs[network] {
		if s.otelGRPCListeners[g] != nil {
			return net.JoinHostPort(g, strconv.Itoa(s.cfg.OtelGRPCPort))
		}
	}
	return ""
}

// PlannedOtelEndpoints returns the config listener base URL and optional OTLP/gRPC host:port
// for network, falling back to the engine's configured gateway IP when the bridge interface
// does not exist in the kernel yet (Podman netavark creates the bridge only when the first
// container on that network starts).
func (s *Server) PlannedOtelEndpoints(ctx context.Context, network string) (httpURL, grpcAddr string) {
	if !s.Enabled() {
		return "", ""
	}
	httpURL = s.URL(network)
	grpcAddr = s.OtelGRPCURL(network)
	if httpURL != "" {
		return httpURL, grpcAddr
	}
	if s.cfg.Docker == nil {
		return "", ""
	}
	n, ok, err := s.cfg.Docker.EnvNetwork(ctx, network)
	if err != nil || !ok {
		return "", ""
	}
	var best netip.Addr
	for _, gw := range n.Gateways {
		gw = gw.Unmap().WithZone("")
		if !gw.IsValid() || gw.IsLinkLocalUnicast() {
			continue
		}
		if !best.IsValid() || (gw.Is4() && !best.Is4()) {
			best = gw
			if best.Is4() {
				break
			}
		}
	}
	if !best.IsValid() {
		return "", ""
	}
	key := best.String()
	httpURL = "http://" + net.JoinHostPort(key, strconv.Itoa(s.cfg.Port))
	if s.cfg.OtelGRPCPort > 0 {
		grpcAddr = net.JoinHostPort(key, strconv.Itoa(s.cfg.OtelGRPCPort))
	}
	return httpURL, grpcAddr
}

func (s *Server) newOtelGRPCServer() *http.Server {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	return &http.Server{
		Handler:           http.HandlerFunc(s.serveOtelGRPC),
		Protocols:         p,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       90 * time.Second,
		WriteTimeout:      30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(s.cfg.Log.Handler(), slog.LevelDebug),
	}
}

func (s *Server) serveOtel(w http.ResponseWriter, r *http.Request) {
	if s.cfg.OtelHandler == nil {
		http.NotFound(w, r)
		return
	}
	network, ok := s.bridgeNetworkForRequest(r, false)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.cfg.OtelHandler(w, r, network)
}

func (s *Server) serveOtelGRPC(w http.ResponseWriter, r *http.Request) {
	if s.cfg.OtelGRPCHandler == nil {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "12")
		w.Header().Set("Grpc-Message", "otel gRPC ingress unavailable")
		w.WriteHeader(http.StatusOK)
		return
	}
	network, ok := s.bridgeNetworkForRequest(r, true)
	if !ok {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "16")
		w.Header().Set("Grpc-Message", "unauthenticated bridge")
		w.WriteHeader(http.StatusOK)
		return
	}
	s.cfg.OtelGRPCHandler(w, r, network)
}

func (s *Server) bridgeNetworkForRequest(r *http.Request, grpc bool) (string, bool) {
	la, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	ta, ok := la.(*net.TCPAddr)
	if !ok {
		return "", false
	}
	ip, ok := netip.AddrFromSlice(ta.IP)
	if !ok {
		return "", false
	}
	key := ip.Unmap().String()
	s.mu.RLock()
	defer s.mu.RUnlock()
	var l *listener
	if grpc {
		l = s.otelGRPCListeners[key]
	} else {
		l = s.listeners[key]
	}
	if l == nil {
		return "", false
	}
	return l.network, true
}

func (s *Server) listenOtelGRPCLocked(network, gw string) {
	if s.cfg.OtelGRPCPort <= 0 || s.otelGRPCServer == nil || s.otelGRPCListeners[gw] != nil {
		return
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(gw, strconv.Itoa(s.cfg.OtelGRPCPort)))
	if err != nil {
		s.cfg.Log.Warn("otel grpc listener", "network", network, "addr", gw, "err", err)
		return
	}
	s.otelGRPCListeners[gw] = &listener{network: network, ln: ln}
	go func() {
		if err := s.otelGRPCServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			s.cfg.Log.Warn("otel grpc listener stopped", "addr", gw, "err", err)
		}
	}()
}
