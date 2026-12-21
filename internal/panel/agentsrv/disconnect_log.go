package agentsrv

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/panel/store"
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

// recordDisconnect persists that the node's stream ended, for the node list and the node alert
// rules: the log line alone is gone with the journal, and the in-memory record with the next
// connect. clean is an orderly close (recvEnd), which is not a link drop. The stream's own
// context has ended by then: the caller passes one that has not.
func (s *Server) recordDisconnect(ctx context.Context, nodeID, reason, path string, clean bool) {
	d := store.NodeDisconnect{NodeID: nodeID, LeftAt: s.now(), Reason: reason, Path: path, Clean: clean}
	if err := s.st.System().AddNodeDisconnect(ctx, d); err != nil {
		s.log.Warn("record node disconnect", "node", nodeID, "err", err)
	}
}

// recordReturn closes the node's open disconnect rows. Rows left open by a previous panel
// process are closed here too: the node was away until now either way.
func (s *Server) recordReturn(ctx context.Context, nodeID string, at time.Time) {
	if err := s.st.System().EndNodeDisconnects(ctx, nodeID, at); err != nil {
		s.log.Warn("record node return", "node", nodeID, "err", err)
	}
}

// How a control stream ended. gRPC reports a stream the agent reset, a connection that went
// away and a context this panel cancelled all as Canceled, and only the last is known to be in
// order. An agent that stops half-closes its stream first, which arrives as io.EOF; a Canceled
// that is none of the cases below is therefore a drop, whatever the code suggests.
var (
	errReplaced = status.Error(codes.Canceled, "connection replaced or closed")
	errStopping = status.Error(codes.Canceled, "panel stopping")
	errUpdating = status.Error(codes.Canceled, "agent restarting for an update")
	errLost     = status.Error(codes.Unavailable, "connection lost or stream reset by the agent")
	errStuck    = status.Error(codes.Unavailable, "a send to the agent timed out")
)

const (
	// restartGrace is how long after an agent answered an UpdateAgent command a stream that
	// ends without a half-close is still the restart the command asked for: an agent older
	// than the half-close resets its stream when it stops. The restart follows the answer by
	// a second, or by up to half a minute when the agent first hands its dataplane back.
	restartGrace = time.Minute
	// recvEndWait bounds the wait for Recv after the stream's context ended. It returns at
	// once unless the handler of the last message is still running.
	recvEndWait = 2 * time.Second
)

// streamEnd says why a stream whose handler context ended did, and whether that was in order.
// The stream's own context still running means this panel cancelled it: a newer stream of the
// node took over, the node was disconnected here, or a send to it got stuck (the agent stopped
// reading, which is a drop). Otherwise the stream is over and Recv knows how.
func (s *Server) streamEnd(c *conn, stream context.Context, recvErr <-chan error) (error, bool) {
	nodeID := c.nodeID
	if c.sendStuck.Load() {
		return errStuck, false
	}
	if stream.Err() == nil {
		return errReplaced, true
	}
	t := time.NewTimer(recvEndWait)
	defer t.Stop()
	select {
	case err := <-recvErr:
		return s.recvEnd(nodeID, err)
	case <-t.C:
		return s.recvEnd(nodeID, stream.Err())
	}
}

// recvEnd classifies the error that ended Recv: (reason, clean).
func (s *Server) recvEnd(nodeID string, err error) (error, bool) {
	switch {
	case err == nil, errors.Is(err, io.EOF):
		return io.EOF, true // the agent closed its side: it is stopping
	case s.stopping.Load():
		return errStopping, true
	case status.Code(err) != codes.Canceled && !errors.Is(err, context.Canceled):
		return err, false // a transport error names itself
	case s.reg.takeRestart(nodeID):
		return errUpdating, true
	}
	return errLost, false
}

// disconnectLevel is Warn for a stream that died (transport error, missed heartbeats, a reset)
// and Info for a clean close (the agent restarting or updating, the panel stopping), so rolling
// updates do not bury real drops.
func disconnectLevel(clean bool) slog.Level {
	if clean {
		return slog.LevelInfo
	}
	return slog.LevelWarn
}

// disconnectReason names why a stream ended, for logs and the stored record: the gRPC code and
// message when there is one (a transport error says "Unavailable", missed heartbeats
// "DeadlineExceeded").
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
