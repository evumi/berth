package maintenance

import (
	"errors"
	"testing"
)

func TestLock(t *testing.T) {
	var l Lock
	release, err := l.Acquire(PanelUpgrade)
	if err != nil || l.Holder() != PanelUpgrade {
		t.Fatalf("%v, held by %q", err, l.Holder())
	}
	var busy *Busy
	if _, err := l.Acquire(Headscale); !errors.As(err, &busy) || busy.Holder != PanelUpgrade {
		t.Fatalf("a second holder: %v", err)
	}
	release()
	if _, err := l.Acquire(Headscale); err != nil {
		t.Fatal(err)
	}
	release() // a late second release must not free the next holder's lock
	if l.Holder() != Headscale {
		t.Fatalf("held by %q", l.Holder())
	}
}

func TestNilLock(t *testing.T) {
	var l *Lock
	release, err := l.Acquire(Agents)
	if err != nil || l.Holder() != "" {
		t.Fatalf("%v, held by %q", err, l.Holder())
	}
	release()
}

func TestBusyNamesTheHolder(t *testing.T) {
	seen := map[string]bool{}
	for _, h := range []string{PanelUpgrade, Agents, PanelMove, Headscale, "other"} {
		msg := (&Busy{Holder: h}).Error()
		if seen[msg] {
			t.Errorf("%s has another holder's message", h)
		}
		seen[msg] = true
	}
}
