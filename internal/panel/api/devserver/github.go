//go:build devserver

package main

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/github/githubtest"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// fakeGitHubPrefix is where --fake-github serves the fake GitHub (API and browser pages) on the
// devserver's own listener, so the e2e browser can walk "create app → install → authorize"
// without reaching github.com.
const fakeGitHubPrefix = "/__github"

type devSealer struct{ box *secrets.Box }

func (s devSealer) Seal(id string, p []byte) ([]byte, []byte, error) { return s.box.SealCertKey(id, p) }
func (s devSealer) Open(id string, c, n []byte) ([]byte, error)      { return s.box.OpenCertKey(id, c, n) }

type noEvents struct{}

func (noEvents) Push(context.Context, string, github.PushEvent) error               { return nil }
func (noEvents) PullRequest(context.Context, string, github.PullRequestEvent) error { return nil }

// newDevGitHub wires the GitHub App the way berth-panel does without --github-app-id: no app
// until a platform admin creates one from the UI. ghURL is GitHub's address (the in-process
// fake, or an emulator); mux gets the fake when fake is true.
func newDevGitHub(ctx context.Context, db *sqlite.DB, box *secrets.Box, addr, ghURL string, fake bool, mux *http.ServeMux, log *slog.Logger) (*github.App, *github.Settings, http.Handler, error) {
	if fake {
		f, err := githubtest.NewHandler(4242)
		if err != nil {
			return nil, nil, nil, err
		}
		f.Slug = "berth-dev"
		mux.Handle(fakeGitHubPrefix+"/", http.StripPrefix(fakeGitHubPrefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("X-Fake-Prefix", fakeGitHubPrefix)
			f.ServeHTTP(w, r)
		})))
		ghURL = "http://" + addr + fakeGitHubPrefix
	}
	ghURL = strings.TrimRight(ghURL, "/")
	app := github.New(github.Config{APIURL: ghURL, WebURL: ghURL, Log: log})
	set := &github.Settings{App: app, Store: db.System(), Sealer: devSealer{box}, Log: log}
	if err := set.Load(ctx); err != nil {
		return nil, nil, nil, err
	}
	return app, set, &github.Webhook{App: app, Store: db, Handler: noEvents{}, Log: log}, nil
}
