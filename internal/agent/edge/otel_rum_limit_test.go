package edge

import (
	"testing"
	"time"
)

// A visitor over its own limit must not use up the site's: otherwise one client silences the
// browser telemetry of every other visitor.
func TestRUMRefusedClientKeepsHostBudget(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	st := newOTelRUMState(func() time.Time { return now })
	for range 10 * rumHostBurst {
		if release, ok := st.allowAndAcquire("app.example.com", "192.0.2.1"); ok {
			release()
		}
	}
	release, ok := st.allowAndAcquire("app.example.com", "198.51.100.1")
	if !ok {
		t.Fatal("another visitor was refused")
	}
	release()
}
