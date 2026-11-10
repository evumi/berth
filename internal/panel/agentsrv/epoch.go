package agentsrv

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"strconv"

	"github.com/evumi/berth/internal/agentpb"
)

// A panel epoch is one generation of the control plane's data: restoring a backup starts the
// next one (disaster.Restore). Two panels restored from the same data share a CA, so agents
// trust both; the epoch is what lets a node, and the older panel itself, tell which one was
// replaced. The proof is signed with the CA key, which only panels hold, so a node cannot
// retire a panel by claiming an epoch no panel reached.

func epochDigest(epoch uint64) []byte {
	sum := sha256.Sum256([]byte("berth-panel-epoch\n" + strconv.FormatUint(epoch, 10)))
	return sum[:]
}

// SignEpoch is this CA's proof that a panel reached epoch.
func (c *CA) SignEpoch(epoch uint64) (*agentpb.PanelEpoch, error) {
	sig, err := ecdsa.SignASN1(rand.Reader, c.key, epochDigest(epoch))
	if err != nil {
		return nil, err
	}
	return &agentpb.PanelEpoch{Epoch: epoch, Signature: sig}, nil
}

// VerifyEpoch reports whether e is a proof made with the CA's key.
func VerifyEpoch(ca *x509.Certificate, e *agentpb.PanelEpoch) bool {
	pub, ok := ca.PublicKey.(*ecdsa.PublicKey)
	return ok && e.GetEpoch() > 0 && ecdsa.VerifyASN1(pub, epochDigest(e.GetEpoch()), e.GetSignature())
}
