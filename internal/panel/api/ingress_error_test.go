package api

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
)

func TestIngressPreflightErrorShowsActionableMessage(t *testing.T) {
	err := mapError(fmt.Errorf("%w: %w", routing.ErrPanelLoopback, core.ErrInvalid))
	if err.Status != http.StatusUnprocessableEntity || err.Message != routing.ErrPanelLoopback.Error() {
		t.Fatalf("hidden preflight diagnosis: %+v", err)
	}
}
