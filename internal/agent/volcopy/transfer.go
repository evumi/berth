package volcopy

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"path"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/client"
)

const MaxChunk = 1 << 20

type Sender interface {
	Send(*agentpb.VolumeChunk) error
	CloseAndRecv() (*agentpb.VolumeSendAck, error)
}

type Receiver interface {
	Recv() (*agentpb.VolumeChunk, error)
}

// Export sends a canonical archive whose directory root is '.', regardless of the daemon's
// CopyFromContainer archive wrapper. Numeric owners and file metadata remain in tar headers.
func (r *Runner) Export(ctx context.Context, q *agentpb.ExportVolume, open func(context.Context) (Sender, error)) (result *agentpb.VolumeTransferResult, err error) {
	if err = validRequest(q.GetVolume(), q.GetTransferId(), q.GetToken()); err != nil {
		return nil, err
	}
	release, err := r.acquire(q.GetVolume())
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	v, err := r.Docker.VolumeInspect(ctx, q.GetVolume(), client.VolumeInspectOptions{})
	if err != nil {
		return nil, errors.New("source volume not found or unavailable")
	}
	if v.Volume.Driver != "local" || len(v.Volume.Options) != 0 {
		return nil, errors.New("only local volumes without driver options can be copied")
	}
	if err = r.unused(ctx, q.GetVolume()); err != nil {
		return nil, err
	}
	image, err := r.image(ctx)
	if err != nil {
		return nil, err
	}
	helper, err := r.helper(ctx, q.GetVolume(), image, q.GetTransferId(), true)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, r.removeHelper(helper))
		if err != nil {
			result = nil
		}
	}()
	archive, err := r.Docker.CopyFromContainer(ctx, helper, client.CopyFromContainerOptions{SourcePath: "/data/."})
	if err != nil {
		return nil, errors.New("read source volume archive failed")
	}
	defer archive.Content.Close()
	stop := context.AfterFunc(ctx, func() { archive.Content.Close() })
	defer stop()
	stream, err := open(ctx)
	if err != nil {
		return nil, errors.New("open volume upload failed")
	}
	if err = stream.Send(&agentpb.VolumeChunk{TransferId: q.GetTransferId(), Token: q.GetToken()}); err != nil {
		return nil, errors.New("authorize volume upload failed")
	}
	w := &chunkWriter{send: stream.Send, hash: sha256.New()}
	if err = copyArchive(w, archive.Content, true); err != nil {
		return nil, errors.New("stream source volume archive failed")
	}
	if err = w.flush(); err != nil {
		return nil, err
	}
	sum := hex.EncodeToString(w.hash.Sum(nil))
	if err = stream.Send(&agentpb.VolumeChunk{Eof: true, Sha256: sum}); err != nil {
		return nil, errors.New("finish volume upload failed")
	}
	ack, err := stream.CloseAndRecv()
	if err != nil || ack.GetSizeBytes() != w.size {
		return nil, errors.New("volume upload acknowledgement failed")
	}
	return &agentpb.VolumeTransferResult{SizeBytes: w.size, Sha256: sum}, nil
}

// Import refuses all existing targets. A failed fresh import is removed only after the
// helper is gone and an independent ownership check confirms this transfer created it.
func (r *Runner) Import(ctx context.Context, q *agentpb.ImportVolume, open func(context.Context) (Receiver, error)) (result *agentpb.VolumeTransferResult, err error) {
	if err = validRequest(q.GetVolume(), q.GetTransferId(), q.GetToken()); err != nil {
		return nil, err
	}
	release, err := r.acquire(q.GetVolume())
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err = r.unused(ctx, q.GetVolume()); err != nil {
		return nil, err
	}
	image, err := r.image(ctx)
	if err != nil {
		return nil, err
	}
	owner, err := r.createVolume(ctx, q.GetVolume(), q.GetLabels())
	if err != nil {
		return nil, err
	}
	helper := ""
	defer func() {
		if helper != "" {
			if cleanup := r.removeHelper(helper); cleanup != nil {
				err = errors.Join(err, cleanup)
				result = nil
				return // a mounted volume must never be deleted
			}
		}
		if err != nil {
			err = errors.Join(err, r.removeVolume(q.GetVolume(), owner))
			result = nil
		}
	}()
	helper, err = r.helper(ctx, q.GetVolume(), image, owner, false)
	if err != nil {
		return nil, err
	}
	// A competing process may have created/populated the volume; never overwrite it.
	empty, err := r.Docker.CopyFromContainer(ctx, helper, client.CopyFromContainerOptions{SourcePath: "/data/."})
	if err != nil {
		return nil, errors.New("check destination volume failed")
	}
	stopEmpty := context.AfterFunc(ctx, func() { empty.Content.Close() })
	isEmpty := archiveEmpty(empty.Content)
	stopEmpty()
	empty.Content.Close()
	if !isEmpty {
		return nil, errors.New("destination volume is not empty")
	}
	stream, err := open(ctx)
	if err != nil {
		return nil, errors.New("open volume download failed")
	}
	input := &chunkReader{recv: stream, hash: sha256.New()}
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := copyArchive(pw, input, false)
		pw.CloseWithError(err)
		done <- err
	}()
	stop := context.AfterFunc(ctx, func() { pr.CloseWithError(ctx.Err()); pw.CloseWithError(ctx.Err()) })
	_, copyErr := r.Docker.CopyToContainer(ctx, helper, client.CopyToContainerOptions{DestinationPath: "/data", Content: pr, CopyUIDGID: true})
	contextErr := ctx.Err()
	// A daemon may reject a request before consuming its body. Unblock both the pipe writer
	// and any outstanding gRPC receive before waiting for the producer.
	cancel()
	pr.Close()
	archiveErr := <-done
	stop()
	if copyErr != nil || archiveErr != nil || !input.eof || contextErr != nil {
		return nil, errors.New("volume download or checksum verification failed")
	}
	return &agentpb.VolumeTransferResult{SizeBytes: input.size, Sha256: hex.EncodeToString(input.hash.Sum(nil))}, nil
}

