// Package envsecrets owns the platform secrets of an environment (env_platform_secrets):
// BERTH_SIGNING_SECRET (Berth-Signature of cron, queue and alarm deliveries), CRON_SECRET (the
// Bearer token of vercel.json crons) and QUEUE_MESSAGE_KEY (seals queue payloads in the project's
// Valkey). Each is 32 random bytes as 64 hex characters, made on first use and sealed with the
// org DEK. The RunContainer wrapper here is the one place that adds BERTH_SIGNING_SECRET and
// CRON_SECRET to containers, so cron, queues and alarms share one signing secret. It also adds
// BERTH_SECURITY_EVENTS_KEY (eventkeys.go), which people make and delete themselves.
package envsecrets

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/store"
)

// Purpose is the SealOrgSecret purpose of these secrets (id: <environment>/<name>).
const Purpose = "platform-secret"

// Sealer seals and opens org secrets (*secrets.Box).
type Sealer interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

// Get returns the environment's secret name, creating it on first use. Concurrent first uses
// agree on one value (CreatePlatformSecret keeps the first).
func Get(ctx context.Context, box Sealer, os store.OrgStore, envID, name string) ([]byte, error) {
	e, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	scope, err := capabilityscope.Resolve(ctx, os, e.ProjectID, envID)
	if err != nil {
		return nil, err
	}
	envID = scope.ID
	p, err := os.PlatformSecret(ctx, envID, name)
	if errors.Is(err, core.ErrNotFound) {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		v := []byte(hex.EncodeToString(b))
		c, n, serr := box.SealOrgSecret(ctx, os.OrgID(), Purpose, envID+"/"+name, v)
		if serr != nil {
			return nil, serr
		}
		p, err = os.CreatePlatformSecret(ctx, &store.PlatformSecret{EnvironmentID: envID, Name: name, Cipher: c, Nonce: n, CreatedAt: time.Now().UTC()})
	}
	if err != nil {
		return nil, err
	}
	return box.OpenOrgSecret(ctx, os.OrgID(), Purpose, envID+"/"+name, p.Cipher, p.Nonce)
}

// Key returns a 32-byte key kept as the environment's secret name (QUEUE_MESSAGE_KEY).
func Key(ctx context.Context, box Sealer, os store.OrgStore, envID, name string) ([]byte, error) {
	v, err := Get(ctx, box, os, envID, name)
	if err != nil {
		return nil, err
	}
	k, err := hex.DecodeString(string(v))
	if err != nil || len(k) != 32 {
		return nil, errors.New("envsecrets: " + name + " is not a 32-byte key")
	}
	return k, nil
}

// Inject returns run with BERTH_SIGNING_SECRET (cron, queues or alarms on for the project),
// CRON_SECRET (cron on, unless the service sets its own) and BERTH_SECURITY_EVENTS_KEY (the
// environment has one) added and redacted, or nil when it adds nothing. A failure leaves the container without them (it is logged).
func Inject(ctx context.Context, st store.Store, box Sealer, log *slog.Logger, run *agentpb.RunContainer) *agentpb.RunContainer {
	l := run.GetLabels()
	org, envID, svcID := l["berth.org"], l["berth.env"], l["berth.service"]
	if org == "" || envID == "" || svcID == "" || box == nil {
		return nil
	}
	os := st.Org(org)
	svc, err := os.Service(ctx, svcID)
	if err != nil || svc.Platform != "" {
		return nil
	}
	c := proto.Clone(run).(*agentpb.RunContainer)
	if c.Env == nil {
		c.Env = map[string]string{}
	}
	added := injectEventKey(ctx, os, box, log, svc.ProjectID, envID, c)
	if injectSigning(ctx, os, box, log, svc.ProjectID, envID, c) || added {
		return c
	}
	return nil
}

func injectSigning(ctx context.Context, os store.OrgStore, box Sealer, log *slog.Logger, projectID, envID string, c *agentpb.RunContainer) bool {
	caps, err := os.ProjectCapabilities(ctx, projectID)
	if err != nil {
		return false
	}
	on := map[string]bool{}
	for _, c := range caps {
		on[c] = true
	}
	if !on[core.CapabilityCron] && !on[core.CapabilityQueues] && !on[core.CapabilityAlarms] {
		return false
	}
	sign, err := Get(ctx, box, os, envID, store.SecretSigning)
	if err != nil {
		if log != nil {
			log.Warn("signing secret for a new container", "environment", envID, "err", err)
		}
		return false
	}
	c.Env[store.SecretSigning] = string(sign)
	c.Redact = append(c.Redact, string(sign))
	if _, own := c.Env[store.SecretCron]; on[core.CapabilityCron] && !own {
		if cs, err := Get(ctx, box, os, envID, store.SecretCron); err == nil {
			c.Env[store.SecretCron] = string(cs)
			c.Redact = append(c.Redact, string(cs))
		}
	}
	return true
}
