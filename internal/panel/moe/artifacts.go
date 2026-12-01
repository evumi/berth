package moe

import (
	"context"
	"net/http"

	"github.com/evumi/berth/internal/panel/pluginhost"
)

func (m *Manager) stager() pluginhost.ArtifactStager {
	return pluginhost.ArtifactStager{
		Name:       "moe",
		Label:      "JavaScript",
		DataDir:    m.c.DataDir,
		ReleaseURL: m.c.ReleaseURL,
		PublicKey:  m.c.PublicKey,
		HTTP:       m.c.HTTP,
	}
}

func (m *Manager) stage(ctx context.Context, version, arch string) (string, error) {
	return m.stager().Stage(ctx, version, arch)
}

func (m *Manager) Download(w http.ResponseWriter, r *http.Request) {
	m.stager().DownloadHandler(w, r)
}
