package agentsrv

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// goneRecord is a node's last disconnect (Server.gone).
type goneRecord struct {
	at     time.Time
	reason string
	path   string // mesh or public, the path the stream was on
}

func (s *Server) putGone(nodeID string, g goneRecord) {
	s.goneMu.Lock()
	defer s.goneMu.Unlock()
	if s.gone == nil {
		s.gone = map[string]goneRecord{}
	}
	s.gone[nodeID] = g
}

func (s *Server) takeGone(nodeID string) (goneRecord, bool) {
	s.goneMu.Lock()
	defer s.goneMu.Unlock()
	g, ok := s.gone[nodeID]
	delete(s.gone, nodeID)
	return g, ok
}

// disconnectLevel is Warn for a stream that died (transport error, missed heartbeats) and Info
// for a clean close (the agent restarting or updating, the panel stopping), so rolling updates
// do not bury real drops.
func disconnectLevel(err error) slog.Level {
	switch {
	case err == nil, errors.Is(err, io.EOF), errors.Is(err, context.Canceled):
		return slog.LevelInfo
	}
	if st, ok := status.FromError(err); ok && st.Code() == codes.Canceled {
		return slog.LevelInfo
	}
	return slog.LevelWarn
}

// disconnectReason names why a stream ended, for logs: the gRPC code and message when there is
// one (a transport error says "Unavailable"/"Canceled", missed heartbeats "DeadlineExceeded").
func disconnectReason(err error) string {
	switch {
	case err == nil:
		return "closed"
	case errors.Is(err, io.EOF):
		return "agent closed the stream"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	if st, ok := status.FromError(err); ok {
		return st.Code().String() + ": " + st.Message()
	}
	return err.Error()
}
