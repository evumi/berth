// Package mailer owns the platform's write-only Resend configuration and mail delivery.
package mailer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/mailtmpl"
	"github.com/evumi/berth/internal/panel/store"
)

const settingKey = "platform_mail"
const secretID = "system:resend-api-key"

type Box interface {
	SealCertKey(string, []byte) ([]byte, []byte, error)
	OpenCertKey(string, []byte, []byte) ([]byte, error)
}
type View struct {
	Enabled  bool   `json:"enabled"`
	Provider string `json:"provider"`
	From     string `json:"from"`
	ReplyTo  string `json:"reply_to"`
	KeySet   bool   `json:"key_set"`
}
type Input struct {
	Enabled  bool    `json:"enabled"`
	Provider string  `json:"provider"`
	From     string  `json:"from"`
	ReplyTo  string  `json:"reply_to"`
	APIKey   *string `json:"api_key,omitempty"`
}
type config struct {
	View
	Cipher []byte `json:"cipher"`
	Nonce  []byte `json:"nonce"`
}
type Service struct {
	Store  store.Store
	Box    Box
	Client *http.Client
}

func New(st store.Store, box Box) *Service {
	return &Service{Store: st, Box: box, Client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func read(ctx context.Context, st store.SystemStore) (config, error) {
	c := config{View: View{Provider: "resend"}}
	b, err := st.SystemSetting(ctx, settingKey)
	if errors.Is(err, core.ErrNotFound) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(b, &c)
	c.KeySet = len(c.Cipher) > 0
	return c, err
}
func (s *Service) Get(ctx context.Context) (View, error) {
	c, e := read(ctx, s.Store.System())
	return c.View, e
}
func (s *Service) Configured(ctx context.Context) bool {
	v, e := s.Get(ctx)
	return e == nil && v.Enabled && v.KeySet
}
func validAddress(v string) bool {
	a, e := mail.ParseAddress(v)
	return e == nil && a.Address != "" && !strings.ContainsAny(v, "\r\n") && len(v) <= 320
}
func (s *Service) Save(ctx context.Context, in Input) (View, error) {
	if in.Provider != "resend" {
		return View{}, fmt.Errorf("only Resend is supported: %w", core.ErrInvalid)
	}
	in.From = strings.TrimSpace(in.From)
	in.ReplyTo = strings.TrimSpace(in.ReplyTo)
	if (in.From != "" && !validAddress(in.From)) || (in.ReplyTo != "" && !validAddress(in.ReplyTo)) {
		return View{}, fmt.Errorf("invalid sender or reply-to address: %w", core.ErrInvalid)
	}
	var out View
	err := s.Store.Tx(ctx, func(st store.Store) error {
		c, err := read(ctx, st.System())
		if err != nil {
			return err
		}
		if in.APIKey != nil {
			key := strings.TrimSpace(*in.APIKey)
			if key == "" {
				c.Cipher = nil
				c.Nonce = nil
			} else {
				if !strings.HasPrefix(key, "re_") || len(key) > 512 || strings.ContainsAny(key, " \t\r\n") {
					return core.ErrInvalid
				}
				if s.Box == nil {
					return errors.New("mail encryption unavailable")
				}
				c.Cipher, c.Nonce, err = s.Box.SealCertKey(secretID, []byte(key))
				if err != nil {
					return err
				}
			}
		}
		c.View = View{Enabled: in.Enabled, Provider: "resend", From: in.From, ReplyTo: in.ReplyTo, KeySet: len(c.Cipher) > 0}
		if c.Enabled && (!c.KeySet || c.From == "") {
			return fmt.Errorf("sender and API key required: %w", core.ErrInvalid)
		}
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		out = c.View
		return st.System().PutSystemSetting(ctx, settingKey, b)
	})
	return out, err
}

// Send sends a plain-text email.
func (s *Service) Send(ctx context.Context, to, subject, body string) error {
	return s.send(ctx, to, subject, body, "")
}

// SendMessage renders m with the shared template and sends both the text and HTML versions.
func (s *Service) SendMessage(ctx context.Context, to, subject string, m mailtmpl.Message) error {
	text, html, err := mailtmpl.Render(m)
	if err != nil {
		return errors.New("mail template failed")
	}
	return s.send(ctx, to, subject, text, html)
}

// SendHTML sends an already rendered text and HTML pair.
func (s *Service) SendHTML(ctx context.Context, to, subject, text, html string) error {
	return s.send(ctx, to, subject, text, html)
}

func (s *Service) send(ctx context.Context, to, subject, body, html string) error {
	c, err := read(ctx, s.Store.System())
	if err != nil {
		return errors.New("mail configuration unavailable")
	}
	if !c.Enabled || !c.KeySet || s.Box == nil {
		return errors.New("email is not configured")
	}
	if !validAddress(to) {
		return errors.New("invalid recipient")
	}
	key, err := s.Box.OpenCertKey(secretID, c.Cipher, c.Nonce)
	if err != nil {
		return errors.New("mail credential unavailable")
	}
	payload := map[string]any{"from": c.From, "to": []string{to}, "subject": subject, "text": body}
	if html != "" {
		payload["html"] = html
	}
	if c.ReplyTo != "" {
		payload["reply_to"] = c.ReplyTo
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.resend.com/emails", bytes.NewReader(b))
	if err != nil {
		return errors.New("mail request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(key))
	req.Header.Set("User-Agent", "Berth")
	res, err := s.Client.Do(req)
	if err != nil {
		return errors.New("Resend could not be reached")
	}
	defer res.Body.Close()
	// Provider bodies may echo credentials or message contents. Never propagate them.
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("Resend rejected the email (HTTP %d)", res.StatusCode)
	}
	var result struct {
		ID string `json:"id"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 8192)).Decode(&result) != nil || result.ID == "" {
		return errors.New("Resend returned an invalid response")
	}
	return nil
}