// copyArchive strips only Docker's outer root. Import accepts canonical paths only. Symlinks
// may point outside the volume (ordinary volume contents), but archive entry/hardlink paths
// cannot escape; Docker's scoped extractor supplies the symlink traversal barrier.
func copyArchive(dst io.Writer, src io.Reader, dockerRoot bool) error {
	tr, tw := tar.NewReader(src), tar.NewWriter(dst)
	prefix := ""
	first := true
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.New("invalid volume archive")
		}
		if first && dockerRoot {
			first = false
			if h.Typeflag != tar.TypeDir {
				return errors.New("volume archive root is not a directory")
			}
			switch path.Clean(h.Name) {
			case ".":
			case "data":
				prefix = "data"
			default:
				return errors.New("unexpected volume archive root")
			}
		}
		name, err := archiveName(h.Name, prefix)
		if err != nil {
			return err
		}
		h.Name = name
		if h.Typeflag == tar.TypeLink {
			h.Linkname, err = archiveName(h.Linkname, prefix)
			if err != nil {
				return err
			}
		}
		// Device nodes and FIFOs are not portable volume data and need no place in helpers.
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeDir, tar.TypeSymlink, tar.TypeLink:
		default:
			return errors.New("unsupported volume archive entry")
		}
		// PAX path overrides must follow the normalized paths, not Docker's wrapper.
		delete(h.PAXRecords, "path")
		delete(h.PAXRecords, "linkpath")
		if err = tw.WriteHeader(h); err != nil {
			return errors.New("write volume archive header failed")
		}
		if _, err = io.Copy(tw, tr); err != nil {
			return errors.New("copy volume archive entry failed")
		}
	}
	if dockerRoot && first {
		return errors.New("missing volume archive root")
	}
	// Require the transport EOF too. Import must not expose successful tar EOF to Docker
	// until the checksum has been checked; export must not hide a truncated daemon response.
	if err := archiveTail(src); err != nil {
		return err
	}
	return tw.Close()
}

// Docker may pad a tar to a record boundary. Only zero padding may follow the logical EOF.
func archiveTail(src io.Reader) error {
	var buf [32 << 10]byte
	for {
		n, err := src.Read(buf[:])
		for _, b := range buf[:n] {
			if b != 0 {
				return errors.New("data follows volume archive end")
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func archiveName(name, prefix string) (string, error) {
	if strings.Contains(name, "\\") || path.IsAbs(name) {
		return "", errors.New("invalid volume archive path")
	}
	name = path.Clean(name)
	if prefix != "" {
		if name == prefix {
			name = "."
		} else if after, ok := strings.CutPrefix(name, prefix+"/"); ok {
			name = after
		} else {
			return "", errors.New("invalid volume archive root")
		}
	}
	if name == ".." || strings.HasPrefix(name, "../") {
		return "", errors.New("volume archive path escapes root")
	}
	return name, nil
}

func archiveEmpty(src io.Reader) bool {
	tr := tar.NewReader(src)
	h, err := tr.Next()
	if errors.Is(err, io.EOF) {
		return true
	}
	if err != nil || h.Typeflag != tar.TypeDir || (path.Clean(h.Name) != "." && path.Clean(h.Name) != "data") {
		return false
	}
	// Only the optional wrapper directory is empty. A child named data is still content.
	_, err = tr.Next()
	return errors.Is(err, io.EOF)
}

type chunkWriter struct {
	send func(*agentpb.VolumeChunk) error
	hash hash.Hash
	buf  []byte
	size int64
}

func (w *chunkWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part := min(MaxChunk-len(w.buf), len(p))
		w.buf = append(w.buf, p[:part]...)
		p = p[part:]
		if len(w.buf) == MaxChunk {
			if err := w.flush(); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}
func (w *chunkWriter) flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	if err := w.send(&agentpb.VolumeChunk{Data: w.buf}); err != nil {
		return errors.New("send volume data failed")
	}
	w.hash.Write(w.buf)
	w.size += int64(len(w.buf))
	// Reuse the chunk buffer across sends; Sender.Send marshals synchronously before returning.
	w.buf = w.buf[:0]
	return nil
}

type chunkReader struct {
	recv    Receiver
	hash    hash.Hash
	pending []byte
	size    int64
	eof     bool
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.pending) == 0 {
		if r.eof {
			return 0, io.EOF
		}
		c, err := r.recv.Recv()
		if err != nil {
			return 0, errors.New("volume stream ended before verified EOF")
		}
		if c == nil || len(c.GetData()) > MaxChunk || c.GetToken() != "" || c.GetTransferId() != "" {
			return 0, errors.New("invalid volume chunk")
		}
		if c.GetEof() {
			if len(c.GetData()) != 0 || c.GetSha256() != hex.EncodeToString(r.hash.Sum(nil)) {
				return 0, errors.New("volume checksum mismatch")
			}
			if _, err := r.recv.Recv(); !errors.Is(err, io.EOF) {
				return 0, errors.New("volume data after EOF")
			}
			r.eof = true
			return 0, io.EOF
		}
		if len(c.GetData()) == 0 || c.GetSha256() != "" {
			return 0, errors.New("invalid volume chunk framing")
		}
		r.pending = c.GetData()
		r.hash.Write(r.pending)
		r.size += int64(len(r.pending))
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
