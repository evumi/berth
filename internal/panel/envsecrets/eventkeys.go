package envsecrets

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// EventKeyPurpose is the SealOrgSecret purpose of security event keys (id: <environment>/<key>).
// Unlike the other secrets here a key belongs to exactly one environment, whatever the
// environment shares with others: an event must not count anywhere else.
const EventKeyPurpose = "waf-event-key"

// NewEventKey makes and stores a key. The value is what the application gets and is returned
// this once.
func NewEventKey(ctx context.Context, box Sealer, os store.OrgStore, envID, by string) (*store.WAFEventKey, string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, "", err
	}
	secret := hex.EncodeToString(b)
	k := &store.WAFEventKey{ID: ids.New("wek_"), EnvironmentID: envID, CreatedBy: by}
	var err error
	if k.Cipher, k.Nonce, err = box.SealOrgSecret(ctx, os.OrgID(), EventKeyPurpose, envID+"/"+k.ID, []byte(secret)); err != nil {
		return nil, "", err
	}
	if err := os.CreateWAFEventKey(ctx, k); err != nil {
		return nil, "", err
	}
	return k, k.ID + "." + secret, nil
}

// OpenEventKey is the key as the edge verifies with it.
func OpenEventKey(ctx context.Context, box Sealer, k store.WAFEventKey) (core.WAFEventKey, error) {
	b, err := box.OpenOrgSecret(ctx, k.OrgID, EventKeyPurpose, k.EnvironmentID+"/"+k.ID, k.Cipher, k.Nonce)
	return core.WAFEventKey{ID: k.ID, Secret: string(b)}, err
}

// injectEventKey gives the container the environment's newest key.
func injectEventKey(ctx context.Context, os store.OrgStore, box Sealer, log *slog.Logger, projectID, envID string, c *agentpb.RunContainer) bool {
	keys, err := os.WAFEventKeys(ctx, projectID)
	if err != nil {
		return false
	}
	for _, k := range keys {
		if k.EnvironmentID != envID {
			continue
		}
		v, err := OpenEventKey(ctx, box, k)
		if err != nil {
			if log != nil {
				log.Warn("security events key for a new container", "environment", envID, "err", err)
			}
			return false
		}
		c.Env[core.WAFEventsKeyVar] = v.ID + "." + v.Secret
		c.Redact = append(c.Redact, v.ID+"."+v.Secret, v.Secret)
		return true
	}
	return false
}
