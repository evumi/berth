package agentsrv

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	volumeChunkLimit = 1 << 20
	// volumeStallLimit ends a transfer in which no chunk moved for this long (from the source,
	// or on to the target; also while the agents attach, and while they verify after the last
	// chunk). There is no limit on the whole transfer: a large volume takes hours, and only a
	// transfer that stopped moving is one that will not finish.
	volumeStallLimit = 10 * time.Minute
	// volumeReauthInterval is how often a volume stream re-verifies its node (certificate still
	// on record, node not removed) after the attachment check: revocation mid-transfer is rare
	// and a store read per 1 MiB chunk made a 10 GiB move ten thousand reads.
	volumeReauthInterval = 30 * time.Second
	// volumeHeaderLimit bounds a SendVolume stream that has not named its transfer yet.
	volumeHeaderLimit = time.Minute
)

// VolumeMove describes the archive verified by the panel and both agents.
type VolumeMove struct {
	SizeBytes int64
	SHA256    string
}

type volumeTransfer struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	from   string
	to     string
	token  [sha256.Size]byte // hash only; the bearer token never leaves command messages
	mu     sync.Mutex
	source bool
	target bool
	chunks chan *agentpb.VolumeChunk // unbuffered: backpressure bounds archive memory
	sent   chan VolumeMove
	recv   chan struct{}
	// moved is when a chunk last moved (UnixNano), delivered the archive bytes the target got.
	moved     atomic.Int64
	delivered atomic.Int64
}

func (t *volumeTransfer) touch() { t.moved.Store(time.Now().UnixNano()) }

// MoveVolume copies a stopped service's volume without deleting the source. The caller must
// derive volume and labels from scoped server-side records and keep its writers stopped.
func (s *Server) MoveVolume(ctx context.Context, fromNode, toNode, volume string, labels map[string]string) (VolumeMove, error) {
	if fromNode == "" || toNode == "" || fromNode == toNode || volume == "" {
		return VolumeMove{}, fmt.Errorf("volume move: %w", core.ErrInvalid)
	}
	from, err := s.reg.waitConnNow(fromNode)
	if err != nil {
		return VolumeMove{}, err
	}
	to, err := s.reg.waitConnNow(toNode)
	if err != nil {
		return VolumeMove{}, err
	}
	if !from.caps.VolumeTransfer || !to.caps.VolumeTransfer {
		return VolumeMove{}, errors.New("volume move requires volume transfer support on both nodes")
	}
	// No deadline: the caller's ctx cancels, and the stall check below ends a stuck transfer.
	transferCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(context.Canceled)
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return VolumeMove{}, fmt.Errorf("volume transfer token: %w", err)
	}
	token := hex.EncodeToString(secret[:])
	id := NewID("vol_")
	t := &volumeTransfer{ctx: transferCtx, cancel: cancel, from: fromNode, to: toNode,
		token: sha256.Sum256([]byte(token)), chunks: make(chan *agentpb.VolumeChunk),
		sent: make(chan VolumeMove, 1), recv: make(chan struct{}, 1)}
	t.touch()
	s.volumeMu.Lock()
	if s.volumes == nil {
		s.volumes = make(map[string]*volumeTransfer)
	}
	s.volumes[id] = t
	s.volumeMu.Unlock()
	defer func() {
		s.volumeMu.Lock()
		delete(s.volumes, id)
		s.volumeMu.Unlock()
	}()

	commands := []struct {
		node string
		msg  *agentpb.PanelMessage
	}{
		{toNode, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_ImportVolume{ImportVolume: &agentpb.ImportVolume{TransferId: id, Token: token, Volume: volume, Labels: maps.Clone(labels)}}}},
		{fromNode, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_ExportVolume{ExportVolume: &agentpb.ExportVolume{TransferId: id, Token: token, Volume: volume}}}},
	}
	type answer struct {
		move VolumeMove
		err  error
	}
	results := make(chan answer, 2)
	for _, cmd := range commands {
		go func() {
			r, err := s.reg.Send(transferCtx, cmd.node, cmd.msg)
			if err == nil {
				if !r.GetOk() {
					// Agent error strings can include filesystem names; do not expose archive data.
					err = errors.New("agent refused volume transfer")
				} else if r.GetVolumeTransfer() == nil {
					err = errors.New("agent did not verify volume transfer")
				}
			}
			var move VolumeMove
			if err == nil {
				move = VolumeMove{SizeBytes: r.GetVolumeTransfer().GetSizeBytes(), SHA256: r.GetVolumeTransfer().GetSha256()}
			}
			results <- answer{move, err}
		}()
	}
	var proofs []VolumeMove
	var streamed VolumeMove
	sent, recv := t.sent, t.recv
	stall := s.volumeStall
	if stall <= 0 {
		stall = volumeStallLimit
	}
	tick := time.NewTicker(min(time.Second, max(stall/4, time.Millisecond)))
	defer tick.Stop()
	progress, reported := core.VolumeProgress(ctx), int64(0)
	report := func() {
		if n := t.delivered.Load(); progress != nil && n != reported {
			reported = n
			progress(n)
		}
	}
	// The last chunks may arrive between two ticks.
	defer report()
	for len(proofs) < 2 || sent != nil || recv != nil {
		select {
		case <-transferCtx.Done():
			return VolumeMove{}, fmt.Errorf("volume move: %w", context.Cause(transferCtx))
		case <-tick.C:
			report()
			if idle := time.Since(time.Unix(0, t.moved.Load())); idle >= stall {
				return VolumeMove{}, fmt.Errorf("volume move: no data moved for %s after %d bytes: %w", stall, t.delivered.Load(), core.ErrVolumeStalled)
			}
			continue
		case <-from.done:
			return VolumeMove{}, fmt.Errorf("volume source disconnected: %w", ErrNodeOffline)
		case <-to.done:
			return VolumeMove{}, fmt.Errorf("volume target disconnected: %w", ErrNodeOffline)
		case a := <-results:
			if a.err != nil {
				return VolumeMove{}, fmt.Errorf("volume command: %w", a.err)
			}
			if digest, err := hex.DecodeString(a.move.SHA256); err != nil || len(digest) != sha256.Size || a.move.SizeBytes < 0 {
				return VolumeMove{}, errors.New("invalid volume transfer proof")
			}
			proofs = append(proofs, a.move)
		case streamed = <-sent:
			sent = nil
		case <-recv:
			recv = nil
		}
		if sent == nil {
			for _, p := range proofs {
				if p != streamed {
					return VolumeMove{}, errors.New("volume transfer size or SHA-256 mismatch")
				}
			}
		}
	}
	if err := transferCtx.Err(); err != nil {
		return VolumeMove{}, err
	}
	return streamed, nil
}

