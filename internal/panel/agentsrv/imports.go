package agentsrv

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
)

// importOffer is one staged database dump a node may fetch once (RunImport).
type importOffer struct {
	ctx       context.Context
	node      string
	token     [sha256.Size]byte // hash only
	open      func() (io.ReadCloser, error)
	mu        sync.Mutex
	attached  bool
	delivered atomic.Int64
}

// ImportOffer is a dump offered to one node's FetchImport.
type ImportOffer struct {
	ID, Token string
	o         *importOffer
	release   func()
}

// Delivered is how many bytes the node has been sent so far.
func (o *ImportOffer) Delivered() int64 { return o.o.delivered.Load() }

// Release withdraws the offer and ends a stream still sending it.
func (o *ImportOffer) Release() { o.release() }

// SupportsDatabaseImport reports whether the node's connected agent understands RunImport.
func (r *Registry) SupportsDatabaseImport(nodeID string) bool {
	return r.Capabilities(nodeID).DatabaseImport
}

// OfferImport makes open's bytes available to nodeID's FetchImport, once, until ctx ends or
// the offer is released. The token goes to the agent inside RunImport only.
func (s *Server) OfferImport(ctx context.Context, nodeID string, open func() (io.ReadCloser, error)) (*ImportOffer, error) {
	if nodeID == "" || open == nil {
		return nil, errors.New("import offer: node and source required")
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(secret[:])
	ctx, cancel := context.WithCancel(ctx)
	o := &importOffer{ctx: ctx, node: nodeID, token: sha256.Sum256([]byte(token)), open: open}
	id := NewID("imp_")
	s.importMu.Lock()
	if s.imports == nil {
		s.imports = map[string]*importOffer{}
	}
	s.imports[id] = o
	s.importMu.Unlock()
	release := sync.OnceFunc(func() {
		cancel()
		s.importMu.Lock()
		delete(s.imports, id)
		s.importMu.Unlock()
	})
	return &ImportOffer{ID: id, Token: token, o: o, release: release}, nil
}

func (s *Server) attachImport(ctx context.Context, id, token string) (*importOffer, error) {
	n, _, err := s.authNode(ctx)
	if err != nil {
		return nil, err
	}
	s.importMu.Lock()
	o := s.imports[id]
	s.importMu.Unlock()
	if o == nil {
		return nil, status.Error(codes.NotFound, "import transfer not found")
	}
	h := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(h[:], o.token[:]) != 1 || n.ID != o.node {
		return nil, status.Error(codes.PermissionDenied, "import transfer credentials do not match")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ctx.Err() != nil {
		return nil, status.Error(codes.Canceled, "import transfer withdrawn")
	}
	if o.attached {
		return nil, status.Error(codes.AlreadyExists, "import transfer already fetched")
	}
	o.attached = true
	return o, nil
}

// FetchImport streams an offered dump to the node it was offered to.
func (s *Server) FetchImport(req *agentpb.FetchImportRequest, stream agentpb.AgentService_FetchImportServer) error {
	o, err := s.attachImport(stream.Context(), req.GetTransferId(), req.GetToken())
	if err != nil {
		return err
	}
	return volumeRPC(stream.Context(), func(cancel context.CancelCauseFunc) error {
		stop := context.AfterFunc(o.ctx, func() { cancel(status.Error(codes.Canceled, "import transfer withdrawn")) })
		defer stop()
		r, err := o.open()
		if err != nil {
			s.log.Warn("open staged import", "transfer", req.GetTransferId(), "err", err)
			return status.Error(codes.Internal, "the staged dump could not be read")
		}
		defer r.Close()
		h := sha256.New()
		buf := make([]byte, volumeChunkLimit)
		lastAuth := time.Now()
		for {
			n, rerr := io.ReadFull(r, buf)
			if n > 0 {
				if s.reauthDue(&lastAuth) {
					if _, _, err := s.authNode(stream.Context()); err != nil {
						return err
					}
				}
				_, _ = h.Write(buf[:n])
				if err := stream.Send(&agentpb.VolumeChunk{Data: buf[:n]}); err != nil {
					return err
				}
				o.delivered.Add(int64(n))
			}
			switch {
			case rerr == io.EOF || rerr == io.ErrUnexpectedEOF:
				return stream.Send(&agentpb.VolumeChunk{Eof: true, Sha256: hex.EncodeToString(h.Sum(nil))})
			case rerr != nil:
				s.log.Warn("read staged import", "transfer", req.GetTransferId(), "err", rerr)
				return status.Error(codes.DataLoss, "the staged dump could not be read")
			}
		}
	})
}
