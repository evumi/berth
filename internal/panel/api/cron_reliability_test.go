package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/evumi/berth/internal/panel/capabilities"
)

func TestUnknownDurabilityDisablesAutomaticHTTPRetries(t *testing.T) {
	s := &server{}
	for _, tc := range []struct{ code, retry string }{
		{"durability_unknown", "false"},
		{"unavailable", ""},
	} {
		r := httptest.NewRequest(http.MethodPost, "/queues/messages", nil)
		w := httptest.NewRecorder()
		s.writeError(w, r, fmt.Errorf("publish: %w", &capabilities.Error{Status: http.StatusServiceUnavailable, Code: tc.code, Message: "unconfirmed"}))
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("x-should-retry") != tc.retry {
			t.Fatalf("%s status=%d retry=%q", tc.code, w.Code, w.Header().Get("x-should-retry"))
		}
	}
}
