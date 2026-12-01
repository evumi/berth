// Package mailer owns the platform's write-only mail configuration (Resend and SMTP) and delivery.
package mailer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/netip"
	"net/smtp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/mailtmpl"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	settingKey      = "platform_mail"
	secretID        = "system:resend-api-key"
	smtpSecretID    = "system:smtp-password"
	defaultSMTPPort = 587
	mailTimeout     = 15 * time.Second
)

const (
	ProviderResend = "resend"
	ProviderSMTP   = "smtp"

	TLSStartTLS = "starttls"
	TLSImplicit = "implicit_tls"
	TLSNone     = "none"
)

type Box interface {
	SealCertKey(string, []byte) ([]byte, []byte, error)
	OpenCertKey(string, []byte, []byte) ([]byte, error)
}

type SMTPView struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	TLSMode     string `json:"tls_mode"`
	Username    string `json:"username"`
	PasswordSet bool   `json:"password_set"`
	HeloHost    string `json:"helo_host"`
}

type SMTPInput struct {
	Host     string  `json:"host"`
	Port     int     `json:"port"`
	TLSMode  string  `json:"tls_mode"`
	Username string  `json:"username"`
	Password *string `json:"password,omitempty"`
	HeloHost string  `json:"helo_host,omitempty"`
}

type View struct {
	Enabled  bool      `json:"enabled"`
	Provider string    `json:"provider"`
	From     string    `json:"from"`
	ReplyTo  string    `json:"reply_to"`
	KeySet   bool      `json:"key_set"`
	SMTP     *SMTPView `json:"smtp,omitempty"`
}

type Input struct {
	Enabled  bool       `json:"enabled"`
	Provider string     `json:"provider"`
	From     string     `json:"from"`
	ReplyTo  string     `json:"reply_to"`
	APIKey   *string    `json:"api_key,omitempty"`
	SMTP     *SMTPInput `json:"smtp,omitempty"`
}

type config struct {
	View
	Cipher     []byte `json:"cipher,omitempty"`
	Nonce      []byte `json:"nonce,omitempty"`
	SMTPCipher []byte `json:"smtp_cipher,omitempty"`
	SMTPNonce  []byte `json:"smtp_nonce,omitempty"`
}

type Service struct {
	Store  store.Store
	Box    Box
	Client *http.Client
	// Guard refuses connections to non-public and panel-host addresses unless explicitly allowlisted.
	Guard outbound.PublicGuard
	// AllowPrivateHosts lists hostnames or IP addresses permitted to bypass PublicGuard (and use tls_mode="none").
	AllowPrivateHosts []string
	// Lookup resolves SMTP hostnames on Save (nil: net.DefaultResolver).
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	Now    func() time.Time

	// Test hooks. Production code leaves these nil; TLS verification is never skipped.
	dialControl func(network, address string, c syscall.RawConn) error
	tlsRoots    *x509.CertPool
}

