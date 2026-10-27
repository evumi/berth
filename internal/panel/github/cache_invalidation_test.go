package github_test

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/github/githubtest"
)

type cacheTransport func(*http.Request) (*http.Response, error)

func (f cacheTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInFlightGitHubCacheCannotSurviveInvalidation(t *testing.T) {
	for _, operation := range []string{"token", "repositories"} {
		for _, invalidate := range []string{"forget", "credentials"} {
			t.Run(operation+"/"+invalidate, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				gh := githubtest.New(t)
				gh.AddInstallation(100, "evumi", time.Now(), githubtest.Repo{ID: 11, FullName: "evumi/berth"})
				entered, release := make(chan struct{}), make(chan struct{})
				var blocked atomic.Bool
				httpClient := &http.Client{Transport: cacheTransport(func(r *http.Request) (*http.Response, error) {
					resp, err := http.DefaultTransport.RoundTrip(r)
					match := strings.HasSuffix(r.URL.Path, "/access_tokens")
					if operation == "repositories" {
						match = r.URL.Path == "/installation/repositories"
					}
					if match && blocked.CompareAndSwap(false, true) {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
						}
					}
					return resp, err
				})}
				credentials := &github.Credentials{AppID: gh.AppID, PrivateKey: gh.Key, WebhookSecret: "test"}
				app := github.New(github.Config{AppID: gh.AppID, PrivateKey: gh.Key, WebhookSecret: "test", APIURL: gh.URL, HTTPClient: httpClient})
				call := func() error {
					if operation == "repositories" {
						_, err := app.InstallationRepos(ctx, 100)
						return err
					}
					token, err := app.InstallationToken(ctx, 100, []int64{11}, github.PermClone)
					if err != nil && token != "" {
						t.Error("invalidated call returned a token")
					}
					return err
				}
				done := make(chan error, 1)
				go func() { done <- call() }()
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("request did not start")
				}
				if invalidate == "forget" {
					app.Forget(100)
				} else {
					app.SetCredentials(credentials)
				}
				close(release)
				if err := <-done; err == nil {
					t.Fatal("invalidated result returned as usable")
				}
				if err := call(); err != nil {
					t.Fatal(err)
				}
				if len(gh.TokenRequests()) != 2 {
					t.Fatal("old in-flight token was reinserted into cache")
				}
			})
		}
	}
}
