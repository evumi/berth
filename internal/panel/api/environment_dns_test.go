package api

import (
	"context"
	"testing"
)

func testServiceHostname(t *testing.T, h *harness, org, service, environment string) string {
	t.Helper()
	e, err := h.db.Org(org).Environment(context.Background(), environment)
	if err != nil {
		t.Fatal(err)
	}
	return e.ServiceHostname(service)
}
