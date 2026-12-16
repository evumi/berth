package routing

import (
	"bytes"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// encodeDocumentFast serializes doc into Traefik dynamic-config YAML matching yaml.v3's
// 2-space block formatting while avoiding yaml.v3's reflection and emitter allocation overhead.
// Any string that is not guaranteed to be a plain YAML 1.2 scalar falls back to yaml.Marshal.
func encodeDocumentFast(d doc) ([]byte, error) {
	est := 1024 + len(d.HTTP.Routers)*220 + len(d.HTTP.Middlewares)*140 + len(d.HTTP.Services)*200
	if d.TLS != nil {
		est += len(d.TLS.Certificates) * 96
	}
	w := yamlWriter{buf: make([]byte, 0, est)}
	w.writeString("http:\n")
	w.writeRouters(d.HTTP.Routers)
	w.writeMiddlewares(d.HTTP.Middlewares)
	w.writeServices(d.HTTP.Services)
	if len(d.HTTP.ServersTransports) > 0 {
		w.writeString("  serversTransports:\n")
		for _, k := range sortedKeys(d.HTTP.ServersTransports) {
			t := d.HTTP.ServersTransports[k]
			w.writeMapKey(4, k)
			if t.MaxIdleConnsPerHost != 0 {
				w.writeIntField(6, "maxIdleConnsPerHost", t.MaxIdleConnsPerHost)
			}
			w.writeString("      forwardingTimeouts:\n")
			w.writeScalarField(8, "dialTimeout", t.ForwardingTimeouts.DialTimeout)
			if t.ForwardingTimeouts.IdleConnTimeout != "" {
				w.writeScalarField(8, "idleConnTimeout", t.ForwardingTimeouts.IdleConnTimeout)
			}
		}
	}
	if d.TCP != nil {
		w.writeString("tcp:\n")
		w.writeTCPRouters(d.TCP.Routers)
		w.writeTCPServices(d.TCP.Services)
	}
	if d.TLS != nil {
		w.writeString("tls:\n")
		if len(d.TLS.Certificates) == 0 {
			w.writeString("  certificates: []\n")
		} else {
			w.writeString("  certificates:\n")
			for _, c := range d.TLS.Certificates {
				w.writeString("    - certFile: ")
				w.writeScalar(6, c.CertFile)
				w.writeByte('\n')
				w.writeScalarField(6, "keyFile", c.KeyFile)
			}
		}
	}
	if w.err != nil {
		return nil, w.err
	}
	return w.buf, nil
}

type yamlWriter struct {
	buf []byte
	err error
}

func (w *yamlWriter) writeByte(b byte)     { w.buf = append(w.buf, b) }
func (w *yamlWriter) writeString(s string) { w.buf = append(w.buf, s...) }
func (w *yamlWriter) writeIndent(n int) {
	const spaces = "                "
	for n > len(spaces) {
		w.buf = append(w.buf, spaces...)
		n -= len(spaces)
	}
	w.buf = append(w.buf, spaces[:n]...)
}

func (w *yamlWriter) writeMapKey(indent int, k string) {
	w.writeIndent(indent)
	w.writeKeyScalar(indent, k)
	w.writeString(":\n")
}

func (w *yamlWriter) writeKeyScalar(indent int, k string) {
	if strings.ContainsAny(k, "\n\r") {
		// YAML map keys must never be emitted as block literals (|-): encode inline double-quoted.
		w.writeDoubleQuotedYAML(k)
		return
	}
	w.writeScalar(indent, k)
}

func (w *yamlWriter) writeDoubleQuotedYAML(s string) {
	var sb bytes.Buffer
	enc := yaml.NewEncoder(&sb)
	enc.SetIndent(2)
	err := enc.Encode(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Style: yaml.DoubleQuotedStyle, Value: s})
	if cerr := enc.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		if w.err == nil {
			w.err = err
		}
		return
	}
	w.buf = append(w.buf, bytes.TrimSuffix(sb.Bytes(), []byte{'\n'})...)
}

