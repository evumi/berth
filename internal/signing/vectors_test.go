package signing

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"testing"
	"time"
)

// The shared vectors (sdk/testdata/signature-vectors.json) are what every SDK verifier is
// tested against; -update rewrites them from this package.
var update = flag.Bool("update", false, "rewrite sdk/testdata/signature-vectors.json")

const vectorsPath = "../../sdk/testdata/signature-vectors.json"

type vector struct {
	Name       string `json:"name"`
	Secret     string `json:"secret"`
	BodyBase64 string `json:"body_base64"`
	Header     string `json:"header"`
	Now        int64  `json:"now"`
	Valid      bool   `json:"valid"`
	Error      string `json:"error,omitempty"` // missing | malformed | expired | mismatch
}

func buildVectors() []vector {
	secret := "bsk_dGVzdC1zaWduaW5nLXNlY3JldC0wMTIzNDU2Nzg5YWJjZGVm"
	body := []byte(`{"order":42,"note":"héllo"}`)
	bin := []byte{0, 1, 2, 0xff, 0xfe, '\n'}
	t := int64(1761470000)
	sig := Sign([]byte(secret), t, body)
	b64 := base64.StdEncoding.EncodeToString
	h := "t=1761470000,v1=" + sig
	return []vector{
		{Name: "json body", Secret: secret, BodyBase64: b64(body), Header: h, Now: t, Valid: true},
		{Name: "binary body", Secret: secret, BodyBase64: b64(bin), Header: "t=1761470000,v1=" + Sign([]byte(secret), t, bin), Now: t + 10, Valid: true},
		{Name: "empty body", Secret: secret, BodyBase64: "", Header: "t=1761470000,v1=" + Sign([]byte(secret), t, nil), Now: t, Valid: true},
		{Name: "4:59 late", Secret: secret, BodyBase64: b64(body), Header: h, Now: t + 299, Valid: true},
		{Name: "5:01 late", Secret: secret, BodyBase64: b64(body), Header: h, Now: t + 301, Valid: false, Error: "expired"},
		{Name: "from the future", Secret: secret, BodyBase64: b64(body), Header: h, Now: t - 301, Valid: false, Error: "expired"},
		{Name: "rotated: second v1 matches", Secret: secret, BodyBase64: b64(body), Header: "t=1761470000,v1=" + Sign([]byte("old"), t, body) + ",v1=" + sig, Now: t, Valid: true},
		{Name: "body changed", Secret: secret, BodyBase64: b64([]byte(`{"order":43,"note":"héllo"}`)), Header: h, Now: t, Valid: false, Error: "mismatch"},
		{Name: "other secret", Secret: secret + "x", BodyBase64: b64(body), Header: h, Now: t, Valid: false, Error: "mismatch"},
		{Name: "no t", Secret: secret, BodyBase64: b64(body), Header: "v1=" + sig, Now: t, Valid: false, Error: "malformed"},
		{Name: "no v1", Secret: secret, BodyBase64: b64(body), Header: "t=1761470000", Now: t, Valid: false, Error: "malformed"},
		{Name: "empty header", Secret: secret, BodyBase64: b64(body), Header: "", Now: t, Valid: false, Error: "missing"},
		{Name: "spaces and unknown keys", Secret: secret, BodyBase64: b64(body), Header: " t=1761470000 , v0=abc , v1=" + sig, Now: t, Valid: true},
	}
}

func TestVectors(t *testing.T) {
	vs := buildVectors()
	if *update {
		b, _ := json.MarshalIndent(vs, "", "  ")
		if err := os.WriteFile(vectorsPath, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("read vectors (run with -update to create them): %v", err)
	}
	var file []vector
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file) != len(vs) {
		t.Fatalf("the vectors file has %d vectors, the code %d: run with -update", len(file), len(vs))
	}
	for _, v := range file {
		body, _ := base64.StdEncoding.DecodeString(v.BodyBase64)
		err := Verify([]byte(v.Secret), v.Header, body, time.Unix(v.Now, 0), 0)
		if v.Valid != (err == nil) {
			t.Errorf("%s: valid=%v, err=%v", v.Name, v.Valid, err)
		}
		want := map[string]error{"missing": ErrMissing, "malformed": ErrMalformed, "expired": ErrExpired, "mismatch": ErrMismatch}[v.Error]
		if !v.Valid && !errors.Is(err, want) {
			t.Errorf("%s: err %v, want %v", v.Name, err, want)
		}
	}
}

func TestHeaderValueRoundTrip(t *testing.T) {
	s := "8f2c0b1e6a4d4f3c9a7e5b2d1c0f9e8d7c6b5a4f3e2d1c0b9a8f7e6d5c4b3a29"
	now := time.Unix(1761470000, 0)
	h := HeaderValue([]byte(s), now, []byte("x"))
	if h != HeaderAt([]byte(s), now.Unix(), []byte("x")) {
		t.Fatal("HeaderValue and HeaderAt differ")
	}
	if err := Verify([]byte(s), h, []byte("x"), now.Add(time.Minute), 0); err != nil {
		t.Fatal(err)
	}
}