// reauthDue reports whether a volume stream must re-verify its node now: once per
// volumeReauth (the attachment check already ran), or on every chunk when it is zero (tests).
func (s *Server) reauthDue(last *time.Time) bool {
	if s.volumeReauth > 0 && time.Since(*last) < s.volumeReauth {
		return false
	}
	*last = time.Now()
	return true
}

func (s *Server) attachVolume(ctx context.Context, id, token string, source bool) (*volumeTransfer, error) {
	n, _, err := s.authNode(ctx)
	if err != nil {
		return nil, err
	}
	s.volumeMu.Lock()
	t := s.volumes[id]
	s.volumeMu.Unlock()
	if t == nil {
		return nil, status.Error(codes.NotFound, "volume transfer not found")
	}
	h := sha256.Sum256([]byte(token))
	wantNode := t.to
	if source {
		wantNode = t.from
	}
	if subtle.ConstantTimeCompare(h[:], t.token[:]) != 1 || n.ID != wantNode {
		return nil, status.Error(codes.PermissionDenied, "volume transfer credentials do not match")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ctx.Err() != nil {
		return nil, status.FromContextError(t.ctx.Err()).Err()
	}
	attached := &t.target
	if source {
		attached = &t.source
	}
	if *attached {
		return nil, status.Error(codes.AlreadyExists, "volume stream already attached")
	}
	*attached = true
	return t, nil
}

// volumeRPC allows returning on hub cancellation even while gRPC flow control blocks Send or
// Recv. Returning the handler cancels its transport context, releasing the one I/O worker.
// It sets no deadline: an attached stream ends with its transfer (MoveVolume's stall check).
func volumeRPC(ctx context.Context, run func(context.CancelCauseFunc) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(context.Canceled)
	done := make(chan error, 1)
	go func() { done <- run(cancel) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		if err, ok := status.FromError(context.Cause(ctx)); ok {
			return err.Err()
		}
		return status.FromContextError(ctx.Err()).Err()
	}
}

func (s *Server) SendVolume(stream agentpb.AgentService_SendVolumeServer) error {
	if _, _, err := s.authNode(stream.Context()); err != nil {
		return err
	}
	return volumeRPC(stream.Context(), func(cancel context.CancelCauseFunc) (err error) {
		// Not attached to a transfer yet, so nothing else ends a stream that sends no header.
		header := time.AfterFunc(volumeHeaderLimit, func() {
			cancel(status.Error(codes.DeadlineExceeded, "volume header not received"))
		})
		first, err := stream.Recv()
		header.Stop()
		if err != nil {
			return status.Error(codes.InvalidArgument, "volume header required")
		}
		t, err := s.attachVolume(stream.Context(), first.GetTransferId(), first.GetToken(), true)
		if err != nil {
			return err
		}
		stop := context.AfterFunc(t.ctx, func() { cancel(context.Cause(t.ctx)) })
		defer stop()
		stopPeer := context.AfterFunc(stream.Context(), func() {
			t.cancel(status.FromContextError(stream.Context().Err()).Err())
		})
		defer stopPeer()
		defer func() {
			if err != nil {
				t.cancel(err)
			}
		}()
		if len(first.GetData()) != 0 || first.GetEof() || first.GetSha256() != "" {
			return status.Error(codes.InvalidArgument, "volume header must contain credentials only")
		}
		h := sha256.New()
		var size int64
		lastAuth := time.Now()
		for {
			chunk, recvErr := stream.Recv()
			if recvErr != nil {
				return status.Error(codes.DataLoss, "volume stream ended without explicit end")
			}
			if s.reauthDue(&lastAuth) {
				if _, _, err := s.authNode(stream.Context()); err != nil {
					return err
				}
			}
			if chunk.GetTransferId() != "" || chunk.GetToken() != "" || len(chunk.GetData()) > volumeChunkLimit {
				return status.Error(codes.InvalidArgument, "invalid volume chunk")
			}
			if chunk.GetEof() {
				digest := hex.EncodeToString(h.Sum(nil))
				if len(chunk.GetData()) != 0 || chunk.GetSha256() != digest {
					return status.Error(codes.DataLoss, "volume SHA-256 mismatch")
				}
				// Require half-close as well: no trailing archive data can follow its checksum.
				if _, recvErr := stream.Recv(); recvErr != io.EOF {
					return status.Error(codes.InvalidArgument, "volume data after explicit end")
				}
				select {
				case t.chunks <- &agentpb.VolumeChunk{Eof: true, Sha256: digest}:
				case <-t.ctx.Done():
					return status.FromContextError(t.ctx.Err()).Err()
				}
				if err := stream.SendAndClose(&agentpb.VolumeSendAck{SizeBytes: size}); err != nil {
					return err
				}
				t.sent <- VolumeMove{SizeBytes: size, SHA256: digest}
				return nil
			}
			if chunk.GetSha256() != "" || len(chunk.GetData()) == 0 {
				return status.Error(codes.InvalidArgument, "invalid volume data chunk")
			}
			_, _ = h.Write(chunk.Data)
			size += int64(len(chunk.Data))
			t.touch()
			select {
			case t.chunks <- chunk:
			case <-t.ctx.Done():
				return status.FromContextError(t.ctx.Err()).Err()
			}
		}
	})
}

func (s *Server) ReceiveVolume(req *agentpb.ReceiveVolumeRequest, stream agentpb.AgentService_ReceiveVolumeServer) error {
	t, err := s.attachVolume(stream.Context(), req.GetTransferId(), req.GetToken(), false)
	if err != nil {
		return err
	}
	return volumeRPC(stream.Context(), func(cancel context.CancelCauseFunc) (err error) {
		stop := context.AfterFunc(t.ctx, func() { cancel(context.Cause(t.ctx)) })
		defer stop()
		stopPeer := context.AfterFunc(stream.Context(), func() {
			t.cancel(status.FromContextError(stream.Context().Err()).Err())
		})
		defer stopPeer()
		defer func() {
			if err != nil {
				t.cancel(err)
			}
		}()
		lastAuth := time.Now()
		for {
			select {
			case <-stream.Context().Done():
				return status.FromContextError(stream.Context().Err()).Err()
			case <-t.ctx.Done():
				return status.FromContextError(t.ctx.Err()).Err()
			case chunk := <-t.chunks:
				if s.reauthDue(&lastAuth) {
					if _, _, err := s.authNode(stream.Context()); err != nil {
						return err
					}
				}
				if err := stream.Send(chunk); err != nil {
					return err
				}
				t.delivered.Add(int64(len(chunk.Data)))
				t.touch()
				if chunk.Eof {
					t.recv <- struct{}{}
					return nil
				}
			}
		}
	})
}