func (w *yamlWriter) writeScalarField(indent int, key, val string) {
	w.writeIndent(indent)
	w.writeString(key)
	w.writeString(": ")
	w.writeScalar(indent, val)
	w.writeByte('\n')
}

func (w *yamlWriter) writeIntField(indent int, key string, val int) {
	w.writeIndent(indent)
	w.writeString(key)
	w.writeString(": ")
	w.buf = strconv.AppendInt(w.buf, int64(val), 10)
	w.writeByte('\n')
}

func (w *yamlWriter) writeBoolField(indent int, key string, val bool) {
	w.writeIndent(indent)
	w.writeString(key)
	if val {
		w.writeString(": true\n")
	} else {
		w.writeString(": false\n")
	}
}

func (w *yamlWriter) writeStringSlice(indent int, key string, vals []string) {
	w.writeIndent(indent)
	w.writeString(key)
	if len(vals) == 0 {
		w.writeString(": []\n")
		return
	}
	w.writeString(":\n")
	for _, v := range vals {
		w.writeIndent(indent + 2)
		w.writeString("- ")
		w.writeScalar(indent+2, v)
		w.writeByte('\n')
	}
}

func (w *yamlWriter) writeStringMap(indent int, key string, m map[string]string) {
	w.writeIndent(indent)
	w.writeString(key)
	if len(m) == 0 {
		w.writeString(": {}\n")
		return
	}
	w.writeString(":\n")
	for _, k := range sortedKeys(m) {
		w.writeIndent(indent + 2)
		w.writeKeyScalar(indent+2, k)
		w.writeString(": ")
		w.writeScalar(indent+2, m[k])
		w.writeByte('\n')
	}
}

func (w *yamlWriter) writeScalar(indent int, s string) {
	if s == "" {
		w.writeString(`""`)
		return
	}
	if isSafePlainYAML(s) {
		w.writeString(s)
		return
	}
	if isAllASCIIDigits(s) || s == "<<" {
		w.writeByte('"')
		w.writeString(s)
		w.writeByte('"')
		return
	}
	// Exact fallback to yaml.v3 (2-space indent) for any non-plain scalar.
	var sb bytes.Buffer
	enc := yaml.NewEncoder(&sb)
	enc.SetIndent(2)
	err := enc.Encode(s)
	if cerr := enc.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		if w.err == nil {
			w.err = err
		}
		return
	}
	b := bytes.TrimSuffix(sb.Bytes(), []byte{'\n'})
	if !bytes.ContainsRune(b, '\n') {
		w.buf = append(w.buf, b...)
		return
	}
	lines := bytes.Split(b, []byte{'\n'})
	w.buf = append(w.buf, lines[0]...)
	for _, line := range lines[1:] {
		w.writeByte('\n')
		if len(line) > 0 {
			w.writeIndent(indent)
			w.buf = append(w.buf, line...)
		}
	}
}

func isAllASCIIDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isSafePlainYAML reports whether yaml.v3 always emits s as an unquoted plain block scalar.
// Conservative: returns false for any borderline case so yaml.Marshal handles it identically.
func isSafePlainYAML(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	first := s[0]
	last := s[n-1]
	// Leading/trailing whitespace or trailing ':' requires quoting in YAML.
	if first <= ' ' || last <= ' ' || last == ':' {
		return false
	}
	switch first {
	case '-', '?', ':', ',', '[', ']', '{', '}', '#', '&', '*', '!', '|', '>', '\'', '"', '%', '@', '`', '+', '.':
		return false
	}
	// Numbers and sexagesimal/timestamp-like values starting with a digit are only plain-safe
	// here when they are short Go durations like "10s", "100ms", "3s".
	if first >= '0' && first <= '9' {
		return isPlainDuration(s)
	}
	for i := 0; i < n; i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f {
			return false
		}
		if c == ':' && i+1 < n && (s[i+1] == ' ' || s[i+1] == '\t') {
			return false
		}
		if c == '#' && i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
			return false
		}
	}
	// YAML 1.1/1.2 boolean, null, and merge-key literals.
	if n <= 5 {
		switch strings.ToLower(s) {
		case "y", "n", "yes", "no", "on", "off", "true", "false", "null", "~", "<<":
			return false
		}
	}
	return true
}

