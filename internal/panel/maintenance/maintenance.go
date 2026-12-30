// Package maintenance keeps work that restarts platform parts from overlapping: a panel
// upgrade, an agent rollout, a panel move's switch and an operation on the mesh's Headscale
// each make the others fail or misjudge what they see.
//
// One panel process runs them all, so the lock is in memory. What survives a restart of the
// panel is taken again by its owner when it resumes (meshadmin), or is over (an upgrade).
package maintenance

import "sync"

// Holders.
const (
	PanelUpgrade = "panel_upgrade"
	Agents       = "agents"
	PanelMove    = "panel_move"
	Headscale    = "headscale"
)

// Busy is why the lock was refused.
type Busy struct{ Holder string }

func (b *Busy) Error() string {
	switch b.Holder {
	case PanelUpgrade:
		return "a panel upgrade is running; try again when it has finished"
	case Agents:
		return "agents are being updated; try again when they have finished"
	case PanelMove:
		return "the panel is being moved; try again when the move has finished"
	case Headscale:
		return "an operation on Headscale is running; try again when it has finished"
	}
	return "platform maintenance is running; try again when it has finished"
}

// Lock is held by one kind of work at a time. A nil *Lock never refuses.
type Lock struct {
	mu     sync.Mutex
	holder string
}

// Acquire takes the lock or returns a *Busy. release may be called more than once.
func (l *Lock) Acquire(holder string) (release func(), err error) {
	if l == nil {
		return func() {}, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.holder != "" {
		return nil, &Busy{Holder: l.holder}
	}
	l.holder = holder
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.holder = ""
			l.mu.Unlock()
		})
	}, nil
}

// Holder is who holds it now ("": nobody).
func (l *Lock) Holder() string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.holder
}
