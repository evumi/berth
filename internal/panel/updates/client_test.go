package updates

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestDownloadFailureDoesNotExposeSignedRedirectURL(t *testing.T) {
	const signedQuery = "private-signed-asset-query-123456"
	unreachable := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	destination := unreachable.URL + "/private/release.tar.gz?sig=" + signedQuery
	unreachable.Close()
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination, http.StatusFound)
	}))
	defer api.Close()
	c := &Client{HTTP: api.Client(), ReleaseURL: api.URL}
	var out bytes.Buffer
	err := c.Download(context.Background(), Asset{PublicTag: "v0.0.1", Name: SumsAsset}, &out, 1<<20)
	var ce *CheckError
	if !errors.As(err, &ce) || ce.Code != CodeNetwork {
		t.Fatalf("failure classification: %v", err)
	}
	if strings.Contains(err.Error(), signedQuery) || strings.Contains(err.Error(), destination) || strings.Contains(err.Error(), "http://") {
		t.Fatalf("signed URL leaked: %v", err)
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&url.Error{URL: destination, Err: context.DeadlineExceeded}, "timed out"},
		{&url.Error{URL: destination, Err: context.Canceled}, "cancelled"},
	} {
		if got := safeRequestError("GitHub", tc.err); !strings.Contains(got.Msg, tc.want) || strings.Contains(got.Msg, signedQuery) {
			t.Fatalf("unsafe classification: %v", got)
		}
	}
}

func testClient(f *fakeReleases) *Client { return &Client{HTTP: f.api.Client(), ReleaseURL: f.api.URL} }
