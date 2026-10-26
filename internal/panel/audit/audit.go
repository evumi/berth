// Package audit writes org audit entries. Entries never contain secret values: callers pass
// identifiers and key names only, and Record drops meta fields whose names suggest a secret.
package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Writer is the part of store.OrgStore that Record needs.
type Writer interface {
	Audit(ctx context.Context, e *core.AuditEntry) error
}

var _ Writer = store.OrgStore(nil)

// secretish meta keys are dropped defensively; a value should never get this far.
var secretish = []string{"value", "password", "secret", "token", "private", "ciphertext", "credential"}

// Record writes one entry. target is "type:id". meta may be nil.
func Record(ctx context.Context, w Writer, actorID, action, target string, meta map[string]any) error {
	e := &core.AuditEntry{ActorID: actorID, Action: action, Target: target, At: time.Now().UTC()}
	if len(meta) > 0 {
		clean := make(map[string]any, len(meta))
		for k, v := range meta {
			if isSecretish(k) {
				continue
			}
			clean[k] = v
		}
		if len(clean) > 0 {
			b, err := json.Marshal(clean)
			if err != nil {
				return fmt.Errorf("audit meta: %w", err)
			}
			e.Meta = string(b)
		}
	}
	return w.Audit(ctx, e)
}

func isSecretish(k string) bool {
	k = strings.ToLower(k)
	for _, s := range secretish {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

// Target formats a "type:id" target.
func Target(kind, id string) string { return kind + ":" + id }
