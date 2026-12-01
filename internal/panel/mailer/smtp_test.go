package mailer

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/mailtmpl"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type capturedSMTP struct {
	helo   string
	auth   string
	from   string
	to     string
	data   string
	useTLS bool
}

type fakeSMTPServer struct {
	ln          net.Listener
	port        int
	tlsCfg      *tls.Config
	implicitTLS bool
	offerTLS    bool
	rejectAuth  bool
	rejectData  bool
	secretEcho  string
	msgs        chan capturedSMTP
}

func makeTestCert(t *testing.T, hosts ...string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Berth Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "smtp-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			srvTmpl.IPAddresses = append(srvTmpl.IPAddresses, ip)
		} else {
			srvTmpl.DNSNames = append(srvTmpl.DNSNames, h)
		}
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return tls.Certificate{Certificate: [][]byte{srvDER}, PrivateKey: srvKey}, pool
}

func startFakeSMTP(t *testing.T, tlsCfg *tls.Config, implicitTLS, offerTLS bool) *fakeSMTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeSMTPServer{
		ln:          ln,
		port:        ln.Addr().(*net.TCPAddr).Port,
		tlsCfg:      tlsCfg,
		implicitTLS: implicitTLS,
		offerTLS:    offerTLS,
		msgs:        make(chan capturedSMTP, 8),
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *fakeSMTPServer) serve(c net.Conn) {
	defer c.Close()
	var msg capturedSMTP
	if s.implicitTLS {
		tc := tls.Server(c, s.tlsCfg)
		if err := tc.Handshake(); err != nil {
			return
		}
		c = tc
		msg.useTLS = true
	}
	r := bufio.NewReader(c)
	say := func(line string) { _, _ = c.Write([]byte(line + "\r\n")) }
	say("220 fake.smtp ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "EHLO "):
			msg.helo = strings.TrimSpace(line[5:])
			say("250-fake.smtp")
			if s.offerTLS && !msg.useTLS {
				say("250-STARTTLS")
			}
			say("250 AUTH PLAIN")
		case strings.HasPrefix(upper, "HELO "):
			msg.helo = strings.TrimSpace(line[5:])
			say("250 fake.smtp")
		case upper == "STARTTLS":
			if !s.offerTLS || s.tlsCfg == nil {
				say("454 TLS not available")
				continue
			}
			say("220 Ready to start TLS")
			tc := tls.Server(c, s.tlsCfg)
			if err := tc.Handshake(); err != nil {
				return
			}
			c = tc
			r = bufio.NewReader(c)
			msg.useTLS = true
		case strings.HasPrefix(upper, "AUTH PLAIN "):
			raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(line[len("AUTH PLAIN "):]))
			msg.auth = string(raw)
			if s.rejectAuth {
				say("535 authentication failed " + s.secretEcho)
				continue
			}
			say("235 OK")
		case strings.HasPrefix(upper, "MAIL FROM:"):
			msg.from = strings.Trim(strings.TrimSpace(line[len("MAIL FROM:"):]), "<>")
			say("250 OK")
		case strings.HasPrefix(upper, "RCPT TO:"):
			msg.to = strings.Trim(strings.TrimSpace(line[len("RCPT TO:"):]), "<>")
			say("250 OK")
		case upper == "DATA":
			say("354 End data with <CR><LF>.<CR><LF>")
			var body strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" || l == ".\n" {
					break
				}
				body.WriteString(l)
			}
			msg.data = body.String()
			if s.rejectData {
				say("550 rejected " + s.secretEcho)
				continue
			}
			say("250 Queued")
			s.msgs <- msg
		case upper == "QUIT":
			say("221 Bye")
			return
		default:
			say("250 OK")
		}
	}
}

