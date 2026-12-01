package otel

import (
	"context"
	"net/http"

	"github.com/evumi/berth/internal/panel/pluginhost"
)

func (m *Manager) stager() pluginhost.ArtifactStager {
	return pluginhost.ArtifactStager{
		Name:       "otel",
		Label:      "OTel",
		DataDir:    m.cfg.DataDir,
		BundledDir: m.cfg.BundledDir,
		ReleaseURL: m.cfg.ReleaseURL,
		PublicKey:  m.cfg.PublicKey,
		HTTP:       m.cfg.HTTP,
	}
}

// stage verifies and caches berth-otel-linux-<arch> under <DataDir>/plugins/otel/<version>/,
// preferring a bundled binary in <DataDir>/plugins/bundled/<version>/ when present.
func (m *Manager) stage(ctx context.Context, version, arch string) (string, error) {
	return m.stager().Stage(ctx, version, arch)
}

// Download serves cached, verified berth-otel binaries at /downloads/otel/<version>/<binary>.
func (m *Manager) Download(w http.ResponseWriter, r *http.Request) {
	m.stager().DownloadHandler(w, r)
}
