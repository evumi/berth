package gitconn

import (
	"context"
	"errors"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/store"
)

// Notifier sends the token-expiry reminders (notify.Notifier implements it). stage is 14 or 3
// (the reminder) or -1 once the token has expired. It carries names only, never the token.
type Notifier interface {
	GitTokenExpiring(orgID, name, provider, host string, expiresAt time.Time, stage int)
}

// SetNotifier wires the reminder sink; call it before RunExpiry.
func (m *Manager) SetNotifier(n Notifier) {
	m.mu.Lock()
	m.cfg.Notify = n
	m.mu.Unlock()
}

const (
	expiryEvery = 12 * time.Hour
	expiryFirst = time.Minute
	// Reminder stages, in the order they are reached.
	stageNone, stage14, stage3, stageExpired = 0, 14, 3, -1
)

// RunExpiry checks every connection's token shortly after start and then every 12 hours,
// until ctx ends.
func (m *Manager) RunExpiry(ctx context.Context) {
	t := time.NewTimer(expiryFirst)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.CheckExpiry(ctx, time.Now())
			t.Reset(expiryEvery)
		}
	}
}

// CheckExpiry re-validates every connection's token against its instance (the owner may have
// extended or revoked it there) and sends each reminder stage once: within 14 days, within 3
// days, and when it has expired. Connections are read per org through the org-scoped store.
func (m *Manager) CheckExpiry(ctx context.Context, now time.Time) {
	orgs, err := m.cfg.Store.System().ListOrgs(ctx)
	if err != nil {
		m.log.Warn("list organizations for Git token expiry", "err", err)
		return
	}
	for _, o := range orgs {
		os := m.cfg.Store.Org(o.ID)
		conns, err := os.GitConnections(ctx)
		if err != nil {
			m.log.Warn("list Git connections for token expiry", "org", o.ID, "err", err)
			continue
		}
		for i := range conns {
			if ctx.Err() != nil {
				return
			}
			m.checkExpiry(ctx, os, &conns[i], now)
		}
	}
}

func (m *Manager) checkExpiry(ctx context.Context, os store.OrgStore, c *core.GitConnection, now time.Time) {
	m.refreshTokenInfo(ctx, os, c)
	stage := expiryStage(c.TokenExpiresAt, now)
	if stage == stageNone {
		if c.TokenReminder != 0 { // no expiry, or the token was extended past the windows
			m.setReminder(ctx, os, c, 0)
		}
		return
	}
	sent := c.TokenReminder
	if stageRank(stage) <= stageRank(sent) {
		if stageRank(stage) < stageRank(sent) { // extended into an earlier window: remind again from there
			m.setReminder(ctx, os, c, stage)
		}
		return
	}
	// Record first: a failed write then costs a missed reminder, never one every 12 hours.
	if !m.setReminder(ctx, os, c, stage) {
		return
	}
	m.mu.Lock()
	n := m.cfg.Notify
	m.mu.Unlock()
	if n != nil {
		n.GitTokenExpiring(c.OrgID, c.Name, string(c.Provider), c.Host(), c.TokenExpiresAt, stage)
	}
}

// refreshTokenInfo asks the instance about the stored token: it records a refusal (or a
// recovery) and adopts the account and expiry the instance reports now. Network errors and
// other failures leave everything as it was.
func (m *Manager) refreshTokenInfo(ctx context.Context, os store.OrgStore, c *core.GitConnection) {
	cl, err := m.Client(ctx, c)
	if err != nil {
		m.log.Warn("open a Git connection token", "org", c.OrgID, "connection", c.ID, "err", err)
		return
	}
	info, err := cl.Validate(ctx)
	if err != nil {
		if errors.Is(err, gitprovider.ErrUnauthorized) {
			m.noteResult(ctx, os, c, err)
		} else {
			m.log.Info("could not re-validate a Git connection token", "org", c.OrgID, "connection", c.ID, "err", safeErr(err))
		}
		return
	}
	m.noteResult(ctx, os, c, nil)
	account := info.Account
	if account == "" {
		account = c.Account
	}
	if account == c.Account && info.ExpiresAt.Equal(c.TokenExpiresAt) {
		return
	}
	if err := os.SetGitConnectionTokenInfo(ctx, c.ID, account, info.ExpiresAt); err != nil {
		if !errors.Is(err, core.ErrNotFound) {
			m.log.Warn("record Git token info", "org", c.OrgID, "connection", c.ID, "err", err)
		}
		return
	}
	c.Account, c.TokenExpiresAt = account, info.ExpiresAt
}

func (m *Manager) setReminder(ctx context.Context, os store.OrgStore, c *core.GitConnection, stage int) bool {
	if err := os.SetGitConnectionReminder(ctx, c.ID, stage); err != nil {
		if !errors.Is(err, core.ErrNotFound) {
			m.log.Warn("record Git token reminder", "org", c.OrgID, "connection", c.ID, "err", err)
		}
		return false
	}
	c.TokenReminder = stage
	return true
}

// expiryStage is the reminder stage that applies to a token expiring at exp.
func expiryStage(exp, now time.Time) int {
	if exp.IsZero() {
		return stageNone
	}
	left := exp.Sub(now)
	switch {
	case left <= 0:
		return stageExpired
	case left <= 3*24*time.Hour:
		return stage3
	case left <= 14*24*time.Hour:
		return stage14
	}
	return stageNone
}

// stageRank orders the stages by urgency: none < 14 < 3 < expired.
func stageRank(stage int) int {
	switch stage {
	case stage14:
		return 1
	case stage3:
		return 2
	case stageExpired:
		return 3
	}
	return 0
}
