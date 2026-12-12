package agentsrv

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// ExportSandboxArtifact binds a single transfer to the sandbox's current node.
// The temporary payload is never a trusted .site and is removed after packing.
func (s *Server) ExportSandboxArtifact(ctx context.Context, sandbox *core.Sandbox, path string, consume func(io.Reader, bool) error) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	current, err := s.st.Org(sandbox.OrgID).Sandbox(ctx, sandbox.ID)
	if err != nil {
		return err
	}
	if current.Status != core.SandboxRunning || current.ProjectID != sandbox.ProjectID || current.NodeID != sandbox.NodeID {
		return core.ErrNotFound
	}
	offer, err := s.offerUpload(ctx, current.NodeID, true)
	if err != nil {
		return err
	}
	defer offer.Release()
	result, err := s.reg.Send(ctx, current.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_SandboxFileOp{SandboxFileOp: &agentpb.SandboxFileOp{
		OrgId: sandbox.OrgID, SandboxId: current.ID, Path: path, Op: "publish-static", TransferId: offer.ID, Token: offer.Token,
	}}})
	if err != nil {
		return err
	}
	name, _, _, ok := offer.Result()
	if !ok || !result.GetOk() || result.GetSandboxFile() == nil {
		return errors.New("sandbox could not export this workspace path")
	}
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return consume(f, result.GetSandboxFile().GetArchive())
}
