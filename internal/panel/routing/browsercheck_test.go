package routing

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestAttackModeSentAndEnforced(t *testing.T) {
	for _, tt := range []struct {
		name           string
		profile        *core.AttackModeProfile
		sent, enforces bool
	}{
		{"none", nil, false, false},
		{"nothing on", &core.AttackModeProfile{V2: true}, false, false},
		{"always", &core.AttackModeProfile{Enabled: true}, true, true},
		{"surges", &core.AttackModeProfile{AutoTriggerRPS: 10}, true, true},
		{"by visitor", &core.AttackModeProfile{Adaptive: core.AttackModeAdaptiveOn, V2: true}, true, false},
		{"observing", &core.AttackModeProfile{Adaptive: core.AttackModeAdaptiveObserve, V2: true}, true, false},
	} {
		if sent, enforces := attackModeSent(tt.profile), AttackModeEnforces(tt.profile); sent != tt.sent || enforces != tt.enforces {
			t.Errorf("%s: sent %t, enforces %t", tt.name, sent, enforces)
		}
	}
}
