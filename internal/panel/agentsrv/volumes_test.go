package agentsrv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type volumeAgent struct {
	e      *enrolled
	a      *fakeAgent
	client agentpb.AgentServiceClient
	cmds   chan *agentpb.PanelMessage
}

func newVolumeAgent(t *testing.T, h *harness, capable bool) *volumeAgent {
	t.Helper()
	token, _, _, err := h.srv.CreateJoinToken(context.Background(), false, "u")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.connect(e, &agentpb.Hello{NodeId: e.id, VolumeTransfer: capable})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.cancel)
	v := &volumeAgent{e: e, a: a, client: agentpb.NewAgentServiceClient(h.dial(h.mtls(e.cert))), cmds: make(chan *agentpb.PanelMessage, 4)}
	go func() {
		defer close(v.cmds)
		for {
			cmd, err := a.stream.Recv()
			if err != nil {
				return
			}
			if cmd.GetHelloAck() != nil {
				continue
			}
			select {
			case v.cmds <- cmd:
			case <-a.stream.Context().Done():
				return
			}
		}
	}()
	waitFor(t, "volume agent connected", func() bool { return h.srv.reg.Connected(e.id) })
	return v
}

type moveAnswer struct {
	move VolumeMove
	err  error
}
type volumeSession struct {
	ctx               context.Context
	cancel            context.CancelFunc
	src, dst          *volumeAgent
	export, importCmd *agentpb.PanelMessage
	done              chan moveAnswer
}

