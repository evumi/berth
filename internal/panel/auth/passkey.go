package auth

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/evumi/berth/internal/panel/store"
)

// RelyingParty is the WebAuthn relying party for one request: the RP ID (a hostname) and
// the browser origins accepted for it.
type RelyingParty struct {
	ID      string
	Origins []string
}

// PasskeyRP derives the relying party from the request's Host. Passkeys are scoped to a
// hostname, so only the panel's own names qualify: a configured panel host (the --panel-url
// host, the active or pending panel domain) with its configured origin, or a loopback name
// ("localhost", "*.localhost") for local development over plain http. Browsers refuse IP
// addresses as RP IDs, so a panel reached at http://127.0.0.1 has no passkeys (ok=false);
// open it as http://localhost instead.
func PasskeyRP(requestHost string, panelHosts, panelOrigins []string) (RelyingParty, bool) {
	name, port := splitHostPort(requestHost)
	if name == "" {
		return RelyingParty{}, false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return RelyingParty{}, false
	}
	if name == "localhost" || strings.HasSuffix(name, ".localhost") {
		hp := name
		if port != "" {
			hp = net.JoinHostPort(name, port)
		}
		return RelyingParty{ID: name, Origins: []string{"http://" + hp, "https://" + hp}}, true
	}
	for _, h := range panelHosts {
		if !strings.EqualFold(strings.TrimSuffix(h, "."), name) {
			continue
		}
		var origins []string
		for _, o := range panelOrigins {
			u, err := url.Parse(o)
			if err == nil && strings.EqualFold(u.Hostname(), name) {
				origins = append(origins, strings.ToLower(u.Scheme+"://"+u.Host))
			}
		}
		if len(origins) == 0 {
			origins = []string{"https://" + name}
		}
		return RelyingParty{ID: name, Origins: origins}, true
	}
	return RelyingParty{}, false
}

func splitHostPort(h string) (string, string) {
	h = strings.TrimSpace(h)
	if n, p, err := net.SplitHostPort(h); err == nil {
		return strings.ToLower(strings.TrimSuffix(n, ".")), p
	}
	return strings.ToLower(strings.TrimSuffix(strings.Trim(h, "[]"), ".")), ""
}

// WebAuthn builds the library's relying party. Passkeys replace the password, so the
// authenticator must verify the user (PIN or biometrics) and keep a discoverable credential.
func (rp RelyingParty) WebAuthn() (*webauthn.WebAuthn, error) {
	return webauthn.New(&webauthn.Config{
		RPID:          rp.ID,
		RPDisplayName: "Berth",
		RPOrigins:     rp.Origins,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification:   protocol.VerificationRequired,
		},
		AttestationPreference: protocol.PreferNoAttestation,
	})
}

// NewWebAuthnHandle is a fresh random user handle (64 bytes, as the spec recommends). It is
// never derived from the user id or email: authenticators may expose it.
func NewWebAuthnHandle() []byte {
	b := make([]byte, 64)
	if _, err := rand.Read(b); err != nil {
		panic("auth: crypto/rand failed: " + err.Error())
	}
	return b
}

// PasskeyUser adapts a Berth user and their stored passkeys to webauthn.User.
type PasskeyUser struct {
	Handle      []byte
	Email       string
	DisplayName string
	Passkeys    []store.Passkey
	creds       []webauthn.Credential
}

// NewPasskeyUser decodes the stored credential records.
func NewPasskeyUser(handle []byte, email, name string, keys []store.Passkey) (*PasskeyUser, error) {
	u := &PasskeyUser{Handle: handle, Email: email, DisplayName: name, Passkeys: keys}
	for _, k := range keys {
		var c webauthn.Credential
		if err := json.Unmarshal(k.Credential, &c); err != nil {
			return nil, fmt.Errorf("passkey %s: %w", k.ID, err)
		}
		u.creds = append(u.creds, c)
	}
	return u, nil
}

func (u *PasskeyUser) WebAuthnID() []byte                         { return u.Handle }
func (u *PasskeyUser) WebAuthnName() string                       { return u.Email }
func (u *PasskeyUser) WebAuthnDisplayName() string                { return u.DisplayName }
func (u *PasskeyUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

// Descriptors are the user's credentials for excludeCredentials / allowCredentials.
func (u *PasskeyUser) Descriptors() []protocol.CredentialDescriptor {
	out := make([]protocol.CredentialDescriptor, 0, len(u.creds))
	for _, c := range u.creds {
		out = append(out, c.Descriptor())
	}
	return out
}

// Stored finds the stored passkey of a credential id.
func (u *PasskeyUser) Stored(credentialID []byte) *store.Passkey {
	for i := range u.Passkeys {
		if string(u.Passkeys[i].CredentialID) == string(credentialID) {
			return &u.Passkeys[i]
		}
	}
	return nil
}

// PasskeyRecord turns a verified credential into its stored form.
func PasskeyRecord(c *webauthn.Credential) (cred []byte, transports []string, err error) {
	cred, err = json.Marshal(c)
	for _, t := range c.Transport {
		transports = append(transports, string(t))
	}
	return cred, transports, err
}
