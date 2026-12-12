package agentsrv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/staticbundle"
)

func dialAgentClient(t *testing.T, h *harness, e *enrolled) (agentpb.AgentServiceClient, func()) {
	t.Helper()
	conn := h.dial(h.mtls(e.cert))
	return agentpb.NewAgentServiceClient(conn), func() {}
}

func makeValidTestSite(t *testing.T) (path string, raw []byte, sum string) {
	t.Helper()
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "index.html"), []byte("<h1>hello static</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "test.site")
	res, err := staticbundle.PackDir(srcDir, out, staticbundle.PackOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return out, raw, res.SHA256
}

func TestStaticCapabilitiesAndSendGuards(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, Config{})
	tok, _, _, err := h.srv.CreateJoinToken(ctx, true, "u")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(tok)
	if err != nil {
		t.Fatal(err)
	}
	// Connect WITHOUT static capabilities: commands must be refused.
	a, err := h.connect(e, &agentpb.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", func() bool { return h.srv.Registry().Connected(e.id) })
	if h.srv.Registry().SupportsStaticEdge(e.id) || h.srv.Registry().SupportsStaticBuild(e.id) {
		t.Fatal("node without static Hello flags reported static caps")
	}
	if _, err := h.srv.Registry().Send(ctx, e.id, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_StageStaticBundle{StageStaticBundle: &agentpb.StageStaticBundle{BundleId: "b1"}},
	}); !errors.Is(err, ErrStaticEdgeUnsupported) {
		t.Fatalf("expected ErrStaticEdgeUnsupported, got %v", err)
	}
	if _, err := h.srv.Registry().Send(ctx, e.id, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_Build{Build: &agentpb.Build{StaticSite: true}},
	}); !errors.Is(err, ErrStaticBuildUnsupported) {
		t.Fatalf("expected ErrStaticBuildUnsupported, got %v", err)
	}
	a.cancel()
	waitFor(t, "disconnected", func() bool { return !h.srv.Registry().Connected(e.id) })

	// Reconnect WITH StaticEdge and StaticBuild.
	a2, err := h.connect(e, &agentpb.Hello{StaticEdge: true, StaticBuild: true, StaticWaiting: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a2.cancel()
	waitFor(t, "static caps", func() bool {
		return h.srv.Registry().Capabilities(e.id).StaticWaiting && h.srv.Registry().SupportsStaticEdge(e.id) && h.srv.Registry().SupportsStaticBuild(e.id)
	})
}

func TestUploadAndFetchStaticBundleRPCs(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, Config{})

	tokBuilder, _, _, err := h.srv.CreateJoinToken(ctx, false, "u")
	if err != nil {
		t.Fatal(err)
	}
	builder, err := h.enroll(tokBuilder)
	if err != nil {
		t.Fatal(err)
	}
	tokIngress, _, _, err := h.srv.CreateJoinToken(ctx, true, "u")
	if err != nil {
		t.Fatal(err)
	}
	ingress, err := h.enroll(tokIngress)
	if err != nil {
		t.Fatal(err)
	}

	_, siteBytes, siteSHA := makeValidTestSite(t)

	// 1. Offer upload to builder.
	upOffer, err := h.srv.OfferStaticUpload(ctx, builder.id)
	if err != nil {
		t.Fatal(err)
	}
	defer upOffer.Release()

	// Wrong node (ingress) trying to upload to builder's offer must be refused.
	ingCli, closeIng := dialAgentClient(t, h, ingress)
	defer closeIng()
	badStream, err := ingCli.UploadStaticBundle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = badStream.Send(&agentpb.StaticBundleChunk{TransferId: upOffer.ID, Token: upOffer.Token, Data: siteBytes, Eof: true, Sha256: siteSHA})
	if _, err := badStream.CloseAndRecv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for wrong node, got %v", err)
	}

	// Builder streams the .site bundle.
	bCli, closeB := dialAgentClient(t, h, builder)
	defer closeB()
	upStream, err := bCli.UploadStaticBundle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mid := len(siteBytes) / 2
	if err := upStream.Send(&agentpb.StaticBundleChunk{TransferId: upOffer.ID, Token: upOffer.Token, Data: siteBytes[:mid]}); err != nil {
		t.Fatal(err)
	}
	if err := upStream.Send(&agentpb.StaticBundleChunk{Data: siteBytes[mid:], Eof: true, Sha256: siteSHA}); err != nil {
		t.Fatal(err)
	}
	ack, err := upStream.CloseAndRecv()
	if err != nil {
		t.Fatalf("UploadStaticBundle ack: %v", err)
	}
	if ack.GetSha256() != siteSHA || ack.GetSizeBytes() != int64(len(siteBytes)) {
		t.Fatalf("unexpected ack: %+v", ack)
	}
	upPath, upSize, upSum, ok := upOffer.Result()
	if !ok || upPath == "" || upSize != int64(len(siteBytes)) || upSum != siteSHA {
		t.Fatalf("unexpected offer result: path=%q size=%d sum=%q ok=%v", upPath, upSize, upSum, ok)
	}

	// 2. Offer fetch to ingress node.
	fetchOffer, err := h.srv.OfferStaticFetch(ctx, ingress.id, func() (io.ReadCloser, error) {
		return os.Open(upPath)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fetchOffer.Release()

	fStream, err := ingCli.FetchStaticBundle(ctx, &agentpb.FetchStaticBundleRequest{TransferId: fetchOffer.ID, Token: fetchOffer.Token})
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	var eofSHA string
	for {
		ch, err := fStream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("FetchStaticBundle recv: %v", err)
		}
		got.Write(ch.GetData())
		if ch.GetEof() {
			eofSHA = ch.GetSha256()
		}
	}
	sum := sha256.Sum256(got.Bytes())
	if hex.EncodeToString(sum[:]) != siteSHA || eofSHA != siteSHA {
		t.Fatalf("fetched bundle mismatch: eof=%q got=%q want=%q", eofSHA, hex.EncodeToString(sum[:]), siteSHA)
	}

	// 3. On-demand recovery by bundle_id: allowed for ingress node, refused for non-ingress builder node.
	h.srv.SetStaticBundleResolver(func(_ context.Context, bundleID string) (io.ReadCloser, error) {
		if bundleID != "dep_live1" {
			return nil, os.ErrNotExist
		}
		return io.NopCloser(bytes.NewReader(siteBytes)), nil
	})
	badRec, err := bCli.FetchStaticBundle(ctx, &agentpb.FetchStaticBundleRequest{BundleId: "dep_live1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badRec.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for non-ingress recovery fetch, got %v", err)
	}

	okRec, err := ingCli.FetchStaticBundle(ctx, &agentpb.FetchStaticBundleRequest{BundleId: "dep_live1"})
	if err != nil {
		t.Fatal(err)
	}
	var recBuf bytes.Buffer
	for {
		ch, err := okRec.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recovery recv: %v", err)
		}
		recBuf.Write(ch.GetData())
	}
	if !bytes.Equal(recBuf.Bytes(), siteBytes) {
		t.Fatalf("recovery bytes mismatch")
	}
}