func New(st store.Store, box Box) *Service {
	return &Service{
		Store: st,
		Box:   box,
		Client: &http.Client{
			Timeout:       mailTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if s.Lookup != nil {
		return s.Lookup(ctx, host)
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.Unmap().WithZone("").String()
	}
	return h
}

func (s *Service) hostAllowedPrivate(host string) bool {
	want := normalizeHost(host)
	if want == "" {
		return false
	}
	for _, entry := range s.AllowPrivateHosts {
		if normalizeHost(entry) == want {
			return true
		}
	}
	return false
}

func read(ctx context.Context, st store.SystemStore) (config, error) {
	c := config{View: View{Provider: ProviderResend}}
	b, err := st.SystemSetting(ctx, settingKey)
	if errors.Is(err, core.ErrNotFound) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	if c.Provider == "" {
		c.Provider = ProviderResend
	}
	c.KeySet = len(c.Cipher) > 0
	if c.SMTP != nil {
		if c.SMTP.Port == 0 {
			c.SMTP.Port = defaultSMTPPort
		}
		if c.SMTP.TLSMode == "" {
			c.SMTP.TLSMode = TLSStartTLS
		}
		c.SMTP.PasswordSet = len(c.SMTPCipher) > 0
	} else if c.Provider == ProviderSMTP || len(c.SMTPCipher) > 0 {
		c.SMTP = &SMTPView{Port: defaultSMTPPort, TLSMode: TLSStartTLS, PasswordSet: len(c.SMTPCipher) > 0}
	}
	return c, nil
}

func (s *Service) Get(ctx context.Context) (View, error) {
	c, e := read(ctx, s.Store.System())
	return c.View, e
}

func (s *Service) Configured(ctx context.Context) bool {
	v, e := s.Get(ctx)
	if e != nil || !v.Enabled || v.From == "" {
		return false
	}
	switch v.Provider {
	case ProviderResend:
		return v.KeySet
	case ProviderSMTP:
		return v.SMTP != nil && v.SMTP.Host != ""
	default:
		return false
	}
}

func validAddress(v string) bool {
	a, e := mail.ParseAddress(v)
	return e == nil && a.Address != "" && !strings.ContainsAny(v, "\r\n") && len(v) <= 320
}

func validSMTPHost(host string) bool {
	if host == "" || len(host) > 253 || strings.ContainsAny(host, " \t\r\n/?#@") {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == ""
	}
	if strings.Contains(host, ":") {
		return false
	}
	return validHostname(host)
}

func validHostname(h string) bool {
	h = strings.TrimSuffix(h, ".")
	if h == "" || len(h) > 253 {
		return false
	}
	for label := range strings.SplitSeq(h, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

func (s *Service) validateSMTPHost(ctx context.Context, host string, port int) error {
	if !validSMTPHost(host) {
		return fmt.Errorf("invalid SMTP host: %w", core.ErrInvalid)
	}
	if s.hostAllowedPrivate(host) {
		return nil
	}
	refused := fmt.Errorf("SMTP host must be a public address unless explicitly allowed: %w", core.ErrInvalid)
	if ip, err := netip.ParseAddr(host); err == nil {
		if !s.Guard.Allowed(ip, port) {
			return refused
		}
		return nil
	}
	lower := strings.ToLower(strings.TrimSuffix(host, "."))
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".internal") {
		return refused
	}
	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := s.lookup(lctx, host)
	if err != nil {
		// Unresolvable host at save time will still be checked post-DNS by PublicGuard on dial.
		return nil
	}
	for _, a := range addrs {
		if !s.Guard.Allowed(a, port) {
			return refused
		}
	}
	return nil
}

func (s *Service) Save(ctx context.Context, in Input) (View, error) {
	if in.Provider != ProviderResend && in.Provider != ProviderSMTP {
		return View{}, fmt.Errorf("provider must be resend or smtp: %w", core.ErrInvalid)
	}
	in.From = strings.TrimSpace(in.From)
	in.ReplyTo = strings.TrimSpace(in.ReplyTo)
	if (in.From != "" && !validAddress(in.From)) || (in.ReplyTo != "" && !validAddress(in.ReplyTo)) {
		return View{}, fmt.Errorf("invalid sender or reply-to address: %w", core.ErrInvalid)
	}

	// Pre-validate SMTP inputs and perform DNS/PublicGuard checks BEFORE opening the database
	// transaction so slow DNS never holds a SQLite write lock.
	var (
		smtpHost     string
		smtpPort     int
		smtpTLSMode  string
		smtpUsername string
		smtpHeloHost string
	)
	if in.Provider == ProviderSMTP && in.SMTP != nil {
		smtpHost = strings.TrimSpace(in.SMTP.Host)
		smtpPort = in.SMTP.Port
		if smtpPort == 0 {
			smtpPort = defaultSMTPPort
		}
		if smtpPort < 1 || smtpPort > 65535 {
			return View{}, fmt.Errorf("SMTP port must be between 1 and 65535: %w", core.ErrInvalid)
		}
		smtpTLSMode = strings.TrimSpace(in.SMTP.TLSMode)
		if smtpTLSMode == "" {
			smtpTLSMode = TLSStartTLS
		}
		switch smtpTLSMode {
		case TLSStartTLS, TLSImplicit, TLSNone:
		default:
			return View{}, fmt.Errorf("tls_mode must be starttls, implicit_tls or none: %w", core.ErrInvalid)
		}
		smtpUsername = strings.TrimSpace(in.SMTP.Username)
		if len(smtpUsername) > 256 || strings.ContainsAny(smtpUsername, "\r\n\x00") {
			return View{}, fmt.Errorf("invalid SMTP username: %w", core.ErrInvalid)
		}
		smtpHeloHost = strings.TrimSpace(in.SMTP.HeloHost)
		if smtpHeloHost != "" && !validHostname(smtpHeloHost) {
			return View{}, fmt.Errorf("invalid SMTP helo_host: %w", core.ErrInvalid)
		}
		if smtpHost != "" {
			if err := s.validateSMTPHost(ctx, smtpHost, smtpPort); err != nil {
				return View{}, err
			}
			if smtpTLSMode == TLSNone && !s.hostAllowedPrivate(smtpHost) {
				return View{}, fmt.Errorf("tls_mode=none is only allowed for explicitly allowlisted private hosts: %w", core.ErrInvalid)
			}
		} else if smtpTLSMode == TLSNone {
			return View{}, fmt.Errorf("tls_mode=none requires an explicitly allowlisted private host: %w", core.ErrInvalid)
		}
	}

	var out View
	err := s.Store.Tx(ctx, func(st store.Store) error {
		c, err := read(ctx, st.System())
		if err != nil {
			return err
		}
		switch in.Provider {
		case ProviderResend:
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
			c.View = View{
				Enabled:  in.Enabled,
				Provider: ProviderResend,
				From:     in.From,
				ReplyTo:  in.ReplyTo,
				KeySet:   len(c.Cipher) > 0,
				SMTP:     c.SMTP,
			}
			if c.Enabled && (!c.KeySet || c.From == "") {
				return fmt.Errorf("sender and API key required: %w", core.ErrInvalid)
			}

		case ProviderSMTP:
			if in.SMTP == nil {
				if in.Enabled {
					return fmt.Errorf("SMTP configuration required: %w", core.ErrInvalid)
				}
				if c.SMTP == nil {
					c.SMTP = &SMTPView{Port: defaultSMTPPort, TLSMode: TLSStartTLS}
				}
				c.View = View{
					Enabled:  false,
					Provider: ProviderSMTP,
					From:     in.From,
					ReplyTo:  in.ReplyTo,
					KeySet:   len(c.Cipher) > 0,
					SMTP:     c.SMTP,
				}
				break
			}

			// Changing smtp.host, downgrading TLS to plaintext, or changing port on a plaintext /
			// allowlisted private relay while a password is stored requires re-entering (or
			// clearing) the password so saved credentials cannot be exfiltrated or sent in cleartext.
			prevHost, prevTLSMode, prevPort := "", TLSStartTLS, 0
			if c.SMTP != nil {
				prevHost, prevTLSMode, prevPort = c.SMTP.Host, c.SMTP.TLSMode, c.SMTP.Port
			}
			if len(c.SMTPCipher) > 0 && in.SMTP.Password == nil {
				if normalizeHost(prevHost) != normalizeHost(smtpHost) {
					return fmt.Errorf("changing the SMTP host requires re-entering the SMTP password: %w", core.ErrInvalid)
				}
				if smtpTLSMode == TLSNone && prevTLSMode != TLSNone {
					return fmt.Errorf("disabling SMTP TLS requires re-entering the SMTP password: %w", core.ErrInvalid)
				}
				if prevPort != 0 && prevPort != smtpPort && (smtpTLSMode == TLSNone || s.hostAllowedPrivate(smtpHost)) {
					return fmt.Errorf("changing the SMTP port on a plaintext or private relay requires re-entering the SMTP password: %w", core.ErrInvalid)
				}
			}

			if in.SMTP.Password != nil {
				pw := *in.SMTP.Password
				if pw == "" {
					c.SMTPCipher = nil
					c.SMTPNonce = nil
				} else {
					if len(pw) > 512 || strings.ContainsAny(pw, "\r\n\x00") {
						return fmt.Errorf("invalid SMTP password: %w", core.ErrInvalid)
					}
					if s.Box == nil {
						return errors.New("mail encryption unavailable")
					}
					c.SMTPCipher, c.SMTPNonce, err = s.Box.SealCertKey(smtpSecretID, []byte(pw))
					if err != nil {
						return err
					}
				}
			}

			smtpView := &SMTPView{
				Host:        smtpHost,
				Port:        smtpPort,
				TLSMode:     smtpTLSMode,
				Username:    smtpUsername,
				PasswordSet: len(c.SMTPCipher) > 0,
				HeloHost:    smtpHeloHost,
			}
			c.View = View{
				Enabled:  in.Enabled,
				Provider: ProviderSMTP,
				From:     in.From,
				ReplyTo:  in.ReplyTo,
				KeySet:   len(c.Cipher) > 0,
				SMTP:     smtpView,
			}
			if c.Enabled && (smtpHost == "" || c.From == "") {
				return fmt.Errorf("sender and SMTP host required: %w", core.ErrInvalid)
			}
			if c.Enabled && smtpUsername != "" && !smtpView.PasswordSet {
				return fmt.Errorf("SMTP password required when username is set: %w", core.ErrInvalid)
			}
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
	if !c.Enabled || c.From == "" {
		return errors.New("email is not configured")
	}
	if !validAddress(c.From) || (c.ReplyTo != "" && !validAddress(c.ReplyTo)) {
		return errors.New("invalid sender configuration")
	}
	if !validAddress(to) {
		return errors.New("invalid recipient")
	}
	if strings.ContainsAny(subject, "\r\n") {
		return errors.New("invalid subject")
	}
	switch c.Provider {
	case ProviderResend:
		return s.sendResend(ctx, c, to, subject, body, html)
	case ProviderSMTP:
		return s.sendSMTP(ctx, c, to, subject, body, html)
	default:
		return errors.New("email provider is not supported")
	}
}

func (s *Service) sendResend(ctx context.Context, c config, to, subject, body, html string) error {
	if !c.KeySet || s.Box == nil {
		return errors.New("email is not configured")
	}
	key, err := s.Box.OpenCertKey(secretID, c.Cipher, c.Nonce)
	if err != nil {
		return errors.New("mail credential unavailable")
	}
	defer clear(key)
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

func (s *Service) sendSMTP(ctx context.Context, c config, to, subject, body, html string) error {
	if c.SMTP == nil || c.SMTP.Host == "" {
		return errors.New("email is not configured")
	}
	sc := c.SMTP
	if !validSMTPHost(sc.Host) || sc.Port < 1 || sc.Port > 65535 {
		return errors.New("SMTP configuration is invalid")
	}
	allowPrivate := s.hostAllowedPrivate(sc.Host)
	if sc.TLSMode == TLSNone && !allowPrivate {
		return errors.New("SMTP plaintext delivery is not allowed for this host")
	}
	if !allowPrivate {
		lower := strings.ToLower(strings.TrimSuffix(sc.Host, "."))
		if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".internal") {
			return errors.New("SMTP host is not allowed")
		}
	}

	var pass []byte
	if len(c.SMTPCipher) > 0 {
		if s.Box == nil {
			return errors.New("mail credential unavailable")
		}
		var err error
		pass, err = s.Box.OpenCertKey(smtpSecretID, c.SMTPCipher, c.SMTPNonce)
		if err != nil {
			return errors.New("mail credential unavailable")
		}
		defer clear(pass)
	}

	fromAddr, err := mail.ParseAddress(c.From)
	if err != nil || fromAddr.Address == "" {
		return errors.New("invalid sender configuration")
	}
	toAddr, err := mail.ParseAddress(to)
	if err != nil || toAddr.Address == "" {
		return errors.New("invalid recipient")
	}

	sendCtx, cancel := context.WithTimeout(ctx, mailTimeout)
	defer cancel()
	deadline, _ := sendCtx.Deadline()

	d := &net.Dialer{Timeout: mailTimeout}
	switch {
	case s.dialControl != nil:
		d.Control = s.dialControl
	case !allowPrivate:
		d.Control = s.Guard.Control
	}
	addr := net.JoinHostPort(sc.Host, strconv.Itoa(sc.Port))
	rawConn, err := d.DialContext(sendCtx, "tcp", addr)
	if err != nil {
		if errors.Is(err, outbound.ErrPrivateAddress) {
			return errors.New("SMTP host resolved to a blocked private or local address")
		}
		return errors.New("SMTP server could not be reached")
	}
	_ = rawConn.SetDeadline(deadline)

	// Strict TLS verification: never skip certificate checks.
	tlsCfg := &tls.Config{
		ServerName: sc.Host,
		MinVersion: tls.VersionTLS12,
		RootCAs:    s.tlsRoots,
	}

	var conn net.Conn = rawConn
	switch sc.TLSMode {
	case TLSImplicit:
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(sendCtx); err != nil {
			_ = rawConn.Close()
			return errors.New("SMTP TLS verification failed")
		}
		conn = tlsConn
	case TLSStartTLS, TLSNone:
	default:
		_ = rawConn.Close()
		return errors.New("unsupported SMTP TLS mode")
	}

	cl, err := smtp.NewClient(conn, sc.Host)
	if err != nil {
		_ = conn.Close()
		return errors.New("SMTP server could not be reached")
	}
	defer cl.Close()

	helo := sc.HeloHost
	if helo == "" {
		if _, dom, ok := strings.Cut(fromAddr.Address, "@"); ok && validHostname(dom) {
			helo = dom
		}
	}
	if helo != "" {
		if err := cl.Hello(helo); err != nil {
			return errors.New("SMTP handshake failed")
		}
	}

	switch sc.TLSMode {
	case TLSStartTLS:
		ok, _ := cl.Extension("STARTTLS")
		if !ok {
			return errors.New("SMTP server does not offer STARTTLS")
		}
		if err := cl.StartTLS(tlsCfg); err != nil {
			return errors.New("SMTP TLS verification failed")
		}
	case TLSImplicit, TLSNone:
	default:
		return errors.New("unsupported SMTP TLS mode")
	}

	if sc.Username != "" {
		var auth smtp.Auth
		if sc.TLSMode == TLSNone {
			// allowPrivate was already enforced above.
			auth = allowlistedPlainAuth{user: sc.Username, pass: string(pass)}
		} else {
			auth = smtp.PlainAuth("", sc.Username, string(pass), sc.Host)
		}
		if err := cl.Auth(auth); err != nil {
			return errors.New("SMTP authentication failed")
		}
	}

	if err := cl.Mail(fromAddr.Address); err != nil {
		return errors.New("SMTP server rejected sender")
	}
	if err := cl.Rcpt(toAddr.Address); err != nil {
		return errors.New("SMTP server rejected recipient")
	}
	w, err := cl.Data()
	if err != nil {
		return errors.New("SMTP server rejected the email")
	}
	msg, err := buildMIME(c.From, c.ReplyTo, to, subject, body, html, s.now())
	if err != nil {
		return errors.New("mail formatting failed")
	}
	if _, err := w.Write(msg); err != nil {
		return errors.New("SMTP delivery failed")
	}
	if err := w.Close(); err != nil {
		return errors.New("SMTP server rejected the email")
	}
	_ = cl.Quit()
	return nil
}

// allowlistedPlainAuth is PLAIN SMTP auth used only when tls_mode="none" on an operator-allowlisted private host.
type allowlistedPlainAuth struct {
	user, pass string
}

func (a allowlistedPlainAuth) Start(_ *smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.user + "\x00" + a.pass), nil
}

func (a allowlistedPlainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected server challenge")
	}
	return nil, nil
}

func buildMIME(from, replyTo, to, subject, text, html string, now time.Time) ([]byte, error) {
	fromAddr, err := mail.ParseAddress(from)
	if err != nil {
		return nil, err
	}
	toAddr, err := mail.ParseAddress(to)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("From: " + fromAddr.String() + "\r\n")
	b.WriteString("To: " + toAddr.String() + "\r\n")
	if replyTo != "" {
		rtAddr, err := mail.ParseAddress(replyTo)
		if err != nil {
			return nil, err
		}
		b.WriteString("Reply-To: " + rtAddr.String() + "\r\n")
	}
	b.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", subject) + "\r\n")
	b.WriteString("Date: " + now.UTC().Format(time.RFC1123Z) + "\r\n")
	idBytes := make([]byte, 12)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, err
	}
	domain := "berth.local"
	if _, dom, ok := strings.Cut(fromAddr.Address, "@"); ok && validHostname(dom) {
		domain = dom
	}
	b.WriteString("Message-ID: <" + hex.EncodeToString(idBytes) + "@" + domain + ">\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Auto-Submitted: auto-generated\r\n")
	if html == "" {
		b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
		b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
		writeBase64Lines(&b, text)
		return []byte(b.String()), nil
	}
	boundary := make([]byte, 16)
	if _, err := rand.Read(boundary); err != nil {
		return nil, err
	}
	bd := "berth-" + hex.EncodeToString(boundary)
	b.WriteString("Content-Type: multipart/alternative; boundary=\"" + bd + "\"\r\n\r\n")
	for _, part := range [][2]string{{"text/plain", text}, {"text/html", html}} {
		b.WriteString("--" + bd + "\r\nContent-Type: " + part[0] + "; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		writeBase64Lines(&b, part[1])
	}
	b.WriteString("--" + bd + "--\r\n")
	return []byte(b.String()), nil
}

func writeBase64Lines(b *strings.Builder, s string) {
	enc := base64.StdEncoding.EncodeToString([]byte(s))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
}