func newTestMailer(t *testing.T) (*Service, *sqlite.DB) {
	t.Helper()
	db, err := sqlite.Open(testDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	box, err := secrets.New(make([]byte, 32), db.System())
	if err != nil {
		t.Fatal(err)
	}
	return New(db, box), db
}

func TestSMTPDeliveryModesAndSecurity(t *testing.T) {
	ctx := context.Background()
	cert, pool := makeTestCert(t, "127.0.0.1")
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{cert}}

	// 1. STARTTLS delivery with auth, helo_host, and multipart message
	srv := startFakeSMTP(t, tlsCfg, false, true)
	s, _ := newTestMailer(t)
	s.AllowPrivateHosts = []string{"127.0.0.1"}
	s.tlsRoots = pool

	pass := "super-secret-smtp-pass"
	view, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "Berth Ops <ops@example.com>",
		ReplyTo:  "reply@example.com",
		SMTP: &SMTPInput{
			Host:     "127.0.0.1",
			Port:     srv.port,
			TLSMode:  TLSStartTLS,
			Username: "smtp-user",
			Password: &pass,
			HeloHost: "panel.example.com",
		},
	})
	if err != nil {
		t.Fatalf("save starttls: %v", err)
	}
	if !view.Enabled || view.Provider != ProviderSMTP || view.SMTP == nil || !view.SMTP.PasswordSet || view.SMTP.Port != srv.port || view.SMTP.TLSMode != TLSStartTLS {
		t.Fatalf("unexpected view: %+v", view)
	}
	if !s.Configured(ctx) {
		t.Fatal("expected Configured() = true")
	}

	m := mailtmpl.Message{Title: "Hello SMTP", Blocks: []mailtmpl.Block{mailtmpl.Code("654321")}}
	if err := s.SendMessage(ctx, "admin@example.com", "Test Subject", m); err != nil {
		t.Fatalf("send starttls: %v", err)
	}
	got := <-srv.msgs
	if !got.useTLS || got.helo != "panel.example.com" || got.from != "ops@example.com" || got.to != "admin@example.com" {
		t.Fatalf("unexpected smtp envelope: %+v", got)
	}
	if got.auth != "\x00smtp-user\x00"+pass {
		t.Fatalf("unexpected auth: %q", got.auth)
	}
	if !strings.Contains(got.data, "Reply-To: <reply@example.com>\r\n") || !strings.Contains(got.data, "multipart/alternative") {
		t.Fatalf("unexpected mime payload:\n%s", got.data)
	}

	// 2. Implicit TLS (465 style): changing port on allowlisted private host without password fails,
	// and re-entering password succeeds. Also verifies empty helo_host defaults to sender domain.
	implSrv := startFakeSMTP(t, tlsCfg, true, false)
	if _, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "ops@example.com",
		SMTP: &SMTPInput{
			Host:     "127.0.0.1",
			Port:     implSrv.port,
			TLSMode:  TLSImplicit,
			Username: "smtp-user",
		},
	}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("port change on allowlisted private host without password: want ErrInvalid, got %v", err)
	}
	implView, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "ops@example.com",
		SMTP: &SMTPInput{
			Host:     "127.0.0.1",
			Port:     implSrv.port,
			TLSMode:  TLSImplicit,
			Username: "smtp-user",
			Password: &pass,
		},
	})
	if err != nil {
		t.Fatalf("save implicit tls: %v", err)
	}
	// P0-5 regression: empty helo_host MUST still serialize as "helo_host":"" (no omitempty).
	rawView, err := json.Marshal(implView)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawView), `"helo_host":""`) {
		t.Fatalf("expected helo_host key in serialized View JSON, got %s", rawView)
	}
	if err := s.Send(ctx, "admin@example.com", "Implicit", "plain body"); err != nil {
		t.Fatalf("send implicit tls: %v", err)
	}
	got = <-implSrv.msgs
	if !got.useTLS || got.auth != "\x00smtp-user\x00"+pass {
		t.Fatalf("implicit tls delivery failed: %+v", got)
	}
	if got.helo != "example.com" {
		t.Fatalf("expected default HELO host to match sender domain example.com, got %q", got.helo)
	}

	// 3. Downgrading TLS to plaintext (tls_mode="none") without clearing/re-entering password fails.
	plainSrv := startFakeSMTP(t, nil, false, false)
	if _, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "ops@example.com",
		SMTP: &SMTPInput{
			Host:    "127.0.0.1",
			Port:    implSrv.port,
			TLSMode: TLSNone,
		},
	}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("TLS downgrade to none without password re-entry/clear: want ErrInvalid, got %v", err)
	}
	emptyPass := ""
	if _, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "ops@example.com",
		SMTP: &SMTPInput{
			Host:     "127.0.0.1",
			Port:     plainSrv.port,
			TLSMode:  TLSNone,
			Password: &emptyPass,
		},
	}); err != nil {
		t.Fatalf("save allowlisted none: %v", err)
	}
	if err := s.Send(ctx, "admin@example.com", "Plaintext", "hello"); err != nil {
		t.Fatalf("send plaintext allowlisted: %v", err)
	}
	got = <-plainSrv.msgs
	if got.useTLS {
		t.Fatal("expected non-TLS connection")
	}

	// 4. STARTTLS fails closed when server does not offer STARTTLS
	if _, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "ops@example.com",
		SMTP: &SMTPInput{
			Host:    "127.0.0.1",
			Port:    plainSrv.port,
			TLSMode: TLSStartTLS,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, "admin@example.com", "NoStartTLS", "hello"); err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("expected STARTTLS refusal, got: %v", err)
	}

	// 5. Strict TLS verification rejects untrusted cert
	s.tlsRoots = x509.NewCertPool() // empty pool => cert must fail verification
	if _, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "ops@example.com",
		SMTP: &SMTPInput{
			Host:    "127.0.0.1",
			Port:    srv.port,
			TLSMode: TLSStartTLS,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, "admin@example.com", "Untrusted", "hello"); err == nil || !strings.Contains(err.Error(), "TLS") {
		t.Fatalf("expected TLS verification failure, got: %v", err)
	}

	// 6. Sanitized auth/data errors never leak credentials or raw upstream error text
	s.tlsRoots = pool
	srv.rejectAuth = true
	srv.secretEcho = pass + " SECRET_UPSTREAM_DETAIL"
	if _, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "ops@example.com",
		SMTP: &SMTPInput{
			Host:     "127.0.0.1",
			Port:     srv.port,
			TLSMode:  TLSStartTLS,
			Username: "smtp-user",
			Password: &pass,
		},
	}); err != nil {
		t.Fatal(err)
	}
	err = s.Send(ctx, "admin@example.com", "AuthFail", "body")
	if err == nil || strings.Contains(err.Error(), pass) || strings.Contains(err.Error(), "SECRET_UPSTREAM_DETAIL") {
		t.Fatalf("unsafe smtp auth error: %v", err)
	}
	srv.rejectAuth = false
	srv.rejectData = true
	err = s.Send(ctx, "admin@example.com", "DataFail", "body")
	if err == nil || strings.Contains(err.Error(), pass) || strings.Contains(err.Error(), "SECRET_UPSTREAM_DETAIL") {
		t.Fatalf("unsafe smtp data error: %v", err)
	}
}

