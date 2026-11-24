package notify

import (
	"strings"
	"testing"
	"time"
)

// Every storage cluster alert says which project (and member node) it is about, in both
// languages and both states, and the test sender knows the kinds.
func TestStorageAlertsRender(t *testing.T) {
	for _, kind := range []string{StorageMemberOffline, StorageNoQuorum, StorageNoLeader, StorageRepairLost, StorageDiskLow, StorageAmplification} {
		if !ValidKind(kind) || !alertKind(kind) {
			t.Fatalf("%s is not a known alert event", kind)
		}
		for _, lang := range []string{"en", "zh"} {
			for _, state := range []string{StateFiring, StateReminder, StateResolved} {
				e, err := sampleEvent("org", kind, state)
				if err != nil {
					t.Fatal(err)
				}
				e.Project, e.Node, e.Window = "shop-store", "tokyo-1", 5*time.Minute
				title, text := Render(lang, e)
				if !strings.Contains(title+text, "shop-store") || title == kind || text == "" {
					t.Errorf("%s %s %s: %q %q", kind, lang, state, title, text)
				}
				if (kind == StorageMemberOffline || kind == StorageDiskLow) && !strings.Contains(title+text, "tokyo-1") {
					t.Errorf("%s %s %s does not name the member's node: %q", kind, lang, state, title)
				}
				if state == StateResolved && lang == "en" && !strings.HasPrefix(title, "Resolved: ") {
					t.Errorf("%s resolved title %q", kind, title)
				}
				if w := widgetFor(lang, e, ""); w.H != "shop-store" || w.E == "" {
					t.Errorf("%s widget %+v", kind, w)
				}
			}
			// A closed incident names what it was about.
			closed := Event{Kind: kind, State: StateClosed, Project: "shop-store", Node: "tokyo-1"}
			if title, _ := Render(lang, closed); !strings.Contains(title, "tokyo-1") && !strings.Contains(title, "shop-store") {
				t.Errorf("%s closed: %q", kind, title)
			}
		}
	}
}
