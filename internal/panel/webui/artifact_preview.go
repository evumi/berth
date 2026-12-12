package webui

import "net/http"

// srcdoc would inherit the panel's script hashes. Use a separate, opaque document
// with no network resources instead. A one-use port belongs to this document,
// not to any page the frame might subsequently navigate to.
const artifactPreview = `<!doctype html><html><head><meta charset="utf-8"><title>Berth Studio</title></head>
<body><script>
if (self !== parent && self.origin === 'null') {
  const channel = new MessageChannel();
  channel.port1.onmessage = event => {
    channel.port1.close();
    if (typeof event.data !== 'string') return;
    document.open();
    document.write(event.data);
    document.close();
  };
  parent.postMessage('berth.artifact.ready', location.origin, [channel.port2]);
}
</script></body></html>`

func (h *handler) serveArtifactPreview(w http.ResponseWriter, r *http.Request) {
	h.setSecurityHeaders(w, r, "")
	header := w.Header()
	header.Set("Cache-Control", "no-store")
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("X-Frame-Options", "SAMEORIGIN")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; frame-ancestors 'self'; script-src 'unsafe-inline' data:; style-src 'unsafe-inline' data:; font-src data:; img-src data:; media-src data:; connect-src 'none'; form-action 'none'; base-uri 'none'")
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" && dest != "iframe" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(artifactPreview))
	}
}