func startVolumeSession(t *testing.T, h *harness, timeout time.Duration, with ...func(context.Context) context.Context) *volumeSession {
	t.Helper()
	v := &volumeSession{src: newVolumeAgent(t, h, true), dst: newVolumeAgent(t, h, true), done: make(chan moveAnswer, 1)}
	v.ctx, v.cancel = context.WithTimeout(context.Background(), timeout)
	for _, f := range with {
		v.ctx = f(v.ctx)
	}
	t.Cleanup(v.cancel)
	go func() {
		m, err := h.srv.MoveVolume(v.ctx, v.src.e.id, v.dst.e.id, "berth-org-service-env-data", map[string]string{"berth.org": "org", "berth.service": "service"})
		v.done <- moveAnswer{m, err}
	}()
	select {
	case v.export = <-v.src.cmds:
	case <-v.ctx.Done():
		t.Fatal("export command not dispatched")
	}
	select {
	case v.importCmd = <-v.dst.cmds:
	case <-v.ctx.Done():
		t.Fatal("import command not dispatched concurrently")
	}
	if v.export.GetExportVolume() == nil || v.importCmd.GetImportVolume() == nil {
		t.Fatal("wrong volume commands")
	}
	return v
}
func (v *volumeSession) header() *agentpb.VolumeChunk {
	x := v.export.GetExportVolume()
	return &agentpb.VolumeChunk{TransferId: x.TransferId, Token: x.Token}
}
func (v *volumeSession) receive(ctx context.Context) (agentpb.AgentService_ReceiveVolumeClient, error) {
	x := v.importCmd.GetImportVolume()
	return v.dst.client.ReceiveVolume(ctx, &agentpb.ReceiveVolumeRequest{TransferId: x.TransferId, Token: x.Token})
}
func volumeProof(data []byte) VolumeMove {
	h := sha256.Sum256(data)
	return VolumeMove{SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(h[:])}
}
func sendVolumeResult(t *testing.T, a *volumeAgent, cmd *agentpb.PanelMessage, p VolumeMove, success bool) {
	t.Helper()
	err := a.a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Result{Result: &agentpb.CommandResult{RequestId: cmd.RequestId, Ok: success, Result: &agentpb.CommandResult_VolumeTransfer{VolumeTransfer: &agentpb.VolumeTransferResult{SizeBytes: p.SizeBytes, Sha256: p.SHA256}}}}})
	if err != nil {
		t.Fatal(err)
	}
}
func awaitVolumeMove(t *testing.T, h *harness, v *volumeSession) moveAnswer {
	t.Helper()
	select {
	case a := <-v.done:
		h.srv.volumeMu.Lock()
		n := len(h.srv.volumes)
		h.srv.volumeMu.Unlock()
		if n != 0 {
			t.Fatal("completed volume transfer retained")
		}
		return a
	case <-time.After(3 * time.Second):
		t.Fatal("volume move did not end")
		return moveAnswer{}
	}
}
func awaitVolumeAttachments(t *testing.T, h *harness, v *volumeSession) {
	t.Helper()
	waitFor(t, "volume attachments", func() bool {
		h.srv.volumeMu.Lock()
		tr := h.srv.volumes[v.header().TransferId]
		h.srv.volumeMu.Unlock()
		if tr == nil {
			return false
		}
		tr.mu.Lock()
		defer tr.mu.Unlock()
		return tr.source && tr.target
	})
}
func relayTestVolume(t *testing.T, v *volumeSession, data []byte) VolumeMove {
	t.Helper()
	r, err := v.receive(v.ctx)
	if err != nil {
		t.Fatal(err)
	}
	type downloaded struct {
		data []byte
		sha  string
		err  error
	}
	download := make(chan downloaded, 1)
	go func() {
		var d downloaded
		for {
			c, err := r.Recv()
			if err != nil {
				if err != io.EOF {
					d.err = err
				}
				download <- d
				return
			}
			if c.TransferId != "" || c.Token != "" {
				d.err = errors.New("bearer credentials leaked in forwarded chunk")
			}
			d.data = append(d.data, c.Data...)
			if c.Eof {
				d.sha = c.Sha256
			}
		}
	}()
	u, err := v.src.client.SendVolume(v.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Send(v.header()); err != nil {
		t.Fatal(err)
	}
	for offset := 0; offset < len(data); offset += volumeChunkLimit {
		if err := u.Send(&agentpb.VolumeChunk{Data: data[offset:min(offset+volumeChunkLimit, len(data))]}); err != nil {
			t.Fatal(err)
		}
	}
	p := volumeProof(data)
	if err := u.Send(&agentpb.VolumeChunk{Eof: true, Sha256: p.SHA256}); err != nil {
		t.Fatal(err)
	}
	ack, err := u.CloseAndRecv()
	if err != nil || ack.GetSizeBytes() != p.SizeBytes {
		t.Fatalf("upload acknowledgment = %v, %v", ack, err)
	}
	select {
	case d := <-download:
		if d.err != nil || !bytes.Equal(d.data, data) || d.sha != p.SHA256 {
			t.Fatalf("download integrity failed: error %v, bytes %d", d.err, len(d.data))
		}
	case <-v.ctx.Done():
		t.Fatal("download did not end")
	}
	return p
}
func TestMoveVolumeAuthenticated(t *testing.T) {
	for _, size := range []int{0, 3*volumeChunkLimit + 17} {
		t.Run(fmt.Sprintf("bytes_%d", size), func(t *testing.T) {
			h := newHarness(t, Config{})
			v := startVolumeSession(t, h, 5*time.Second)
			x, y := v.export.GetExportVolume(), v.importCmd.GetImportVolume()
			secret, err := hex.DecodeString(x.Token)
			if err != nil || len(secret) != 32 || x.Token != y.Token || x.TransferId != y.TransferId || y.Labels["berth.org"] != "org" || x.Volume != y.Volume {
				t.Fatal("volume command contract mismatch")
			}
			p := relayTestVolume(t, v, bytes.Repeat([]byte("v"), size))
			sendVolumeResult(t, v.src, v.export, p, true)
			sendVolumeResult(t, v.dst, v.importCmd, p, true)
			if a := awaitVolumeMove(t, h, v); a.err != nil || a.move != p {
				t.Fatalf("move = %+v, %v", a.move, a.err)
			}
		})
	}
}
func TestVolumeStreamCredentials(t *testing.T) {
	h := newHarness(t, Config{})
	v := startVolumeSession(t, h, 5*time.Second)
	outsider := newVolumeAgent(t, h, true)
	noCert := agentpb.NewAgentServiceClient(h.dial(&tls.Config{RootCAs: h.srv.CA().Pool(), ServerName: "127.0.0.1"}))
	x := v.export.GetExportVolume()
	for _, tc := range []struct {
		name   string
		client agentpb.AgentServiceClient
		token  string
		code   codes.Code
	}{
		{"wrong token", v.src.client, strings.Repeat("0", 64), codes.PermissionDenied},
		{"wrong source node", v.dst.client, x.Token, codes.PermissionDenied},
		{"unrelated source node", outsider.client, x.Token, codes.PermissionDenied},
		{"no certificate", noCert, x.Token, codes.Unauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := tc.client.SendVolume(v.ctx)
			if err == nil {
				_ = u.Send(&agentpb.VolumeChunk{TransferId: x.TransferId, Token: tc.token})
				_, err = u.CloseAndRecv()
			}
			if status.Code(err) != tc.code {
				t.Fatalf("upload code = %v, want %v", status.Code(err), tc.code)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		client agentpb.AgentServiceClient
		token  string
		code   codes.Code
	}{
		{"wrong target token", v.dst.client, "wrong", codes.PermissionDenied},
		{"wrong target node", v.src.client, x.Token, codes.PermissionDenied},
		{"no target certificate", noCert, x.Token, codes.Unauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := tc.client.ReceiveVolume(v.ctx, &agentpb.ReceiveVolumeRequest{TransferId: x.TransferId, Token: tc.token})
			if err == nil {
				_, err = r.Recv()
			}
			if status.Code(err) != tc.code {
				t.Fatalf("download code = %v, want %v", status.Code(err), tc.code)
			}
		})
	}
	// Rejected attachments must leave both legitimate stream slots available.
	p := relayTestVolume(t, v, []byte("auth checked"))
	sendVolumeResult(t, v.src, v.export, p, true)
	sendVolumeResult(t, v.dst, v.importCmd, p, true)
	if a := awaitVolumeMove(t, h, v); a.err != nil {
		t.Fatal(a.err)
	}
}
func TestVolumeDuplicateAttachment(t *testing.T) {
	h := newHarness(t, Config{})
	v := startVolumeSession(t, h, 5*time.Second)
	u, err := v.src.client.SendVolume(v.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Send(v.header()); err != nil {
		t.Fatal(err)
	}
	r, err := v.receive(v.ctx)
	if err != nil {
		t.Fatal(err)
	}
	awaitVolumeAttachments(t, h, v)
	dup, _ := v.src.client.SendVolume(v.ctx)
	_ = dup.Send(v.header())
	if _, err := dup.CloseAndRecv(); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate upload: %v", err)
	}
	dupRecv, _ := v.receive(v.ctx)
	if _, err := dupRecv.Recv(); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate download: %v", err)
	}
	v.cancel()
	if a := awaitVolumeMove(t, h, v); !errors.Is(a.err, context.Canceled) {
		t.Fatalf("cancellation = %v", a.err)
	}
	if _, err := r.Recv(); err == nil {
		t.Fatal("original download survived cancellation")
	}
	if _, err := u.CloseAndRecv(); err == nil {
		t.Fatal("original upload survived cancellation")
	}
}
func TestVolumeRejectsMalformedStreams(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []*agentpb.VolumeChunk
		code   codes.Code
	}{
		{"truncated", nil, codes.DataLoss},
		{"oversized", []*agentpb.VolumeChunk{{Data: make([]byte, volumeChunkLimit+1)}}, codes.InvalidArgument},
		{"wrong sha", []*agentpb.VolumeChunk{{Eof: true, Sha256: strings.Repeat("0", 64)}}, codes.DataLoss},
		{"missing sha", []*agentpb.VolumeChunk{{Eof: true}}, codes.DataLoss},
		{"data after end", []*agentpb.VolumeChunk{{Eof: true, Sha256: volumeProof(nil).SHA256}, {Data: []byte("extra")}}, codes.InvalidArgument},
		{"data with sha", []*agentpb.VolumeChunk{{Data: []byte("a"), Sha256: "invalid"}}, codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Config{})
			v := startVolumeSession(t, h, 5*time.Second)
			r, _ := v.receive(v.ctx)
			u, _ := v.src.client.SendVolume(v.ctx)
			_ = u.Send(v.header())
			for _, c := range tc.chunks {
				_ = u.Send(c)
			}
			if _, err := u.CloseAndRecv(); status.Code(err) != tc.code {
				t.Fatalf("upload error = %v, want %v", err, tc.code)
			}
			if a := awaitVolumeMove(t, h, v); a.err == nil {
				t.Fatal("malformed stream succeeded")
			}
			if _, err := r.Recv(); err == nil || err == io.EOF {
				t.Fatalf("counterpart was not aborted: %v", err)
			}
		})
	}
}
func TestVolumeCommandProofs(t *testing.T) {
	for _, name := range []string{"wrong size", "wrong hash", "refused", "missing proof", "premature success"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, Config{})
			v := startVolumeSession(t, h, 5*time.Second)
			switch name {
			case "premature success":
				p := volumeProof(nil)
				sendVolumeResult(t, v.src, v.export, p, true)
				sendVolumeResult(t, v.dst, v.importCmd, p, true)
				select {
				case a := <-v.done:
					t.Fatalf("succeeded without streams: %v", a.err)
				case <-time.After(30 * time.Millisecond):
				}
				v.cancel()
			case "refused":
				sendVolumeResult(t, v.dst, v.importCmd, VolumeMove{}, false)
			case "missing proof":
				_ = v.src.a.stream.Send(ok(v.export.RequestId))
			default:
				p := relayTestVolume(t, v, []byte("verified"))
				sendVolumeResult(t, v.src, v.export, p, true)
				if name == "wrong size" {
					p.SizeBytes++
				} else {
					p.SHA256 = strings.Repeat("0", 64)
				}
				sendVolumeResult(t, v.dst, v.importCmd, p, true)
			}
			if a := awaitVolumeMove(t, h, v); a.err == nil {
				t.Fatal("invalid command proof succeeded")
			}
		})
	}
}
func TestVolumeCancellationAndDisconnect(t *testing.T) {
	for _, name := range []string{"cancel", "deadline", "source disconnect", "target disconnect", "download disconnect", "upload disconnect", "revoked source", "revoked target", "source blocked forwarding"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, Config{})
			h.srv.volumeReauth = 0 // the revoked cases send one chunk and expect it checked
			d := 5 * time.Second
			if name == "deadline" {
				d = 400 * time.Millisecond
			}
			v := startVolumeSession(t, h, d)
			streamCtx, streamCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer streamCancel()
			uCtx, uCancel := context.WithCancel(streamCtx)
			defer uCancel()
			u, _ := v.src.client.SendVolume(uCtx)
			_ = u.Send(v.header())
			if name == "source blocked forwarding" {
				_ = u.Send(&agentpb.VolumeChunk{Data: []byte("no target attached")})
				waitFor(t, "source attachment", func() bool {
					h.srv.volumeMu.Lock()
					tr := h.srv.volumes[v.header().TransferId]
					h.srv.volumeMu.Unlock()
					if tr == nil {
						return false
					}
					tr.mu.Lock()
					defer tr.mu.Unlock()
					return tr.source
				})
				uCancel()
				if a := awaitVolumeMove(t, h, v); a.err == nil {
					t.Fatal("source disconnect while forwarding succeeded")
				}
				return
			}
			rCtx, rCancel := context.WithCancel(streamCtx)
			defer rCancel()
			r, _ := v.receive(rCtx)
			awaitVolumeAttachments(t, h, v)
			switch name {
			case "cancel":
				v.cancel()
			case "source disconnect":
				v.src.a.cancel()
			case "target disconnect":
				v.dst.a.cancel()
			case "download disconnect":
				rCancel()
			case "upload disconnect":
				uCancel()
			case "revoked source", "revoked target":
				id := v.src.e.id
				if name == "revoked target" {
					id = v.dst.e.id
				}
				n, _ := h.st.System().Node(v.ctx, id)
				n.CertSerial = "revoked"
				if err := h.st.System().UpsertNode(v.ctx, n); err != nil {
					t.Fatal(err)
				}
				_ = u.Send(&agentpb.VolumeChunk{Data: []byte("recheck revocation")})
			}
			a := awaitVolumeMove(t, h, v)
			if a.err == nil {
				t.Fatal("cancelled transfer succeeded")
			}
			if name == "deadline" && !errors.Is(a.err, context.DeadlineExceeded) {
				t.Fatalf("deadline: %v", a.err)
			}
			if (name == "source disconnect" || name == "target disconnect") && !errors.Is(a.err, ErrNodeOffline) {
				t.Fatalf("disconnect: %v", a.err)
			}
			if _, err := r.Recv(); err == nil {
				t.Fatal("download did not terminate")
			}
			if _, err := u.CloseAndRecv(); err == nil {
				t.Fatal("upload did not terminate")
			}
			waitFor(t, "pending volume commands removed", func() bool { h.srv.reg.mu.Lock(); defer h.srv.reg.mu.Unlock(); return len(h.srv.reg.pending) == 0 })
		})
	}
}
func TestMoveVolumeRequiresCapableConnectedNodes(t *testing.T) {
	h := newHarness(t, Config{})
	src := newVolumeAgent(t, h, true)
	dst := newVolumeAgent(t, h, false)
	for _, tc := range []struct {
		from, to, volume string
		want             error
	}{
		{src.e.id, dst.e.id, "vol", nil},
		{src.e.id, "missing", "vol", ErrNodeOffline},
		{src.e.id, src.e.id, "vol", core.ErrInvalid},
		{src.e.id, dst.e.id, "", core.ErrInvalid},
	} {
		_, err := h.srv.MoveVolume(context.Background(), tc.from, tc.to, tc.volume, nil)
		if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Fatalf("move error: %v, want %v", err, tc.want)
		}
	}
	select {
	case <-src.cmds:
		t.Fatal("dispatched without capable peers")
	case <-dst.cmds:
		t.Fatal("dispatched without capable peers")
	default:
	}
}

