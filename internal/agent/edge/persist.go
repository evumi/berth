package edge

import (
	"errors"
	"os"
	"path/filepath"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/evumi/berth/internal/agent/atomicfile"
	"github.com/evumi/berth/internal/agentpb"
)

// loadState applies the table saved by the last Apply, so protected hostnames answer right away
// after an agent restart instead of waiting for the panel to push routes again.
func (s *Server) loadState() {
	if s.cfg.StateFile == "" {
		return
	}
	b, err := os.ReadFile(s.cfg.StateFile)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		s.log.Warn("edge: read table state", "err", err)
		return
	}
	ae := &agentpb.ApplyEdge{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, ae); err != nil {
		s.log.Warn("edge: table state is corrupt; waiting for the panel", "err", err)
		return
	}
	if err := s.apply(ae); err != nil {
		s.log.Warn("edge: saved table not applied", "err", err)
	}
}

// persist saves the applied table for loadState.
func (s *Server) persist(ae *agentpb.ApplyEdge) error {
	if s.cfg.StateFile == "" {
		return nil
	}
	if ae == nil {
		ae = &agentpb.ApplyEdge{}
	}
	b, err := protojson.Marshal(ae)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.cfg.StateFile), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(s.cfg.StateFile, b, 0o600)
}