func TestSMTPGuardrails(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestMailer(t)
	s.Lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "smtp.public.example":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		case "smtp.other.example":
			return []netip.Addr{netip.MustParseAddr("93.184.216.35")}, nil
		case "rebind.example":
			return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
		case "mesh.example":
			return []netip.Addr{netip.MustParseAddr("100.64.0.10")}, nil
		case "meta.example":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		default:
			return nil, errors.New("nxdomain")
		}
	}

	// Refuse loopback, private, mesh, metadata, localhost, .internal, and tls_mode=none on public hosts.
	for _, host := range []string{"127.0.0.1", "::1", "10.0.0.1", "192.168.1.5", "100.64.0.1", "169.254.169.254", "localhost", "mail.localhost", "relay.internal", "rebind.example", "mesh.example", "meta.example"} {
		_, err := s.Save(ctx, Input{
			Enabled:  true,
			Provider: ProviderSMTP,
			From:     "ops@example.com",
			SMTP:     &SMTPInput{Host: host, Port: 587, TLSMode: TLSStartTLS},
		})
		if !errors.Is(err, core.ErrInvalid) {
			t.Errorf("host %q: want ErrInvalid, got %v", host, err)
		}
	}
	if _, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "ops@example.com",
		SMTP:     &SMTPInput{Host: "smtp.public.example", Port: 587, TLSMode: TLSNone},
	}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("tls_mode=none on public host: got %v", err)
	}

	// Changing smtp.host when a password is already saved MUST require re-entering password.
	pw := "my-smtp-secret"
	if _, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "ops@example.com",
		SMTP:     &SMTPInput{Host: "smtp.public.example", Port: 587, TLSMode: TLSStartTLS, Username: "u", Password: &pw},
	}); err != nil {
		t.Fatalf("initial save: %v", err)
	}
	if _, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "ops@example.com",
		SMTP:     &SMTPInput{Host: "smtp.other.example", Port: 587, TLSMode: TLSStartTLS, Username: "u"},
	}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("host change without password should fail with ErrInvalid, got %v", err)
	}
	// Re-entering password succeeds.
	pw2 := "new-smtp-secret"
	if _, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "ops@example.com",
		SMTP:     &SMTPInput{Host: "smtp.other.example", Port: 587, TLSMode: TLSStartTLS, Username: "u", Password: &pw2},
	}); err != nil {
		t.Fatalf("host change with new password failed: %v", err)
	}

	// Header injection rejected in from, reply_to, to, subject.
	if _, err := s.Save(ctx, Input{
		Enabled:  false,
		Provider: ProviderSMTP,
		From:     "a@example.com\r\nBcc: evil@example.com",
		SMTP:     &SMTPInput{Host: "smtp.other.example"},
	}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("CRLF in from should fail: %v", err)
	}
	if _, err := s.Save(ctx, Input{
		Enabled:  false,
		Provider: ProviderSMTP,
		ReplyTo:  "a@example.com\nBcc: evil@example.com",
		SMTP:     &SMTPInput{Host: "smtp.other.example"},
	}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("LF in reply_to should fail: %v", err)
	}
	if err := s.Send(ctx, "victim@example.com\r\nBcc: evil@example.com", "Hi", "body"); err == nil {
		t.Fatal("CRLF in to accepted")
	}
	if err := s.Send(ctx, "victim@example.com", "Hi\r\nBcc: evil@example.com", "body"); err == nil {
		t.Fatal("CRLF in subject accepted")
	}
}

