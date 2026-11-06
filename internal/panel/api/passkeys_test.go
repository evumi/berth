package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
)

// authenticator is a minimal virtual platform authenticator (ES256, "none" attestation, user
// verification) that answers the panel's options like a browser would.
type authenticator struct {
	key    *ecdsa.PrivateKey
	credID []byte
	handle []byte
	rpID   string
	origin string
	count  uint32
}

var b64u = base64.RawURLEncoding

func newAuthenticator(t *testing.T, origin string) *authenticator {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	rand.Read(id)
	return &authenticator{key: k, credID: id, origin: origin}
}

func (a *authenticator) clientData(typ, challenge string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": a.origin, "crossOrigin": false})
	return b
}

func (a *authenticator) authData(rpID string, attested bool) []byte {
	h := sha256.Sum256([]byte(rpID))
	flags := byte(0x01 | 0x04) // UP, UV
	if attested {
		flags |= 0x40
	}
	out := append([]byte{}, h[:]...)
	out = append(out, flags)
	out = binary.BigEndian.AppendUint32(out, a.count)
	if attested {
		out = append(out, make([]byte, 16)...) // AAGUID
		out = binary.BigEndian.AppendUint16(out, uint16(len(a.credID)))
		out = append(out, a.credID...)
		pub := webauthncose.EC2PublicKeyData{
			PublicKeyData: webauthncose.PublicKeyData{KeyType: int64(webauthncose.EllipticKey), Algorithm: int64(webauthncose.AlgES256)},
			Curve:         1, XCoord: a.key.X.FillBytes(make([]byte, 32)), YCoord: a.key.Y.FillBytes(make([]byte, 32)),
		}
		cose, err := webauthncbor.Marshal(pub)
		if err != nil {
			panic(err)
		}
		out = append(out, cose...)
	}
	return out
}

