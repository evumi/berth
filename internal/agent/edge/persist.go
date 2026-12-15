package edge

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/atomicfile"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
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
	var envelope struct {
		ClientIPPolicy *core.WAFClientIP `json:"clientIpPolicy"`
	}
	if err := json.Unmarshal(b, &envelope); err != nil || (envelope.ClientIPPolicy != nil && envelope.ClientIPPolicy.Validate() != nil) {
		s.log.Warn("edge: invalid saved client IP policy; waiting for the panel")
		return
	}
	// The saved table was applied before it was saved, so its purges already ran. Running
	// them again would empty those hosts' caches at every agent restart, long after the purge.
	if cur := s.tab.Load(); len(ae.GetPurge()) > 0 {
		if cur.purged == nil {
			cur.purged = map[string]bool{}
		}
		for _, p := range ae.GetPurge() {
			cur.purged[p.GetId()] = true
		}
	}
	if err := s.apply(ae, envelope.ClientIPPolicy); err != nil {
		s.log.Warn("edge: saved table not applied", "err", err)
	}
}

// persist saves the applied table for loadState.
func (s *Server) persist(ae *agentpb.ApplyEdge, policy *core.WAFClientIP) error {
	if s.cfg.StateFile == "" {
		return nil
	}
	if ae == nil {
		ae = &agentpb.ApplyEdge{}
	} else if len(ae.GetVisitorSalt()) > 0 || ae.GetVisitorSaltDay() != "" || len(ae.GetNextVisitorSalt()) > 0 || ae.GetNextVisitorSaltDay() != "" || len(ae.GetPowKey()) > 0 || len(ae.GetPrevPowKey()) > 0 || len(ae.GetNextPowKey()) > 0 {
		// Never persist daily visitor salts or PoW HMAC signing keys to disk; they stay in memory only.
		cp := proto.Clone(ae).(*agentpb.ApplyEdge)
		cp.VisitorSalt = nil
		cp.VisitorSaltDay = ""
		cp.NextVisitorSalt = nil
		cp.NextVisitorSaltDay = ""
		cp.PowKey = nil
		cp.PrevPowKey = nil
		cp.NextPowKey = nil
		ae = cp
	}
	b, err := protojson.Marshal(ae)
	if err != nil {
		return err
	}
	if policy != nil {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(b, &fields); err != nil {
			return err
		}
		fields["clientIpPolicy"], err = json.Marshal(policy)
		if err != nil {
			return err
		}
		b, err = json.Marshal(fields)
		if err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(s.cfg.StateFile), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(s.cfg.StateFile, b, 0o600)
}