func isPlainDuration(s string) bool {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 || i == len(s) {
		return false
	}
	switch s[i:] {
	case "ns", "us", "ms", "s", "m", "h":
		return true
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (w *yamlWriter) writeRouters(m map[string]router) {
	if len(m) == 0 {
		w.writeString("  routers: {}\n")
		return
	}
	w.writeString("  routers:\n")
	for _, k := range sortedKeys(m) {
		r := m[k]
		w.writeMapKey(4, k)
		w.writeStringSlice(6, "entryPoints", r.EntryPoints)
		w.writeScalarField(6, "rule", r.Rule)
		if r.Priority != 0 {
			w.writeIntField(6, "priority", r.Priority)
		}
		if len(r.Middlewares) > 0 {
			w.writeStringSlice(6, "middlewares", r.Middlewares)
		}
		w.writeScalarField(6, "service", r.Service)
		if r.TLS != nil {
			w.writeString("      tls: {}\n")
		}
	}
}

func (w *yamlWriter) writeMiddlewares(m map[string]middleware) {
	if len(m) == 0 {
		w.writeString("  middlewares: {}\n")
		return
	}
	w.writeString("  middlewares:\n")
	for _, k := range sortedKeys(m) {
		mw := m[k]
		if mw.RedirectScheme == nil && mw.Headers == nil && mw.ReplacePath == nil && mw.Errors == nil && mw.Retry == nil && mw.Compress == nil {
			w.writeIndent(4)
			w.writeKeyScalar(4, k)
			w.writeString(": {}\n")
			continue
		}
		w.writeMapKey(4, k)
		if mw.RedirectScheme != nil {
			w.writeString("      redirectScheme:\n")
			w.writeScalarField(8, "scheme", mw.RedirectScheme.Scheme)
			w.writeBoolField(8, "permanent", mw.RedirectScheme.Permanent)
		}
		if mw.Headers != nil {
			w.writeString("      headers:\n")
			w.writeStringMap(8, "customResponseHeaders", mw.Headers.CustomResponseHeaders)
		}
		if mw.ReplacePath != nil {
			w.writeString("      replacePath:\n")
			w.writeScalarField(8, "path", mw.ReplacePath.Path)
		}
		if mw.Errors != nil {
			w.writeString("      errors:\n")
			w.writeStringSlice(8, "status", mw.Errors.Status)
			w.writeScalarField(8, "service", mw.Errors.Service)
			w.writeScalarField(8, "query", mw.Errors.Query)
		}
		if mw.Retry != nil {
			w.writeString("      retry:\n")
			w.writeIntField(8, "attempts", mw.Retry.Attempts)
			w.writeScalarField(8, "initialInterval", mw.Retry.InitialInterval)
		}
		if mw.Compress != nil {
			w.writeString("      compress:\n")
			w.writeStringSlice(8, "encodings", mw.Compress.Encodings)
			w.writeIntField(8, "minResponseBodyBytes", mw.Compress.MinResponseBodyBytes)
			if len(mw.Compress.ExcludedContentTypes) > 0 {
				w.writeStringSlice(8, "excludedContentTypes", mw.Compress.ExcludedContentTypes)
			}
		}
	}
}

func (w *yamlWriter) writeServices(m map[string]service) {
	if len(m) == 0 {
		w.writeString("  services: {}\n")
		return
	}
	w.writeString("  services:\n")
	for _, k := range sortedKeys(m) {
		svc := m[k]
		if svc.LoadBalancer == nil && svc.Weighted == nil && svc.Failover == nil {
			w.writeIndent(4)
			w.writeKeyScalar(4, k)
			w.writeString(": {}\n")
			continue
		}
		w.writeMapKey(4, k)
		if lb := svc.LoadBalancer; lb != nil {
			w.writeString("      loadBalancer:\n")
			if len(lb.Servers) == 0 {
				w.writeString("        servers: []\n")
			} else {
				w.writeString("        servers:\n")
				for _, srv := range lb.Servers {
					w.writeString("          - url: ")
					w.writeScalar(12, srv.URL)
					w.writeByte('\n')
				}
			}
			w.writeBoolField(8, "passHostHeader", lb.PassHostHeader)
			if hc := lb.HealthCheck; hc != nil {
				w.writeString("        healthCheck:\n")
				if hc.Mode != "" {
					w.writeScalarField(10, "mode", hc.Mode)
				}
				w.writeScalarField(10, "path", hc.Path)
				w.writeScalarField(10, "interval", hc.Interval)
				w.writeScalarField(10, "timeout", hc.Timeout)
				if hc.Hostname != "" {
					w.writeScalarField(10, "hostname", hc.Hostname)
				}
				if hc.FollowRedirects != nil {
					w.writeBoolField(10, "followRedirects", *hc.FollowRedirects)
				}
				if len(hc.Headers) > 0 {
					w.writeStringMap(10, "headers", hc.Headers)
				}
			}
			if lb.ServersTransport != "" {
				w.writeScalarField(8, "serversTransport", lb.ServersTransport)
			}
		}
		if wt := svc.Weighted; wt != nil {
			w.writeString("      weighted:\n")
			if len(wt.Services) == 0 {
				w.writeString("        services: []\n")
			} else {
				w.writeString("        services:\n")
				for _, ref := range wt.Services {
					w.writeString("          - name: ")
					w.writeScalar(12, ref.Name)
					w.writeByte('\n')
					w.writeIntField(12, "weight", ref.Weight)
				}
			}
			if wt.HealthCheck != nil {
				w.writeString("        healthCheck: {}\n")
			}
		}
		if fo := svc.Failover; fo != nil {
			w.writeString("      failover:\n")
			w.writeScalarField(8, "service", fo.Service)
			w.writeScalarField(8, "fallback", fo.Fallback)
			if fo.HealthCheck != nil {
				w.writeString("        healthCheck: {}\n")
			}
		}
	}
}

func (w *yamlWriter) writeTCPRouters(m map[string]tcpRouter) {
	if len(m) == 0 {
		w.writeString("  routers: {}\n")
		return
	}
	w.writeString("  routers:\n")
	for _, k := range sortedKeys(m) {
		r := m[k]
		w.writeMapKey(4, k)
		w.writeStringSlice(6, "entryPoints", r.EntryPoints)
		w.writeScalarField(6, "rule", r.Rule)
		w.writeScalarField(6, "service", r.Service)
		w.writeString("      tls:\n")
		w.writeBoolField(8, "passthrough", r.TLS.Passthrough)
	}
}

func (w *yamlWriter) writeTCPServices(m map[string]tcpService) {
	if len(m) == 0 {
		w.writeString("  services: {}\n")
		return
	}
	w.writeString("  services:\n")
	for _, k := range sortedKeys(m) {
		s := m[k]
		w.writeMapKey(4, k)
		w.writeString("      loadBalancer:\n")
		if len(s.LoadBalancer.Servers) == 0 {
			w.writeString("        servers: []\n")
		} else {
			w.writeString("        servers:\n")
			for _, srv := range s.LoadBalancer.Servers {
				w.writeString("          - address: ")
				w.writeScalar(12, srv.Address)
				w.writeByte('\n')
			}
		}
	}
}
