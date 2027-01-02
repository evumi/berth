package envsecrets

import (
	"context"
	"crypto/rand"
	"encoding/hex"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// GatewayKeyPurpose is the SealOrgSecret purpose of trusted gateway keys (id:
// <environment>/<service>/<key>). Unlike a security event key it never reaches a container: the
// gateway runs somewhere else, and the application could name any visitor with it.
const GatewayKeyPurpose = "waf-gateway-key"

// NewGatewayKey makes and stores a key. The value is what the gateway gets and is returned this
// once.
func NewGatewayKey(ctx context.Context, box Sealer, os store.OrgStore, envID, serviceID, by string) (*store.WAFGatewayKey, string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, "", err
	}
	secret := hex.EncodeToString(b)
	k := &store.WAFGatewayKey{ID: ids.New("wgk_"), EnvironmentID: envID, ServiceID: serviceID, CreatedBy: by}
	var err error
	if k.Cipher, k.Nonce, err = box.SealOrgSecret(ctx, os.OrgID(), GatewayKeyPurpose, envID+"/"+serviceID+"/"+k.ID, []byte(secret)); err != nil {
		return nil, "", err
	}
	if err := os.CreateWAFGatewayKey(ctx, k); err != nil {
		return nil, "", err
	}
	return k, k.ID + "." + secret, nil
}

// OpenGatewayKey is the key as the edge verifies with it.
func OpenGatewayKey(ctx context.Context, box Sealer, k store.WAFGatewayKey) (core.WAFEventKey, error) {
	b, err := box.OpenOrgSecret(ctx, k.OrgID, GatewayKeyPurpose, k.EnvironmentID+"/"+k.ServiceID+"/"+k.ID, k.Cipher, k.Nonce)
	return core.WAFEventKey{ID: k.ID, Secret: string(b)}, err
}
