package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestPanelEpochKeepsTheNewestAndRefusesOlder(t *testing.T) {
	dir := t.TempDir()
	p, err := openPanelEpoch(dir)
	if err != nil || p.seen() != nil {
		t.Fatalf("fresh node: %v %v", p.seen(), err)
	}
	// A panel without epochs is followed as before and remembered as nothing.
	if stale, err := p.observe(nil); stale || err != nil || p.seen() != nil {
		t.Fatalf("no epoch: %v %v", stale, err)
	}
	if stale, err := p.observe(&agentpb.PanelEpoch{Epoch: 2, Signature: []byte("sig2")}); stale || err != nil {
		t.Fatalf("first epoch: %v %v", stale, err)
	}
	if stale, _ := p.observe(&agentpb.PanelEpoch{Epoch: 2, Signature: []byte("sig2")}); stale {
		t.Fatal("the same panel again was refused")
	}
	if stale, _ := p.observe(&agentpb.PanelEpoch{Epoch: 3, Signature: []byte("sig3")}); stale {
		t.Fatal("the newer panel was refused")
	}
	// The replaced panel comes back (its machine rebooted): never obeyed again.
	if stale, err := p.observe(&agentpb.PanelEpoch{Epoch: 2, Signature: []byte("sig2")}); !stale || err != nil {
		t.Fatalf("the replaced panel was followed: %v %v", stale, err)
	}
	if got := p.seen(); got.GetEpoch() != 3 || string(got.GetSignature()) != "sig3" {
		t.Fatalf("seen %+v", got)
	}
	// It survives an agent restart, with the proof Hello presents.
	q, err := openPanelEpoch(dir)
	if err != nil || q.seen().GetEpoch() != 3 || string(q.seen().GetSignature()) != "sig3" {
		t.Fatalf("after restart: %+v %v", q.seen(), err)
	}
	if st, err := os.Stat(filepath.Join(dir, panelEpochFile)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v %v", st, err)
	}
	if stale, _ := q.observe(&agentpb.PanelEpoch{Epoch: 1}); !stale {
		t.Fatal("an older panel was followed after the restart")
	}
	// A damaged file stops the agent instead of forgetting what it followed.
	if err := os.WriteFile(filepath.Join(dir, panelEpochFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openPanelEpoch(dir); err == nil {
		t.Fatal("a damaged epoch file was read as no epoch")
	}
	// A nil store (tests that build an agent by hand) follows every panel.
	var none *panelEpoch
	if stale, err := none.observe(&agentpb.PanelEpoch{Epoch: 1}); stale || err != nil || none.seen() != nil {
		t.Fatal("nil store")
	}
}
