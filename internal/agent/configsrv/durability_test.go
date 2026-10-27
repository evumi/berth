package configsrv

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/queues"
)

func TestDurabilityUnknownResponse(t *testing.T) {
	w := httptest.NewRecorder()
	engineErr(w, queues.ErrDurabilityUnknown)
	if w.Code != 503 || !strings.Contains(w.Body.String(), `"code":"durability_unknown"`) ||
		!strings.Contains(w.Body.String(), "same dedup_id") || w.Header().Get("X-Should-Retry") != "false" {
		t.Fatalf("status=%d body=%s headers=%v", w.Code, w.Body.String(), w.Header())
	}
}
