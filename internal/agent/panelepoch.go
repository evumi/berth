package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/evumi/berth/internal/agentpb"
)

// panelEpochFile holds the newest panel epoch this node has followed, relative to the data dir.
const panelEpochFile = "panel-epoch.json"

// panelEpoch remembers the newest panel epoch a panel acknowledged, with its proof. Restoring
// the control plane's backup starts a new epoch; the replaced panel shares the CA, so this node
// would trust it again. Presenting the proof in every Hello makes that panel refuse the node
// (and retire itself), and a panel older than the one already followed is never obeyed.
type panelEpoch struct {
	path string
	mu   sync.Mutex
	cur  *agentpb.PanelEpoch
}

type panelEpochData struct {
	Epoch     uint64 `json:"epoch"`
	Signature []byte `json:"signature"`
}

func openPanelEpoch(dataDir string) (*panelEpoch, error) {
	p := &panelEpoch{path: filepath.Join(dataDir, panelEpochFile)}
	b, err := os.ReadFile(p.path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read panel epoch: %w", err)
	}
	var d panelEpochData
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("parse panel epoch: %w", err)
	}
	if d.Epoch > 0 {
		p.cur = &agentpb.PanelEpoch{Epoch: d.Epoch, Signature: d.Signature}
	}
	return p, nil
}

// seen is what Hello carries (nil: none yet).
func (p *panelEpoch) seen() *agentpb.PanelEpoch {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cur
}

// observe takes the epoch a panel acknowledged the stream with. stale: that panel is older
// than one this node already follows. A newer epoch is saved before it counts, so a restart
// cannot forget it; a panel without epochs (0) is followed as before.
func (p *panelEpoch) observe(e *agentpb.PanelEpoch) (stale bool, err error) {
	if p == nil || e.GetEpoch() == 0 {
		return false, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch cur := p.cur.GetEpoch(); {
	case e.GetEpoch() < cur:
		return true, nil
	case e.GetEpoch() == cur:
		return false, nil
	}
	b, err := json.Marshal(panelEpochData{Epoch: e.GetEpoch(), Signature: e.GetSignature()})
	if err != nil {
		return false, err
	}
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return false, fmt.Errorf("save panel epoch: %w", err)
	}
	if err := os.Rename(tmp, p.path); err != nil {
		return false, fmt.Errorf("save panel epoch: %w", err)
	}
	p.cur = &agentpb.PanelEpoch{Epoch: e.GetEpoch(), Signature: e.GetSignature()}
	return false, nil
}
