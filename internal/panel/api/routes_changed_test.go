package api

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type slowRoutes struct{ order *[]string }

func (r slowRoutes) RefreshRoutes(context.Context) error {
	time.Sleep(2 * routesChangedWait)
	*r.order = append(*r.order, "routes")
	return errors.New("push to an ingress node failed")
}

func (r slowRoutes) DomainsChanged() { *r.order = append(*r.order, "certs") }

// The request stops waiting for a slow push, but its failure is still logged and certificates
// are asked for only once the routes had their chance to arrive.
func TestSlowRoutePushIsLoggedAndPrecedesCertificates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var order []string
		var log strings.Builder
		r := slowRoutes{&order}
		s := &server{d: Deps{Routes: r, Certs: r}, log: slog.New(slog.NewTextHandler(&log, nil))}
		if warn := s.routesChanged(context.Background()); warn == "" {
			t.Error("no warning although the push had not finished")
		}
		time.Sleep(2 * routesChangedWait)
		synctest.Wait()
		if !strings.Contains(log.String(), "push to an ingress node failed") {
			t.Errorf("the failed push was not logged: %q", log.String())
		}
		if strings.Join(order, ",") != "routes,certs" {
			t.Errorf("order = %v, want routes before certs", order)
		}
	})
}