// A stream re-verifies its node once per interval, not per chunk: a revocation inside the
// interval does not stop the chunk in flight, one past it ends the stream.
func TestVolumeReauthInterval(t *testing.T) {
	revokeSource := func(t *testing.T, h *harness, v *volumeSession) {
		t.Helper()
		n, err := h.st.System().Node(v.ctx, v.src.e.id)
		if err != nil {
			t.Fatal(err)
		}
		n.CertSerial = "revoked"
		if err := h.st.System().UpsertNode(v.ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("within the interval the chunk still flows", func(t *testing.T) {
		h := newHarness(t, Config{})
		h.srv.volumeReauth = time.Hour
		v := startVolumeSession(t, h, 5*time.Second)
		u, err := v.src.client.SendVolume(v.ctx)
		if err != nil {
			t.Fatal(err)
		}
		_ = u.Send(v.header())
		r, err := v.receive(v.ctx)
		if err != nil {
			t.Fatal(err)
		}
		awaitVolumeAttachments(t, h, v)
		revokeSource(t, h, v)
		if err := u.Send(&agentpb.VolumeChunk{Data: []byte("inside the interval")}); err != nil {
			t.Fatal(err)
		}
		c, err := r.Recv()
		if err != nil || string(c.GetData()) != "inside the interval" {
			t.Fatalf("chunk after an in-interval revocation: %v %v", c, err)
		}
		v.cancel()
	})
	t.Run("past the interval the revocation ends the stream", func(t *testing.T) {
		h := newHarness(t, Config{})
		h.srv.volumeReauth = 30 * time.Millisecond
		v := startVolumeSession(t, h, 5*time.Second)
		u, err := v.src.client.SendVolume(v.ctx)
		if err != nil {
			t.Fatal(err)
		}
		_ = u.Send(v.header())
		r, err := v.receive(v.ctx)
		if err != nil {
			t.Fatal(err)
		}
		awaitVolumeAttachments(t, h, v)
		revokeSource(t, h, v)
		time.Sleep(60 * time.Millisecond)
		_ = u.Send(&agentpb.VolumeChunk{Data: []byte("past the interval")})
		if a := awaitVolumeMove(t, h, v); a.err == nil {
			t.Fatal("transfer with a revoked source succeeded")
		}
		if _, err := u.CloseAndRecv(); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("upload after revocation: %v", err)
		}
		if _, err := r.Recv(); err == nil {
			t.Fatal("download did not terminate")
		}
	})
}

// A transfer has no total time limit, only a stall limit: it runs for many times the limit
// while chunks keep moving, and ends once none has moved for that long.
func TestVolumeMoveEndsOnAStallNotOnTotalTime(t *testing.T) {
	h := newHarness(t, Config{})
	const stall = 200 * time.Millisecond
	h.srv.volumeStall = stall
	v := startVolumeSession(t, h, 10*time.Second)
	u, err := v.src.client.SendVolume(v.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Send(v.header()); err != nil {
		t.Fatal(err)
	}
	r, err := v.receive(v.ctx)
	if err != nil {
		t.Fatal(err)
	}
	awaitVolumeAttachments(t, h, v)
	start := time.Now()
	for time.Since(start) < 4*stall {
		if err := u.Send(&agentpb.VolumeChunk{Data: []byte("slow but moving")}); err != nil {
			t.Fatalf("send after %s: %v", time.Since(start), err)
		}
		if _, err := r.Recv(); err != nil {
			t.Fatalf("a moving transfer ended after %s: %v", time.Since(start), err)
		}
		select {
		case a := <-v.done:
			t.Fatalf("a moving transfer ended after %s: %v", time.Since(start), a.err)
		case <-time.After(stall / 4):
		}
	}
	// Nothing moves any more.
	idle := time.Now()
	a := awaitVolumeMove(t, h, v)
	if !errors.Is(a.err, core.ErrVolumeStalled) {
		t.Fatalf("stalled transfer: %v", a.err)
	}
	if waited := time.Since(idle); waited < stall/2 || waited > 2*time.Second {
		t.Fatalf("stall noticed after %s, limit %s", waited, stall)
	}
	// The streams end with the transfer.
	if _, err := r.Recv(); err == nil {
		t.Fatal("target stream outlived the stalled transfer")
	}
}

// Agents that never attach their streams are a stall too, and cancelling still works.
func TestVolumeMoveStallBeforeAnyDataAndCancel(t *testing.T) {
	h := newHarness(t, Config{})
	h.srv.volumeStall = 100 * time.Millisecond
	v := startVolumeSession(t, h, 10*time.Second)
	if a := awaitVolumeMove(t, h, v); !errors.Is(a.err, core.ErrVolumeStalled) {
		t.Fatalf("transfer nobody attached to: %v", a.err)
	}
	h2 := newHarness(t, Config{})
	v2 := startVolumeSession(t, h2, 10*time.Second)
	v2.cancel()
	if a := awaitVolumeMove(t, h2, v2); !errors.Is(a.err, context.Canceled) {
		t.Fatalf("cancelled transfer: %v", a.err)
	}
}

// The caller sees the bytes that reached the target, in order, ending at the archive's size.
func TestVolumeMoveReportsProgress(t *testing.T) {
	h := newHarness(t, Config{})
	var seen []int64
	v := startVolumeSession(t, h, 5*time.Second, func(ctx context.Context) context.Context {
		return core.WithVolumeProgress(ctx, func(n int64) { seen = append(seen, n) })
	})
	data := bytes.Repeat([]byte("p"), 2*volumeChunkLimit+5)
	p := relayTestVolume(t, v, data)
	sendVolumeResult(t, v.src, v.export, p, true)
	sendVolumeResult(t, v.dst, v.importCmd, p, true)
	if a := awaitVolumeMove(t, h, v); a.err != nil {
		t.Fatal(a.err)
	}
	// MoveVolume has returned: seen is no longer written.
	if len(seen) == 0 || seen[len(seen)-1] != int64(len(data)) {
		t.Fatalf("progress %v, want it to end at %d", seen, len(data))
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] <= seen[i-1] {
			t.Fatalf("progress went backwards: %v", seen)
		}
	}
}
