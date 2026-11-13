package agentsrv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
)

func fetchAll(t *testing.T, s agentpb.AgentService_FetchImportClient) ([]byte, string, error) {
	t.Helper()
	var got []byte
	for {
		c, err := s.Recv()
		if err != nil {
			return got, "", err
		}
		if c.GetEof() {
			return got, c.GetSha256(), nil
		}
		if len(c.GetData()) > volumeChunkLimit {
			t.Fatalf("chunk of %d bytes", len(c.GetData()))
		}
		got = append(got, c.GetData()...)
	}
}

func TestFetchImport(t *testing.T) {
	h := newHarness(t, Config{})
	node := newVolumeAgent(t, h, true)
	other := newVolumeAgent(t, h, true)
	noCert := agentpb.NewAgentServiceClient(h.dial(&tls.Config{RootCAs: h.srv.CA().Pool(), ServerName: "127.0.0.1"}))
	data := bytes.Repeat([]byte("dump"), volumeChunkLimit/2+123)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	offer, err := h.srv.OfferImport(ctx, node.e.id, func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil })
	if err != nil {
		t.Fatal(err)
	}
	defer offer.Release()

	for _, tc := range []struct {
		name   string
		client agentpb.AgentServiceClient
		id     string
		token  string
		code   codes.Code
	}{
		{"wrong token", node.client, offer.ID, strings.Repeat("0", 64), codes.PermissionDenied},
		{"another node", other.client, offer.ID, offer.Token, codes.PermissionDenied},
		{"no certificate", noCert, offer.ID, offer.Token, codes.Unauthenticated},
		{"unknown transfer", node.client, "imp_nope", offer.Token, codes.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := tc.client.FetchImport(ctx, &agentpb.FetchImportRequest{TransferId: tc.id, Token: tc.token})
			if err == nil {
				_, err = s.Recv()
			}
			if status.Code(err) != tc.code {
				t.Fatalf("code = %v (%v), want %v", status.Code(err), err, tc.code)
			}
		})
	}

	s, err := node.client.FetchImport(ctx, &agentpb.FetchImportRequest{TransferId: offer.ID, Token: offer.Token})
	if err != nil {
		t.Fatal(err)
	}
	got, sum, err := fetchAll(t, s)
	want := sha256.Sum256(data)
	if err != nil || !bytes.Equal(got, data) || sum != hex.EncodeToString(want[:]) {
		t.Fatalf("fetched %d bytes, sum %s, err %v", len(got), sum, err)
	}
	if offer.Delivered() != int64(len(data)) {
		t.Fatalf("delivered = %d", offer.Delivered())
	}
	t.Run("only once", func(t *testing.T) {
		s, err := node.client.FetchImport(ctx, &agentpb.FetchImportRequest{TransferId: offer.ID, Token: offer.Token})
		if err == nil {
			_, err = s.Recv()
		}
		if status.Code(err) != codes.AlreadyExists {
			t.Fatalf("second fetch: %v", err)
		}
	})
}

func TestFetchImportRelease(t *testing.T) {
	h := newHarness(t, Config{})
	node := newVolumeAgent(t, h, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// An endless source: only the release ends the stream.
	offer, err := h.srv.OfferImport(ctx, node.e.id, func() (io.ReadCloser, error) { return io.NopCloser(zeroReader{}), nil })
	if err != nil {
		t.Fatal(err)
	}
	s, err := node.client.FetchImport(ctx, &agentpb.FetchImportRequest{TransferId: offer.ID, Token: offer.Token})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recv(); err != nil {
		t.Fatal(err)
	}
	offer.Release()
	if _, _, err := fetchAll(t, s); err == nil {
		t.Fatal("stream survived the release")
	}
	s2, err := node.client.FetchImport(ctx, &agentpb.FetchImportRequest{TransferId: offer.ID, Token: offer.Token})
	if err == nil {
		_, err = s2.Recv()
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("fetch after release: %v", err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// RunImport is never replayed: its transfer is single-use and the first attempt may have
// applied the dump. The caller learns the outcome is unknown.
func TestRunImportNotReplayedAfterDisconnect(t *testing.T) {
	r, conns, streams := newExecRegistry(t, "n")
	conns["n"].caps.DatabaseImport = true
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.Send(ctx, "n", &agentpb.PanelMessage{RequestId: "imp-once", Cmd: &agentpb.PanelMessage_RunImport{RunImport: &agentpb.RunImport{}}})
		done <- err
	}()
	streams["n"].waitMsgs(t, 1)
	replacement := &fakeConnStream{}
	rc := &conn{nodeID: "n", stream: replacement, done: make(chan struct{}), cancel: func() {}}
	rc.caps.DatabaseImport = true
	r.register(rc)
	close(conns["n"].done)
	select {
	case err := <-done:
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("send did not finish")
	}
	if n := len(replacement.msgs()); n != 0 {
		t.Fatalf("RunImport replayed %d times", n)
	}
}

// The panel giving up on an import (its time limit) asks the agent to stop the client.
func TestRunImportCancellationReachesAgent(t *testing.T) {
	r, conns, streams := newExecRegistry(t, "n")
	conns["n"].caps.DatabaseImport = true
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := r.Send(ctx, "n", &agentpb.PanelMessage{RequestId: "imp-cancel", Cmd: &agentpb.PanelMessage_RunImport{RunImport: &agentpb.RunImport{}}}); err == nil {
		t.Fatal("cancel succeeded")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		for _, msg := range streams["n"].msgs() {
			if msg.GetStopStream().GetStreamId() == "imp-cancel" {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the stop did not reach the agent")
}
