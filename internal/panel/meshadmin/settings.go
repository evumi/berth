package meshadmin

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/panel/headscale"
)

// Settings are the panel's effective mesh settings. Every part of the panel uses these: there
// is no second place that reads the flags.
type Settings struct {
	Source      string // "flags", "database", "" (no mesh)
	URL         string
	LoginServer string
	APIKey      string
	KeySource   string // "environment", "database", ""
	EnvKey      string
	// Domain and Backend are set for a mesh set up from the page: its name, and the address
	// the panel and the ingress reach Headscale at.
	Domain  string
	Backend string
	// trusted is the SHA-256 of the certificate the panel trusts for Domain besides the
	// system's roots. Every copy shares it: a renewal must reach the clients made before it.
	trusted *atomic.Pointer[string]
}

func (s Settings) trust(sha string) {
	if s.trusted != nil {
		s.trusted.Store(&sha)
	}
}

func (s Settings) trusts(sha string) bool {
	if s.trusted == nil {
		return false
	}
	p := s.trusted.Load()
	return p != nil && *p != "" && *p == sha
}

// Load decides between the flags and what is stored. flagURL is --headscale-url, flagged
// whether any mesh flag or BERTH_HEADSCALE_* variable besides the API key is set, envKey
// BERTH_HEADSCALE_API_KEY.
func Load(ctx context.Context, st Store, seal Sealer, flagURL, flagLogin string, flagged bool, envKey string) (Settings, error) {
	out := Settings{EnvKey: envKey}
	var conf *configRecord
	if err := load(ctx, st, keyConfig, &conf); err != nil {
		return out, err
	}
	switch {
	case flagURL != "":
		out.Source, out.URL, out.LoginServer = "flags", flagURL, flagLogin
		if out.LoginServer == "" {
			out.LoginServer = flagURL
		}
	case flagged:
		out.Source = "flags" // e.g. only a public host: the flags' own checks report it
		return out, nil
	case conf != nil && conf.Domain != "":
		out.Source, out.URL, out.LoginServer = "database", "https://"+conf.Domain, "https://"+conf.Domain
		out.Domain, out.Backend, out.trusted = conf.Domain, net.JoinHostPort("127.0.0.1", headscale.Port), new(atomic.Pointer[string])
		out.trust(conf.Cert)
	default:
		return out, nil
	}
	var rec *keyRecord
	if err := load(ctx, st, keyAPIKey, &rec); err != nil {
		return out, err
	}
	if rec != nil && (envKey == "" || hashKey(envKey) == rec.EnvHash) {
		plain, err := seal.OpenCertKey(apiKeySealID, rec.Cipher, rec.Nonce)
		if err != nil {
			return out, fmt.Errorf("open the stored Headscale API key: %w", err)
		}
		out.APIKey, out.KeySource = string(plain), "database"
		return out, nil
	}
	if envKey != "" {
		out.APIKey, out.KeySource = envKey, "environment"
	}
	return out, nil
}

// HTTPClient is how the panel calls Headscale. One set up from the page is dialed on this
// machine: the panel must not depend on DNS or the ingress to manage the mesh.
func (s Settings) HTTPClient() *http.Client {
	if s.Backend == "" {
		return &http.Client{Timeout: 15 * time.Second}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, s.Backend)
	}
	// Verified below: by the system's roots, or as the very certificate Berth installed there
	// (a private or test CA).
	tr.TLSClientConfig = &tls.Config{ServerName: s.Domain, InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("Headscale sent no certificate")
		}
		leaf := cs.PeerCertificates[0]
		if sum := sha256.Sum256(leaf.Raw); s.trusts(hex.EncodeToString(sum[:])) {
			return nil
		}
		pool := x509.NewCertPool()
		for _, c := range cs.PeerCertificates[1:] {
			pool.AddCert(c)
		}
		_, err := leaf.Verify(x509.VerifyOptions{DNSName: s.Domain, Intermediates: pool})
		return err
	}}
	return &http.Client{Timeout: 15 * time.Second, Transport: tr}
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
