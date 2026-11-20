package notify

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

// sendMail sends one message (plain text plus HTML alternative) through the panel's mailer,
// else the SMTP relay. Addresses were
// validated when the channel was saved; headers are built from fixed text and the
// MIME-encoded subject, so no input can add headers.
func (n *Notifier) sendMail(ctx context.Context, to, subject, text, html string) error {
	if n.cfg.Mailer != nil && n.cfg.Mailer.Configured(ctx) {
		return n.cfg.Mailer.SendHTML(ctx, to, subject, text, html)
	}
	c := n.cfg.SMTP
	if c.Host == "" {
		return permanent{errors.New("email is not configured on this panel")}
	}
	if strings.ContainsAny(to, "\r\n") || strings.ContainsAny(c.From, "\r\n") {
		return permanent{errors.New("invalid address")}
	}
	addr := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	d := &net.Dialer{Timeout: n.cfg.Timeout}
	var conn net.Conn
	var err error
	tlsCfg := &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12}
	if c.Port == 465 {
		conn, err = tls.DialWithDialer(d, "tcp", addr, tlsCfg)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp connect: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(n.cfg.Timeout))
	}
	cl, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("smtp: %w", err)
	}
	defer cl.Close()
	if c.Port != 465 {
		if ok, _ := cl.Extension("STARTTLS"); ok {
			if err := cl.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("smtp starttls: %w", err)
			}
		} else if !c.Insecure {
			return permanent{errors.New("the SMTP server does not offer STARTTLS")}
		}
	}
	if c.Username != "" {
		if err := cl.Auth(smtp.PlainAuth("", c.Username, c.Password, c.Host)); err != nil {
			return permanent{errors.New("smtp authentication failed")}
		}
	}
	if err := cl.Mail(c.From); err != nil {
		return fmt.Errorf("smtp from: %w", err)
	}
	if err := cl.Rcpt(to); err != nil {
		return fmt.Errorf("smtp rcpt: %w", err)
	}
	w, err := cl.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	var b strings.Builder
	b.WriteString("From: " + c.From + "\r\n")
	b.WriteString("To: " + to + "\r\n")
	b.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", subject) + "\r\n")
	b.WriteString("Date: " + n.cfg.Now().UTC().Format(time.RFC1123Z) + "\r\n")
	boundary := make([]byte, 16)
	if _, err := rand.Read(boundary); err != nil {
		return fmt.Errorf("smtp boundary: %w", err)
	}
	bd := "berth-" + hex.EncodeToString(boundary)
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=\"" + bd + "\"\r\n")
	b.WriteString("Auto-Submitted: auto-generated\r\n\r\n")
	// Plain text first: clients show the last alternative they can render.
	for _, part := range [][2]string{{"text/plain", text}, {"text/html", html}} {
		b.WriteString("--" + bd + "\r\nContent-Type: " + part[0] + "; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		enc := base64.StdEncoding.EncodeToString([]byte(part[1]))
		for len(enc) > 76 {
			b.WriteString(enc[:76] + "\r\n")
			enc = enc[76:]
		}
		b.WriteString(enc + "\r\n")
	}
	b.WriteString("--" + bd + "--\r\n")
	if _, err := w.Write([]byte(b.String())); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp send: %w", err)
	}
	return cl.Quit()
}
