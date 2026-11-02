package moe

import (
	"context"

	"github.com/evumi/berth/internal/moehooks"
	"github.com/evumi/berth/internal/panel/notify"
)

// Template snapshots the selected version and renders once before channel secret
// decryption. The notifier reuses these strings across all delivery retries.
func (m *Manager) Template(ctx context.Context, e notify.Event, lang, title, message string) (string, string) {
	os := m.c.Store.Org(e.OrgID)
	v, _, err := m.Binding(ctx, os, "", "notification")
	if err != nil || v == nil {
		return title, message
	}
	out, err := (moehooks.Runner{Execute: m.Execute}).Notify(ctx, v.Source, moehooks.NotificationInput{Event: e.Kind, Language: lang, Project: e.Project, Service: e.Service, Environment: e.Environment, DeploymentID: e.DeploymentID, DefaultTitle: title, DefaultMessage: message})
	if err != nil {
		return title, message
	}
	return out.Title, out.Message
}