// create answers PublicKeyCredentialCreationOptions ({"publicKey": ...}).
func (a *authenticator) create(t *testing.T, options json.RawMessage) json.RawMessage {
	t.Helper()
	var o struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
			RP        struct {
				ID string `json:"id"`
			} `json:"rp"`
			User struct {
				ID string `json:"id"`
			} `json:"user"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(options, &o); err != nil {
		t.Fatal(err)
	}
	a.rpID = o.PublicKey.RP.ID
	a.handle, _ = b64u.DecodeString(o.PublicKey.User.ID)
	a.count = 1
	att, err := webauthncbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": a.authData(a.rpID, true)})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{
		"id": b64u.EncodeToString(a.credID), "rawId": b64u.EncodeToString(a.credID), "type": "public-key",
		"authenticatorAttachment": "platform", "clientExtensionResults": map[string]any{},
		"response": map[string]any{
			"clientDataJSON":    b64u.EncodeToString(a.clientData("webauthn.create", o.PublicKey.Challenge)),
			"attestationObject": b64u.EncodeToString(att),
			"transports":        []string{"internal", "hybrid"},
		},
	})
	return b
}

// get answers PublicKeyCredentialRequestOptions; count is the signature counter to report.
func (a *authenticator) get(t *testing.T, options json.RawMessage) json.RawMessage {
	t.Helper()
	var o struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(options, &o); err != nil {
		t.Fatal(err)
	}
	a.count++
	cd := a.clientData("webauthn.get", o.PublicKey.Challenge)
	ad := a.authData(a.rpID, false)
	sum := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, ad...), sum[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{
		"id": b64u.EncodeToString(a.credID), "rawId": b64u.EncodeToString(a.credID), "type": "public-key",
		"clientExtensionResults": map[string]any{},
		"response": map[string]any{
			"clientDataJSON":    b64u.EncodeToString(cd),
			"authenticatorData": b64u.EncodeToString(ad),
			"signature":         b64u.EncodeToString(sig),
			"userHandle":        b64u.EncodeToString(a.handle),
		},
	})
	return b
}

type flowResp struct {
	Flow    string          `json:"flow"`
	Options json.RawMessage `json:"options"`
}

// localhostHarness serves the panel as http://localhost:<port>, a valid passkey RP ID.
func localhostHarness(t *testing.T, opts ...harnessOpt) *harness {
	h := newHarness(t, opts...)
	h.srv.URL = strings.Replace(h.srv.URL, "127.0.0.1", "localhost", 1)
	return h
}

func registerPasskey(t *testing.T, c *client, a *authenticator, name string) passkeyView {
	t.Helper()
	var begin flowResp
	c.must(200, "POST", "/account/passkeys/begin", nil, &begin)
	var out passkeyView
	c.must(201, "POST", "/account/passkeys/finish", map[string]any{"flow": begin.Flow, "name": name, "credential": a.create(t, begin.Options)}, &out)
	return out
}

func TestPasskeyRegisterAndSignIn(t *testing.T) {
	h := localhostHarness(t)
	c := setupAdmin(t, h, "pk@example.com", "password-1")
	a := newAuthenticator(t, h.srv.URL)

	p := registerPasskey(t, c, a, "  Laptop  ")
	if p.Name != "Laptop" || p.RPID != "localhost" || len(p.Transports) != 2 {
		t.Fatalf("passkey = %+v", p)
	}
	// The same authenticator cannot be registered twice (excludeCredentials + unique id).
	var again flowResp
	c.must(200, "POST", "/account/passkeys/begin", nil, &again)
	if !strings.Contains(string(again.Options), b64u.EncodeToString(a.credID)) {
		t.Fatal("existing credential not excluded")
	}
	if r := c.do("POST", "/account/passkeys/finish", map[string]any{"flow": again.Flow, "credential": a.create(t, again.Options)}); r.status != 409 {
		t.Fatalf("duplicate: %d %s", r.status, r.body)
	}

	var sec struct {
		Passkeys struct {
			Available bool          `json:"available"`
			RPID      string        `json:"rp_id"`
			Items     []passkeyView `json:"items"`
		} `json:"passkeys"`
	}
	r := c.must(200, "GET", "/account/security", nil, &sec)
	if r.header.Get("Cache-Control") != "no-store" || !sec.Passkeys.Available || sec.Passkeys.RPID != "localhost" || len(sec.Passkeys.Items) != 1 {
		t.Fatalf("security = %+v (%s)", sec, r.header.Get("Cache-Control"))
	}

	// Usernameless sign-in in a fresh browser.
	b := h.client()
	var begin flowResp
	b.must(200, "POST", "/auth/passkey/begin", map[string]any{"conditional": true}, &begin)
	if strings.Contains(string(begin.Options), "allowCredentials") {
		t.Fatal("discoverable login must not list credentials")
	}
	assertion := a.get(t, begin.Options)
	b.must(200, "POST", "/auth/passkey/finish", map[string]any{"flow": begin.Flow, "credential": assertion}, nil)
	var me struct {
		User struct{ Email string } `json:"user"`
	}
	b.must(200, "GET", "/me", nil, &me)
	if me.User.Email != "pk@example.com" {
		t.Fatalf("signed in as %q", me.User.Email)
	}
	// A flow is single use: the same assertion again is refused.
	if r := h.client().do("POST", "/auth/passkey/finish", map[string]any{"flow": begin.Flow, "credential": assertion}); r.status != 404 {
		t.Fatalf("replay: %d %s", r.status, r.body)
	}
	c.must(200, "GET", "/account/security", nil, &sec)
	if sec.Passkeys.Items[0].LastUsedAt == nil {
		t.Fatal("last use not recorded")
	}
	assertAudit(t, h, "user.login")
	assertAudit(t, h, "user.passkey.add")
}

func TestPasskeySignInRejections(t *testing.T) {
	h := localhostHarness(t)
	h.createUser("pk@example.com", "password-1")
	c := h.login("pk@example.com", "password-1")
	a := newAuthenticator(t, h.srv.URL)
	registerPasskey(t, c, a, "Key")

	cases := []struct {
		name   string
		mutate func(a *authenticator)
		want   int
	}{
		{"unknown user handle", func(a *authenticator) { a.handle = []byte("someone-else") }, 401},
		{"other origin", func(a *authenticator) { a.origin = "https://evil.example.com" }, 401},
		{"other rp id", func(a *authenticator) { a.rpID = "evil.example.com" }, 401},
		{"wrong key", func(a *authenticator) { a.key, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }, 401},
		{"counter went backwards", func(a *authenticator) { a.count = 0 }, 401}, // get() reports 1, the stored value
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := *a
			tc.mutate(&cp)
			b := h.client()
			var begin flowResp
			b.must(200, "POST", "/auth/passkey/begin", nil, &begin)
			r := b.do("POST", "/auth/passkey/finish", map[string]any{"flow": begin.Flow, "credential": cp.get(t, begin.Options)})
			if r.status != tc.want {
				t.Fatalf("status %d, want %d: %s", r.status, tc.want, r.body)
			}
			if r := b.do("GET", "/me", nil); r.status != 401 {
				t.Fatalf("signed in after a rejected passkey: %d", r.status)
			}
		})
	}
}

func TestPasskeysUnavailableOnIP(t *testing.T) {
	h := newHarness(t) // http://127.0.0.1:<port>
	h.createUser("ip@example.com", "password-1")
	c := h.login("ip@example.com", "password-1")
	if r := c.do("POST", "/account/passkeys/begin", nil); r.status != 503 {
		t.Fatalf("begin on an IP: %d %s", r.status, r.body)
	}
	if r := h.client().do("POST", "/auth/passkey/begin", nil); r.status != 503 {
		t.Fatalf("login begin on an IP: %d %s", r.status, r.body)
	}
	var m struct {
		Passkeys bool `json:"passkeys"`
	}
	h.client().must(200, "GET", "/auth/methods", nil, &m)
	if m.Passkeys {
		t.Fatal("passkeys offered on an IP address")
	}
}

func TestPasskeyStepUp(t *testing.T) {
	clk := &secClock{t: time.Now().UTC()}
	h := localhostHarness(t, func(d *Deps) { d.Clock = clk.now })
	h.createUser("pk@example.com", "password-1")
	c := h.login("pk@example.com", "password-1")
	a := newAuthenticator(t, h.srv.URL)
	registerPasskey(t, c, a, "Key")
	clk.add(auth11)
	if r := c.do("PUT", "/account/email", map[string]string{"email": "new@example.com"}); r.errCode() != codeReauthRequired {
		t.Fatalf("stale session: %d %s", r.status, r.body)
	}
	var begin flowResp
	c.must(200, "POST", "/account/reauth/passkey/begin", nil, &begin)
	if !strings.Contains(string(begin.Options), b64u.EncodeToString(a.credID)) {
		t.Fatal("step-up must list the user's credentials")
	}
	c.must(200, "POST", "/account/reauth/passkey/finish", map[string]any{"flow": begin.Flow, "credential": a.get(t, begin.Options)}, nil)
	c.must(200, "PUT", "/account/email", map[string]string{"email": "new@example.com"}, nil)

	// Another user's session cannot finish this user's step-up flow.
	h.createUser("other@example.com", "password-2")
	o := h.login("other@example.com", "password-2")
	c.must(200, "POST", "/account/reauth/passkey/begin", nil, &begin)
	if r := o.do("POST", "/account/reauth/passkey/finish", map[string]any{"flow": begin.Flow, "credential": a.get(t, begin.Options)}); r.status != 404 {
		t.Fatalf("cross-user step-up: %d %s", r.status, r.body)
	}
}
