package agentsrv

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/staticbundle"
)

const staticBundleChunkLimit = 1 << 20 // 1 MiB per chunk

// StaticBundleResolver opens a persisted .site packfile by bundleID for authenticated ingress
// nodes recovering from a missing local cache entry.
type StaticBundleResolver func(ctx context.Context, bundleID string) (io.ReadCloser, error)

// SetStaticBundleResolver installs the on-demand ingress recovery resolver. Call before Serve.
func (s *Server) SetStaticBundleResolver(fn StaticBundleResolver) {
	s.staticMu.Lock()
	s.staticBundleResolver = fn
	s.staticMu.Unlock()
}

type staticUploadOffer struct {
	workspace bool
	ctx       context.Context
	node      string
	token     [sha256.Size]byte
	path      string
	mu        sync.Mutex
	attached  bool
	done      bool
	size      int64
	sha256    string
}

// StaticUploadOffer receives a single .site packfile uploaded by a builder node.
type StaticUploadOffer struct {
	ID, Token string
	o         *staticUploadOffer
	release   func()
}

// Path returns the temp file path holding the verified uploaded .site bundle, if completed.
func (o *StaticUploadOffer) Path() string {
	o.o.mu.Lock()
	defer o.o.mu.Unlock()
	if !o.o.done {
		return ""
	}
	return o.o.path
}

// Result returns the completed upload's path, size, sha256, and whether upload finished.
func (o *StaticUploadOffer) Result() (path string, size int64, sum string, ok bool) {
	o.o.mu.Lock()
	defer o.o.mu.Unlock()
	return o.o.path, o.o.size, o.o.sha256, o.o.done
}

// Release cancels any in-flight upload and deletes the temporary file.
func (o *StaticUploadOffer) Release() { o.release() }

// OfferStaticUpload prepares a one-time upload slot for nodeID to stream a .site packfile.
func (s *Server) OfferStaticUpload(ctx context.Context, nodeID string) (*StaticUploadOffer, error) {
	return s.offerUpload(ctx, nodeID, false)
}

