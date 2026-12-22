package gitea_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/gitea"
	"github.com/evumi/berth/internal/panel/gitea/giteatest"
	"github.com/evumi/berth/internal/panel/gitprovider"
)

const secret = "hook-secret"

func hdr(event, body string) http.Header {
	h := http.Header{}
	h.Set("X-Gitea-Signature", giteatest.Sign(secret, []byte(body)))
	h.Set("X-Gitea-Delivery", "d-1")
	h.Set("X-Gitea-Event", event)
	return h
}

func pushBody(ref, after, msg string) string {
	return fmt.Sprintf(`{"ref":%q,"after":%q,"head_commit":{"message":%q},
	"repository":{"id":7,"full_name":"acme/web","default_branch":"main"}}`, ref, after, msg)
}

func prBody(action, headSHA, headRepo string) string {
	return fmt.Sprintf(`{"action":%q,"number":9,"pull_request":{"number":9,"title":"Fix it","merged":true,"updated_at":"2026-01-15T13:00:05+01:00",
	"head":{"ref":"fix","sha":%q,"repo":%s},"base":{"ref":"main","repo":{"id":7,"full_name":"acme/web"}}}}`,
		action, headSHA, headRepo)
}

func TestParseSignature(t *testing.T) {
	body := pushBody("refs/heads/main", sha, "m")
	forgejo := http.Header{}
	forgejo.Set("X-Forgejo-Signature", giteatest.Sign(secret, []byte(body)))
	forgejo.Set("X-Forgejo-Delivery", "f-1")
	forgejo.Set("X-Forgejo-Event", "push")
	upper := hdr("push", body)
	upper.Set("X-Gitea-Signature", strings.ToUpper(upper.Get("X-Gitea-Signature")))
	noSig := hdr("push", body)
	noSig.Del("X-Gitea-Signature")
	notHex := hdr("push", body)
	notHex.Set("X-Gitea-Signature", "zz")
	wrongSecret := hdr("push", body)
	wrongSecret.Set("X-Gitea-Signature", giteatest.Sign("other", []byte(body)))

	for _, tc := range []struct {
		name   string
		h      http.Header
		body   string
		secret string
		bad    bool
	}{
		{"ok", hdr("push", body), body, secret, false},
		{"forgejo headers", forgejo, body, secret, false},
		{"uppercase hex still decodes", upper, body, secret, false},
		{"missing", noSig, body, secret, true},
		{"not hex", notHex, body, secret, true},
		{"wrong secret", wrongSecret, body, secret, true},
		{"tampered body", hdr("push", body), body + " ", secret, true},
		{"empty secret", hdr("push", body), body, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := gitea.ParseWebhook(tc.h, []byte(tc.body), tc.secret, "c1")
			if got := errors.Is(err, gitprovider.ErrBadSignature); got != tc.bad || (!tc.bad && err != nil) {
				t.Fatalf("err = %v, want bad signature %v", err, tc.bad)
			}
		})
	}
}

func TestParseDeliveryID(t *testing.T) {
	body := pushBody("refs/heads/main", sha, "m")
	for _, id := range []string{"", strings.Repeat("a", 129)} {
		h := hdr("push", body)
		h.Set("X-Gitea-Delivery", id)
		if _, err := gitea.ParseWebhook(h, []byte(body), secret, "c1"); err == nil {
			t.Errorf("delivery id of %d bytes accepted", len(id))
		}
	}
}

func TestParsePush(t *testing.T) {
	zeros := strings.Repeat("0", 40)
	for _, tc := range []struct {
		name    string
		body    string
		wantNil bool // no event
		wantErr bool
		msg     string
	}{
		{"branch", pushBody("refs/heads/feature/x", sha, "first line\nsecond"), false, false, "first line"},
		{"tag ignored", pushBody("refs/tags/v1", sha, "m"), true, false, ""},
		{"delete ignored", pushBody("refs/heads/main", zeros, "m"), true, false, ""},
		{"bad after", pushBody("refs/heads/main", "abc", "m"), false, true, ""},
		{"long message", pushBody("refs/heads/main", sha, strings.Repeat("é", 300)), false, false, strings.Repeat("é", 200)},
		{"malformed", `{`, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := gitea.ParseWebhook(hdr("push", tc.body), []byte(tc.body), secret, "c1")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			if d.ID != "d-1" || d.Event != "push" || d.PullRequest != nil || (d.Push == nil) != tc.wantNil {
				t.Fatalf("delivery = %+v", d)
			}
			if tc.wantNil {
				return
			}
			p := d.Push
			if p.ConnectionID != "c1" || p.RepoID != 7 || p.RepoFullName != "acme/web" || p.DefaultBranch != "main" ||
				p.SHA != sha || p.Message != tc.msg || !p.PushedAt.IsZero() {
				t.Fatalf("push = %+v", p)
			}
			if tc.name == "branch" && p.Branch != "feature/x" {
				t.Fatalf("branch = %q", p.Branch)
			}
		})
	}
}

