package deploy

import (
	"context"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
)

// hub fans deployment updates out to Subscribe callers.
type hub struct {
	mu   sync.Mutex
	subs map[string]map[chan core.DeployUpdate]struct{} // org|deployment
	// onStatus is the StatusHook (P1 GitHub feedback); it must not block.
	onStatus func(orgID, depID string, st core.DeployStatus)
	// onBuildLog receives every (redacted) deployment log chunk (log drains); it must not block.
	onBuildLog func(orgID, depID string, data []byte)
}

func newHub() *hub { return &hub{subs: map[string]map[chan core.DeployUpdate]struct{}{}} }

func hubKey(orgID, depID string) string { return orgID + "|" + depID }

func (h *hub) add(orgID, depID string) (chan core.DeployUpdate, func()) {
	ch := make(chan core.DeployUpdate, 1024)
	k := hubKey(orgID, depID)
	h.mu.Lock()
	if h.subs[k] == nil {
		h.subs[k] = map[chan core.DeployUpdate]struct{}{}
	}
	h.subs[k][ch] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			if _, ok := h.subs[k][ch]; ok {
				delete(h.subs[k], ch)
				close(ch)
				if len(h.subs[k]) == 0 {
					delete(h.subs, k)
				}
			}
			h.mu.Unlock()
		})
	}
}

// publish never blocks: a subscriber that is 1024 updates behind loses build log chunks, but
// status updates are delivered by evicting the oldest queued update.
func (h *hub) publish(orgID, depID string, u core.DeployUpdate) {
	k := hubKey(orgID, depID)
	h.mu.Lock()
	defer h.mu.Unlock()
	if u.Status != "" && h.onStatus != nil {
		h.onStatus(orgID, depID, u.Status)
	}
	if len(u.BuildLog) > 0 && h.onBuildLog != nil {
		h.onBuildLog(orgID, depID, u.BuildLog)
	}
	for ch := range h.subs[k] {
		select {
		case ch <- u:
			continue
		default:
		}
		if u.BuildLog != nil {
			continue
		}
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- u:
		default:
		}
	}
	if u.Status != "" && u.Status.Terminal() {
		for ch := range h.subs[k] {
			close(ch)
		}
		delete(h.subs, k)
	}
}

// Subscribe implements core.DeployNotifier.
func (o *Orchestrator) Subscribe(orgID, deploymentID string) (<-chan core.DeployUpdate, func()) {
	ch, unsub := o.hub.add(orgID, deploymentID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d, err := o.store.Org(orgID).Deployment(ctx, deploymentID)
	if err != nil {
		unsub()
		return ch, func() {}
	}
	if d.Status.Terminal() {
		// Deliver the final status, then close: the stream is over.
		o.hub.mu.Lock()
		if _, ok := o.hub.subs[hubKey(orgID, deploymentID)][ch]; ok {
			select {
			case ch <- core.DeployUpdate{Status: d.Status}:
			default:
			}
		}
		o.hub.mu.Unlock()
		unsub()
		return ch, func() {}
	}
	return ch, unsub
}
