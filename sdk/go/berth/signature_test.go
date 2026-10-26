package berth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type vector struct {
	Name       string `json:"name"`
	Secret     string `json:"secret"`
	BodyBase64 string `json:"body_base64"`
	Header     string `json:"header"`
	Now        int64  `json:"now"`
	Valid      bool   `json:"valid"`
	Error      string `json:"error"`
}

func loadVectors(t *testing.T) []vector {
	t.Helper()
	data, err := os.ReadFile("../../testdata/signature-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vs []vector
	if err := json.Unmarshal(data, &vs); err != nil {
		t.Fatal(err)
	}
	if len(vs) == 0 {
		t.Fatal("no vectors")
	}
	return vs
}

func TestVerifySignatureVectors(t *testing.T) {
	want := map[string]error{
		"missing":   ErrSignatureMissing,
		"malformed": ErrSignatureMalformed,
		"expired":   ErrSignatureExpired,
		"mismatch":  ErrSignatureMismatch,
	}
	for _, v := range loadVectors(t) {
		t.Run(v.Name, func(t *testing.T) {
			body, err := base64.StdEncoding.DecodeString(v.BodyBase64)
			if err != nil {
				t.Fatal(err)
			}
			err = VerifySignatureAt(v.Secret, v.Header, body, time.Unix(v.Now, 0))
			if v.Valid {
				if err != nil {
					t.Fatalf("want valid, got %v", err)
				}
				return
			}
			w, ok := want[v.Error]
			if !ok {
				t.Fatalf("unknown error kind %q", v.Error)
			}
			if !errors.Is(err, w) {
				t.Fatalf("want %v, got %v", w, err)
			}
		})
	}
}

func TestVerifySignatureExtra(t *testing.T) {
	secret := "bsk_x"
	body := []byte(`{"a":1}`)
	now := time.Unix(1761470000, 0)
	sig := Sign(secret, 1761470000, body)
	cases := []struct {
		header string
		want   error
	}{
		{"t=1761470000,v1=" + sig, nil},
		{"t=1761470000,v1=" + strings.ToUpper(sig), nil}, // hex compared lower-cased
		{"t=1761470000,v1=" + sig + ",", ErrSignatureMalformed},
		{"t=1761470000,t=1761470000,v1=" + sig, ErrSignatureMalformed},
		{"t=abc,v1=" + sig, ErrSignatureMalformed},
		{"T=1761470000,v1=" + sig, ErrSignatureMalformed}, // keys are case-sensitive
		{"t=1761470000,V1=" + sig, ErrSignatureMalformed},
		{"t=1761470000,v1", ErrSignatureMalformed},
		{"   ", ErrSignatureMissing},
		{"t=1761470300,v1=" + sig, ErrSignatureMismatch}, // t is part of the signed payload
	}
	for i, c := range cases {
		if err := VerifySignatureAt(secret, c.header, body, now); err != c.want {
			t.Errorf("case %d %q: want %v, got %v", i, c.header, c.want, err)
		}
	}
	// Zero now means time.Now().
	if err := VerifySignatureAt(secret, SignatureHeaderValue(secret, time.Now(), body), body, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if !VerifySignature(secret, SignatureHeaderValue(secret, time.Now(), body), body) {
		t.Fatal("VerifySignature: want true")
	}
	if VerifySignature(secret, SignatureHeaderValue(secret, time.Now().Add(-6*time.Minute), body), body) {
		t.Fatal("VerifySignature: want false for an old signature")
	}
}

func TestMiddleware(t *testing.T) {
	const secret = "bsk_test"
	var got []byte
	h := SignatureMiddleware(secret, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(204)
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()

	body := `{"order":42}`
	send := func(sig string, b string) int {
		req, _ := http.NewRequest("POST", srv.URL+"/jobs", strings.NewReader(b))
		if sig != "" {
			req.Header.Set(SignatureHeader, sig)
		}
		req.Header.Set("Berth-Message-Id", "msg_1")
		req.Header.Set("Berth-Attempt", "3")
		req.Header.Set("Berth-Source", "alarm")
		req.Header.Set("Berth-Queue", "emails")
		req.Header.Set("Berth-Alarm-Key", "user:1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if s := send(SignatureHeaderValue(secret, time.Now(), []byte(body)), body); s != 204 {
		t.Fatalf("status %d", s)
	}
	if string(got) != body {
		t.Fatalf("handler got body %q", got)
	}
	got = nil
	if s := send(SignatureHeaderValue(secret, time.Now(), []byte(body)), body+" "); s != 401 {
		t.Fatalf("tampered body: status %d", s)
	}
	if s := send("", body); s != 401 {
		t.Fatalf("no signature: status %d", s)
	}
	if s := send(SignatureHeaderValue("bsk_other", time.Now(), []byte(body)), body); s != 401 {
		t.Fatalf("other secret: status %d", s)
	}
	if s := send(SignatureHeaderValue(secret, time.Now().Add(-10*time.Minute), []byte(body)), body); s != 401 {
		t.Fatalf("old signature: status %d", s)
	}
	if got != nil {
		t.Fatal("handler ran for a rejected request")
	}
	big := strings.Repeat("x", MaxDeliveryBody+1)
	if s := send(SignatureHeaderValue(secret, time.Now(), []byte(big)), big); s != 413 {
		t.Fatalf("big body: status %d", s)
	}
}

func TestMiddlewareSecretFromEnv(t *testing.T) {
	t.Setenv("BERTH_SIGNING_SECRET", "bsk_env")
	h := SignatureMiddleware("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	req := httptest.NewRequest("POST", "/", strings.NewReader("hi"))
	req.Header.Set(SignatureHeader, SignatureHeaderValue("bsk_env", time.Now(), []byte("hi")))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}

	t.Setenv("BERTH_SIGNING_SECRET", "")
	h = SignatureMiddleware("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/", strings.NewReader("hi")))
	if rec.Code != 401 {
		t.Fatalf("no secret: status %d", rec.Code)
	}
}
