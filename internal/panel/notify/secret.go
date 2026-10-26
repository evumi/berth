package notify

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/panel/secrets"
)

// Box is the slice of secrets.Box used to keep org secrets that are not variables (channel
// targets, the backup target's secret key), sealed with the org DEK under a domain-separated
// AAD (org|purpose|id).
type Box interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

// Seal encrypts value for (org, purpose, id) and returns ciphertext, nonce and last4.
func Seal(ctx context.Context, box Box, orgID, purpose, id string, value []byte) (cipher, nonce []byte, last4 string, err error) {
	cipher, nonce, err = box.SealOrgSecret(ctx, orgID, purpose, id, value)
	if err != nil {
		return nil, nil, "", fmt.Errorf("seal %s secret: %w", purpose, err)
	}
	return cipher, nonce, secrets.Last4(string(value)), nil
}

// Open decrypts what Seal produced for the same (org, purpose, id).
func Open(ctx context.Context, box Box, orgID, purpose, id string, cipher, nonce []byte) ([]byte, error) {
	pt, err := box.OpenOrgSecret(ctx, orgID, purpose, id, cipher, nonce)
	if err != nil {
		return nil, fmt.Errorf("open %s secret: %w", purpose, err)
	}
	return pt, nil
}
