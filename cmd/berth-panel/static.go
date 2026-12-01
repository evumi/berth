package main

import (
	"context"
	"io"

	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/deploy"
)

// staticTransferAdapter bridges *agentsrv.Server to deploy.StaticTransfer without an import cycle.
type staticTransferAdapter struct {
	srv *agentsrv.Server
}

func (a staticTransferAdapter) OfferStaticUpload(ctx context.Context, nodeID string) (*deploy.StaticUploadOffer, error) {
	o, err := a.srv.OfferStaticUpload(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	return &deploy.StaticUploadOffer{
		ID:      o.ID,
		Token:   o.Token,
		Result:  o.Result,
		Release: o.Release,
	}, nil
}

func (a staticTransferAdapter) OfferStaticFetch(ctx context.Context, nodeID string, open func() (io.ReadCloser, error)) (*deploy.StaticFetchOffer, error) {
	o, err := a.srv.OfferStaticFetch(ctx, nodeID, open)
	if err != nil {
		return nil, err
	}
	return &deploy.StaticFetchOffer{
		ID:      o.ID,
		Token:   o.Token,
		Release: o.Release,
	}, nil
}
