package mailer

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestResendDeliveryAndRedactedFailures(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.New(make([]byte, 32), db.System())
	if err != nil {
		t.Fatal(err)
	}
	s := New(db, box)
	ctx := context.Background()
	key := "re_unit_test_secret"
	if _, err := s.Save(ctx, Input{Enabled: true, Provider: "resend", From: "Berth <sender@example.com>", ReplyTo: "reply@example.com", APIKey: &key}); err != nil {
		t.Fatal(err)
	}
	status := 200
	calls := 0
	s.Client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://api.resend.com/emails" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Fatal("wrong Resend request")
		}
		var p struct {
			From    string   `json:"from"`
			To      []string `json:"to"`
			Text    string   `json:"text"`
			ReplyTo string   `json:"reply_to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Fatal(err)
		}
		if p.From != "Berth <sender@example.com>" || len(p.To) != 1 || p.To[0] != "recipient@example.com" || p.Text != "private body" || p.ReplyTo != "reply@example.com" {
			t.Fatalf("wrong payload %+v", p)
		}
		body := `{"id":"test-message"}`
		if status != 200 {
			body = key + " private body"
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	if err := s.Send(ctx, "recipient@example.com", "Test", "private body"); err != nil {
		t.Fatal(err)
	}
	status = 401
	err = s.Send(ctx, "recipient@example.com", "Test", "private body")
	if err == nil || strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "private body") {
		t.Fatalf("unsafe provider error %v", err)
	}
	status = 302
	if err := s.Send(ctx, "recipient@example.com", "Test", "private body"); err == nil {
		t.Fatal("redirect counted as delivered")
	}
	if _, err := s.Save(ctx, Input{Enabled: false, Provider: "resend"}); err != nil {
		t.Fatal(err)
	}
	before := calls
	if s.Send(ctx, "recipient@example.com", "Test", "private body") == nil || calls != before {
		t.Fatal("disabled mail attempted delivery")
	}
}