func (s *Server) offerUpload(ctx context.Context, nodeID string, workspace bool) (*StaticUploadOffer, error) {
	if nodeID == "" {
		return nil, errors.New("static upload offer: node id required")
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(secret[:])
	dir := filepath.Join(s.cfg.DataDir, "static-uploads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "upload-*.site")
	if err != nil {
		return nil, err
	}
	tmpPath := f.Name()
	_ = f.Close()

	octx, cancel := context.WithCancel(ctx)
	id := NewID("stu_")
	o := &staticUploadOffer{workspace: workspace,
		ctx:   octx,
		node:  nodeID,
		token: sha256.Sum256([]byte(token)),
		path:  tmpPath,
	}
	s.staticMu.Lock()
	if s.staticUploads == nil {
		s.staticUploads = map[string]*staticUploadOffer{}
	}
	s.staticUploads[id] = o
	s.staticMu.Unlock()

	release := sync.OnceFunc(func() {
		cancel()
		s.staticMu.Lock()
		delete(s.staticUploads, id)
		s.staticMu.Unlock()
		_ = os.Remove(tmpPath)
	})
	return &StaticUploadOffer{ID: id, Token: token, o: o, release: release}, nil
}

func (s *Server) attachStaticUpload(ctx context.Context, id, token string) (*staticUploadOffer, error) {
	n, _, err := s.authNode(ctx)
	if err != nil {
		return nil, err
	}
	s.staticMu.Lock()
	o := s.staticUploads[id]
	s.staticMu.Unlock()
	if o == nil {
		return nil, status.Error(codes.NotFound, "static upload transfer not found")
	}
	h := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(h[:], o.token[:]) != 1 || n.ID != o.node {
		return nil, status.Error(codes.PermissionDenied, "static upload credentials do not match")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ctx.Err() != nil {
		return nil, status.Error(codes.Canceled, "static upload withdrawn")
	}
	if o.attached {
		return nil, status.Error(codes.AlreadyExists, "static upload already started")
	}
	o.attached = true
	return o, nil
}

// UploadStaticBundle receives a builder node's streamed .site packfile into its offered temp file.
func (s *Server) UploadStaticBundle(stream agentpb.AgentService_UploadStaticBundleServer) error {
	first, err := stream.Recv()
	if err != nil {
		return status.Error(codes.InvalidArgument, "missing initial static bundle chunk")
	}
	o, err := s.attachStaticUpload(stream.Context(), first.GetTransferId(), first.GetToken())
	if err != nil {
		return err
	}
	return volumeRPC(stream.Context(), func(cancel context.CancelCauseFunc) error {
		stop := context.AfterFunc(o.ctx, func() { cancel(status.Error(codes.Canceled, "static upload withdrawn")) })
		defer stop()

		f, err := os.OpenFile(o.path, os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return status.Error(codes.Internal, "could not open static upload destination")
		}
		closed := false
		defer func() {
			if !closed {
				_ = f.Close()
			}
		}()

		h := sha256.New()
		var total int64
		lastAuth := time.Now()
		chunk := first

		for {
			if len(chunk.GetData()) > staticBundleChunkLimit {
				return status.Error(codes.InvalidArgument, "static bundle chunk exceeds 1 MiB")
			}
			if len(chunk.GetData()) > 0 {
				if s.reauthDue(&lastAuth) {
					if _, _, err := s.authNode(stream.Context()); err != nil {
						return err
					}
				}
				total += int64(len(chunk.GetData()))
				if total > staticbundle.MaxBundleBytes {
					return status.Error(codes.ResourceExhausted, "static bundle exceeds maximum size")
				}
				if _, err := f.Write(chunk.GetData()); err != nil {
					return status.Error(codes.Internal, "failed writing static bundle")
				}
				_, _ = h.Write(chunk.GetData())
			}
			if chunk.GetEof() {
				got := hex.EncodeToString(h.Sum(nil))
				if want := chunk.GetSha256(); want != "" && !strings.EqualFold(want, got) {
					return status.Error(codes.DataLoss, "static bundle sha256 mismatch")
				}
				if err := f.Sync(); err != nil {
					return status.Error(codes.Internal, "failed syncing static bundle")
				}
				closed = true
				if err := f.Close(); err != nil {
					return status.Error(codes.Internal, "failed closing static bundle")
				}
				// Workspace inputs are raw files or tar.gz, validated by the
				// panel packer before they can enter the static store. Builder
				// offers always require a real .site packfile.
				if !o.workspace {
					b, err := staticbundle.Open(o.path)
					if err != nil {
						return status.Errorf(codes.InvalidArgument, "invalid static bundle: %v", err)
					}
					_ = b.Close()

				}
				o.mu.Lock()
				o.size = total
				o.sha256 = got
				o.done = true
				o.mu.Unlock()
				return stream.SendAndClose(&agentpb.StaticBundleAck{SizeBytes: total, Sha256: got})
			}
			var rerr error
			chunk, rerr = stream.Recv()
			if rerr == io.EOF {
				return status.Error(codes.DataLoss, "static bundle stream ended without eof")
			}
			if rerr != nil {
				return rerr
			}
		}
	})
}

type staticFetchOffer struct {
	ctx       context.Context
	node      string
	token     [sha256.Size]byte
	open      func() (io.ReadCloser, error)
	mu        sync.Mutex
	attached  bool
	delivered atomic.Int64
}

// StaticFetchOffer represents a one-time .site packfile offered to an ingress node.
type StaticFetchOffer struct {
	ID, Token string
	o         *staticFetchOffer
	release   func()
}

// Delivered returns how many bytes have been streamed so far.
func (o *StaticFetchOffer) Delivered() int64 { return o.o.delivered.Load() }

// Release withdraws the fetch offer and cancels an active stream.
func (o *StaticFetchOffer) Release() { o.release() }

// OfferStaticFetch makes a .site packfile available to nodeID's FetchStaticBundle once.
func (s *Server) OfferStaticFetch(ctx context.Context, nodeID string, open func() (io.ReadCloser, error)) (*StaticFetchOffer, error) {
	if nodeID == "" || open == nil {
		return nil, errors.New("static fetch offer: node and opener required")
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(secret[:])
	octx, cancel := context.WithCancel(ctx)
	id := NewID("stf_")
	o := &staticFetchOffer{
		ctx:   octx,
		node:  nodeID,
		token: sha256.Sum256([]byte(token)),
		open:  open,
	}
	s.staticMu.Lock()
	if s.staticFetches == nil {
		s.staticFetches = map[string]*staticFetchOffer{}
	}
	s.staticFetches[id] = o
	s.staticMu.Unlock()

	release := sync.OnceFunc(func() {
		cancel()
		s.staticMu.Lock()
		delete(s.staticFetches, id)
		s.staticMu.Unlock()
	})
	return &StaticFetchOffer{ID: id, Token: token, o: o, release: release}, nil
}

func (s *Server) attachStaticFetch(ctx context.Context, id, token string) (*staticFetchOffer, error) {
	n, _, err := s.authNode(ctx)
	if err != nil {
		return nil, err
	}
	s.staticMu.Lock()
	o := s.staticFetches[id]
	s.staticMu.Unlock()
	if o == nil {
		return nil, status.Error(codes.NotFound, "static fetch transfer not found")
	}
	h := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(h[:], o.token[:]) != 1 || n.ID != o.node {
		return nil, status.Error(codes.PermissionDenied, "static fetch credentials do not match")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ctx.Err() != nil {
		return nil, status.Error(codes.Canceled, "static fetch withdrawn")
	}
	if o.attached {
		return nil, status.Error(codes.AlreadyExists, "static fetch already used")
	}
	o.attached = true
	return o, nil
}

// FetchStaticBundle streams a .site packfile to an ingress node, either via a one-time
// (transfer_id, token) staging offer or via on-demand bundle_id recovery for an authenticated
// ingress node.
func (s *Server) FetchStaticBundle(req *agentpb.FetchStaticBundleRequest, stream agentpb.AgentService_FetchStaticBundleServer) error {
	var (
		openFn    func() (io.ReadCloser, error)
		offerCtx  context.Context
		delivered *atomic.Int64
	)

	if req.GetTransferId() != "" {
		o, err := s.attachStaticFetch(stream.Context(), req.GetTransferId(), req.GetToken())
		if err != nil {
			return err
		}
		openFn = o.open
		offerCtx = o.ctx
		delivered = &o.delivered
	} else if bid := req.GetBundleId(); bid != "" {
		n, _, err := s.authNode(stream.Context())
		if err != nil {
			return err
		}
		if !n.Ingress {
			return status.Error(codes.PermissionDenied, "only ingress nodes may fetch static bundles by id")
		}
		s.staticMu.Lock()
		resolver := s.staticBundleResolver
		s.staticMu.Unlock()
		if resolver == nil {
			return status.Error(codes.Unimplemented, "on-demand static bundle fetch is not enabled")
		}
		openFn = func() (io.ReadCloser, error) {
			return resolver(stream.Context(), bid)
		}
		offerCtx = stream.Context()
	} else {
		return status.Error(codes.InvalidArgument, "transfer_id or bundle_id is required")
	}

	return volumeRPC(stream.Context(), func(cancel context.CancelCauseFunc) error {
		stop := context.AfterFunc(offerCtx, func() { cancel(status.Error(codes.Canceled, "static fetch withdrawn")) })
		defer stop()

		r, err := openFn()
		if err != nil {
			s.log.Warn("open static bundle for fetch", "transfer", req.GetTransferId(), "bundle", req.GetBundleId(), "err", err)
			return status.Error(codes.NotFound, "static bundle could not be opened")
		}
		defer r.Close()

		h := sha256.New()
		buf := make([]byte, staticBundleChunkLimit)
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
				if err := stream.Send(&agentpb.StaticBundleChunk{Data: buf[:n]}); err != nil {
					return err
				}
				if delivered != nil {
					delivered.Add(int64(n))
				}
			}
			switch {
			case rerr == io.EOF || rerr == io.ErrUnexpectedEOF:
				return stream.Send(&agentpb.StaticBundleChunk{Eof: true, Sha256: hex.EncodeToString(h.Sum(nil))})
			case rerr != nil:
				s.log.Warn("read static bundle for fetch", "transfer", req.GetTransferId(), "bundle", req.GetBundleId(), "err", rerr)
				return status.Error(codes.DataLoss, "static bundle could not be read")
			}
		}
	})
}