func TestParsePushLastCommitMessage(t *testing.T) {
	body := fmt.Sprintf(`{"ref":"refs/heads/main","after":%q,"commits":[{"message":"a"},{"message":"b\nc"}],
	"repository":{"id":7,"full_name":"acme/web","default_branch":"main"}}`, sha)
	d, err := gitea.ParseWebhook(hdr("push", body), []byte(body), secret, "c1")
	if err != nil || d.Push == nil || d.Push.Message != "b" {
		t.Fatalf("d = %+v, err %v", d, err)
	}
}

func TestParsePullRequest(t *testing.T) {
	same := `{"id":7,"full_name":"acme/web"}`
	fork := `{"id":55,"full_name":"eve/web"}`
	for _, tc := range []struct {
		action, headRepo string
		want             string // "" = ignored
		fork             bool
	}{
		{"opened", same, gitprovider.ActionOpened, false},
		{"reopened", same, gitprovider.ActionReopened, false},
		{"synchronized", same, gitprovider.ActionSynchronize, false},
		{"closed", same, gitprovider.ActionClosed, false},
		{"opened", fork, gitprovider.ActionOpened, true},
		{"opened", "null", gitprovider.ActionOpened, true}, // deleted head repository
		{"labeled", same, "", false},
		{"edited", same, "", false},
		{"assigned", same, "", false},
	} {
		t.Run(tc.action+"/"+tc.headRepo, func(t *testing.T) {
			body := prBody(tc.action, sha, tc.headRepo)
			d, err := gitea.ParseWebhook(hdr("pull_request", body), []byte(body), secret, "c1")
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if d.PullRequest != nil || d.Push != nil {
					t.Fatalf("ignored action produced %+v", d)
				}
				return
			}
			pr := d.PullRequest
			if pr == nil || pr.Action != tc.want || pr.ConnectionID != "c1" || pr.RepoID != 7 ||
				pr.RepoFullName != "acme/web" || pr.Number != 9 || pr.Title != "Fix it" ||
				pr.HeadSHA != sha || pr.HeadRef != "fix" || !pr.Merged || pr.FromFork() != tc.fork ||
				!pr.UpdatedAt.Equal(time.Date(2026, 1, 15, 12, 0, 5, 0, time.UTC)) {
				t.Fatalf("pr = %+v", pr)
			}
		})
	}
}

func TestParsePullRequestEdgeCases(t *testing.T) {
	// The event-type header marks a synchronize when the payload action is absent.
	body := prBody("", sha, `{"id":7,"full_name":"acme/web"}`)
	h := hdr("pull_request", body)
	h.Set("X-Gitea-Event-Type", "pull_request_sync")
	if d, err := gitea.ParseWebhook(h, []byte(body), secret, "c1"); err != nil || d.PullRequest == nil ||
		d.PullRequest.Action != gitprovider.ActionSynchronize {
		t.Fatalf("d = %+v, err %v", d, err)
	}

	// The top-level number is preferred; the nested one is the fallback.
	body = strings.Replace(prBody("opened", sha, "null"), `"number":9,"pull_request"`, `"pull_request"`, 1)
	if d, err := gitea.ParseWebhook(hdr("pull_request", body), []byte(body), secret, "c1"); err != nil || d.PullRequest.Number != 9 {
		t.Fatalf("d = %+v, err %v", d, err)
	}

	for name, body := range map[string]string{
		"bad head sha": prBody("opened", "xyz", "null"),
		"malformed":    `{`,
	} {
		if _, err := gitea.ParseWebhook(hdr("pull_request", body), []byte(body), secret, "c1"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestParseIgnoredEvents(t *testing.T) {
	body := `{"zen":"hi"}`
	for _, ev := range []string{"ping", "issue_comment", "create", ""} {
		d, err := gitea.ParseWebhook(hdr(ev, body), []byte(body), secret, "c1")
		if err != nil || d.Push != nil || d.PullRequest != nil || d.ID != "d-1" {
			t.Errorf("%q: d = %+v, err %v", ev, d, err)
		}
	}
}