type txTrackingStore struct {
	store.Store
	inTx bool
}

func (s *txTrackingStore) Tx(ctx context.Context, fn func(store.Store) error) error {
	return s.Store.Tx(ctx, func(inner store.Store) error {
		s.inTx = true
		defer func() { s.inTx = false }()
		return fn(inner)
	})
}

func TestSMTPSaveDNSOutsideTxAndRFC2047Headers(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestMailer(t)
	ts := &txTrackingStore{Store: s.Store}
	s.Store = ts
	lookedUp := false
	s.Lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		lookedUp = true
		if ts.inTx {
			t.Fatal("SMTP DNS lookup ran inside Store.Tx write transaction")
		}
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	if _, err := s.Save(ctx, Input{
		Enabled:  true,
		Provider: ProviderSMTP,
		From:     "Berth <ops@example.com>",
		SMTP:     &SMTPInput{Host: "smtp.public.example", Port: 587, TLSMode: TLSStartTLS},
	}); err != nil {
		t.Fatal(err)
	}
	if !lookedUp {
		t.Fatal("expected DNS lookup to run")
	}

	// RFC 2047 encoding of non-ASCII display names in From, To, Reply-To.
	raw, err := buildMIME("伯斯通知 <ops@example.com>", "客服中心 <reply@example.com>", "张三 <user@example.com>", "测试主题", "body", "", time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	msg := string(raw)
	for _, hdr := range []string{"From: =?utf-8?", "To: =?utf-8?", "Reply-To: =?utf-8?", "Subject: =?utf-8?"} {
		if !strings.Contains(msg, hdr) {
			t.Fatalf("expected RFC 2047 encoded header %q in:\n%s", hdr, msg)
		}
	}
}
