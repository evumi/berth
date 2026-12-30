package headscale

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// capability is the Tailscale capability version /key is asked with: the oldest that
// Headscale 0.29 serves. Without one it answers with no key.
const capability = "113"

// Endpoint is Headscale's own listener as this machine dials it.
type Endpoint struct {
	Scheme     string `json:"scheme"`
	Addr       string `json:"addr"`
	ServerName string `json:"server_name"`
}

// Answer is what Headscale said at its endpoint.
type Answer struct {
	Healthy   bool
	Version   string
	PublicKey string
	// Leaf is the served certificate (nil without TLS).
	Leaf *x509.Certificate
}

// probeHTTP asks for health, version and public key. The certificate is not verified here:
// the connection stays on this machine and carries nothing secret, and the caller compares
// what is served with the certificate file, which also holds for a private CA.
func probeHTTP(ctx context.Context, ep Endpoint) (Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out Answer
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true, TLSClientConfig: &tls.Config{ServerName: ep.ServerName, InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, ep.Addr)
		}}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string, v any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.Scheme+"://"+ep.Addr+path, nil)
		if err != nil {
			return err
		}
		if ep.ServerName != "" {
			req.Host = ep.ServerName
		}
		res, err := hc.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.TLS != nil && len(res.TLS.PeerCertificates) > 0 {
			out.Leaf = res.TLS.PeerCertificates[0]
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if err != nil {
			return err
		}
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("%s answered HTTP %d", path, res.StatusCode)
		}
		if v == nil {
			return nil
		}
		if err := json.Unmarshal(body, v); err != nil {
			return fmt.Errorf("%s did not answer as Headscale does", path)
		}
		return nil
	}
	if err := get("/health", nil); err != nil {
		return out, err
	}
	out.Healthy = true
	var version struct {
		Version string `json:"version"`
	}
	if err := get("/version", &version); err != nil {
		return out, err
	}
	out.Version = version.Version
	var key struct {
		PublicKey string `json:"publicKey"`
	}
	if err := get("/key?v="+capability, &key); err != nil {
		return out, err
	}
	out.PublicKey = key.PublicKey
	return out, nil
}

// Certificate is a certificate file as the panel may see it.
type Certificate struct {
	NotAfter time.Time `json:"not_after"`
	DNSNames []string  `json:"dns_names"`
	Issuer   string    `json:"issuer"`
	SHA256   string    `json:"sha256"`
}

func certInfo(c *x509.Certificate) *Certificate {
	if c == nil {
		return nil
	}
	sum := sha256.Sum256(c.Raw)
	issuer := c.Issuer.CommonName
	if len(c.Issuer.Organization) > 0 {
		issuer = c.Issuer.Organization[0]
	}
	return &Certificate{NotAfter: c.NotAfter.UTC(), DNSNames: c.DNSNames, Issuer: issuer, SHA256: hex.EncodeToString(sum[:])}
}

// parseLeaf reads the first certificate of a PEM file.
func parseLeaf(certPEM []byte) (*x509.Certificate, error) {
	for rest := certPEM; ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			return nil, errors.New("the certificate file holds no certificate")
		}
		if b.Type == "CERTIFICATE" {
			c, err := x509.ParseCertificate(b.Bytes)
			if err != nil {
				return nil, fmt.Errorf("the certificate file is unreadable: %w", err)
			}
			return c, nil
		}
	}
}

// checkPair fails unless the certificate and key belong together and the certificate is valid
// now and for host.
func checkPair(certPEM, keyPEM []byte, host string, now time.Time) (*x509.Certificate, error) {
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return nil, errors.New("the certificate and its private key do not belong together")
	}
	leaf, err := parseLeaf(certPEM)
	if err != nil {
		return nil, err
	}
	if now.After(leaf.NotAfter) || now.Before(leaf.NotBefore) {
		return nil, fmt.Errorf("the certificate is valid from %s to %s, not now", leaf.NotBefore.UTC().Format(time.DateOnly), leaf.NotAfter.UTC().Format(time.DateOnly))
	}
	if host != "" {
		if err := leaf.VerifyHostname(host); err != nil {
			return nil, fmt.Errorf("the certificate is not for %s", host)
		}
	}
	return leaf, nil
}
