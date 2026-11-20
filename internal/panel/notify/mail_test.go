package notify

import (
	"context"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mailParts decodes a captured multipart/alternative message into its text and HTML parts.
func mailParts(t *testing.T, data string) (plain, html string) {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/alternative" {
		t.Fatalf("content type %q %v", mt, err)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(p)
		dec, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(strings.TrimSpace(string(raw)), "\r\n", ""))
		if err != nil {
			t.Fatal(err)
		}
		switch ct, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type")); ct {
		case "text/plain":
			plain = string(dec)
		case "text/html":
			html = string(dec)
		}
	}
	if plain == "" || html == "" {
		t.Fatal("missing alternative")
	}
	return plain, html
}

type fakeMailer struct{ to, subject, text, html string }

func (*fakeMailer) Configured(context.Context) bool { return true }
func (m *fakeMailer) SendHTML(_ context.Context, to, subject, text, html string) error {
	m.to, m.subject, m.text, m.html = to, subject, text, html
	return nil
}

func TestAlertEmailBothVersions(t *testing.T) {
	ctx := context.Background()
	fm := &fakeMailer{}
	f := setup(t, Config{Mailer: fm})
	f.n.PanelURL = func() string { return "https://berth.example.com" }
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "email", Target: "ops@example.com"}}); err != nil {
		t.Fatal(err)
	}
	f.n.Notify(Event{Kind: DeploymentFailed, OrgID: f.org, Project: "shop", Service: "web", ServiceID: "svc_1", Environment: "production", DeploymentID: "dep_8f3"})
	f.n.Wait()
	if fm.to != "ops@example.com" || fm.subject == "" {
		t.Fatalf("mail %+v", fm)
	}
	for _, s := range []string{"shop", "web", "production", "dep_8f3", "View: https://berth.example.com/o/" + f.org + "/services/svc_1", "You are receiving this because"} {
		if !strings.Contains(fm.text, s) {
			t.Errorf("text missing %q:\n%s", s, fm.text)
		}
	}
	for _, s := range []string{"#f54b45", "dep_8f3", `href="https://berth.example.com/o/`, ">View</a>", "berth.example.com</td>"} {
		if !strings.Contains(fm.html, s) {
			t.Errorf("html missing %q", s)
		}
	}
	if strings.Contains(fm.text, "----") {
		t.Error("alert emails have a single language")
	}
}

func TestAlertEmailChineseResolvedNoLink(t *testing.T) {
	ctx := context.Background()
	fm := &fakeMailer{}
	f := setup(t, Config{Mailer: fm})
	if _, err := f.n.Put(ctx, f.org, "zh", []ChannelInput{{Kind: "email", Target: "ops@example.com"}}); err != nil {
		t.Fatal(err)
	}
	f.n.Notify(Event{Kind: HTTPErrors, State: StateResolved, OrgID: f.org, Service: "web", ServiceID: "svc_1", Value: 1.5, Threshold: 5})
	f.n.Wait()
	for _, s := range []string{"服务: web", "当前值: 1.5", "阈值: 5", "时间: ", "你收到这封邮件，是因为"} {
		if !strings.Contains(fm.text, s) {
			t.Errorf("text missing %q:\n%s", s, fm.text)
		}
	}
	if strings.Contains(fm.text, "查看") || strings.Contains(fm.html, "<a ") {
		t.Error("no panel url, so no button")
	}
	if !strings.Contains(fm.html, "#00b489") || strings.Contains(fm.html, "#f54b45") {
		t.Error("resolved alert should carry the success dot")
	}
}

func TestAlertDot(t *testing.T) {
	for _, tc := range []struct {
		e    Event
		want string
	}{
		{Event{Kind: DeploymentFailed}, "danger"},
		{Event{Kind: HTTPErrors, State: StateFiring}, "danger"},
		{Event{Kind: HTTPErrors, State: StateResolved}, "success"},
		{Event{Kind: DeploymentLive}, ""},
	} {
		if got := string(alertDot(tc.e)); got != tc.want {
			t.Errorf("%+v: %q", tc.e, got)
		}
	}
}

// With BERTH_EMAIL_SAMPLES set to a directory this writes a rendered alert email there, for
// opening in a browser. It is skipped otherwise.
func TestWriteAlertEmailSample(t *testing.T) {
	dir := os.Getenv("BERTH_EMAIL_SAMPLES")
	if dir == "" {
		t.Skip("BERTH_EMAIL_SAMPLES not set")
	}
	fm := &fakeMailer{}
	f := setup(t, Config{Mailer: fm})
	f.n.PanelURL = func() string { return "https://berth.acme.dev" }
	if _, err := f.n.Put(context.Background(), f.org, "zh", []ChannelInput{{Kind: "email", Target: "ops@example.com"}}); err != nil {
		t.Fatal(err)
	}
	f.n.Notify(Event{Kind: DeploymentFailed, OrgID: f.org, Project: "acme-shop", Service: "web", ServiceID: "svc_1", Environment: "production", DeploymentID: "dep_8f3"})
	f.n.Wait()
	if err := os.WriteFile(filepath.Join(dir, "6-alert.html"), []byte(fm.html), 0o644); err != nil {
		t.Fatal(err)
	}
}
