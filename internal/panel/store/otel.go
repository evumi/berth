package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// OTelStore is the org-scoped part of OpenTelemetry export destinations (embedded in OrgStore).
// Per-org trace and RED metric databases live separately under <DataDir>/otel/<org-slug>/.
type OTelStore interface {
	OTelDestinations(ctx context.Context) ([]core.OTelDestination, error)
	OTelDestination(ctx context.Context, id string) (*core.OTelDestination, error)
	OTelDestinationHeaders(ctx context.Context, id string) (SealedSecret, error)
	CreateOTelDestination(ctx context.Context, d *core.OTelDestination, headers SealedSecret) error
	UpdateOTelDestination(ctx context.Context, d *core.OTelDestination, headers *SealedSecret) error
	DeleteOTelDestination(ctx context.Context, id string) error
	PutOTelDestinationDelivery(ctx context.Context, id string, lastSuccess, lastError time.Time, errorClass string) error
}

// OTelSystemStore is the cross-org part needed by the panel's OTel coordinator (embedded in SystemStore).
type OTelSystemStore interface {
	AllOTelDestinations(ctx context.Context) ([]core.OTelDestination, error)
}
