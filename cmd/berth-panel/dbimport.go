package main

// ---- database dump imports (owner: data; ARCHITECTURE "Database import") ----

import (
	"context"
	"flag"
	"io"
	"log/slog"
	"path/filepath"

	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/dbimport"
	"github.com/evumi/berth/internal/panel/store"
)

type importFlags struct {
	dir          string
	maxBytes     int64
	orgMaxBytes  int64
	totalBytes   int64
	minFreeBytes int64
	allowPrivate bool
}

func (f *importFlags) register() {
	flag.StringVar(&f.dir, "import-dir", "", "staging directory of database dump imports (default <data-dir>/imports)")
	flag.Int64Var(&f.maxBytes, "import-max-bytes", dbimport.DefaultMaxBytes, "largest database dump a user may import, in bytes")
	flag.Int64Var(&f.orgMaxBytes, "import-org-max-bytes", dbimport.DefaultOrgMaxBytes, "staged database dumps one organization may hold at once, in bytes")
	flag.Int64Var(&f.totalBytes, "import-total-max-bytes", dbimport.DefaultTotalMaxBytes, "staged database dumps the panel holds at once, in bytes")
	flag.Int64Var(&f.minFreeBytes, "import-min-free-bytes", dbimport.DefaultMinFreeBytes,
		"free space staging database dumps must leave on the import directory's disk, in bytes")
	flag.BoolVar(&f.allowPrivate, "import-allow-private", false,
		"let import URLs resolve to loopback/private/mesh/panel-host addresses (development only)")
}

// importOffers adapts agentsrv.Server to dbimport.Transfers.
type importOffers struct{ srv *agentsrv.Server }

func (o importOffers) OfferImport(ctx context.Context, nodeID string, open func() (io.ReadCloser, error)) (dbimport.Offer, error) {
	off, err := o.srv.OfferImport(ctx, nodeID, open)
	if err != nil {
		return dbimport.Offer{}, err
	}
	return dbimport.Offer{ID: off.ID, Token: off.Token, Delivered: off.Delivered, Release: off.Release}, nil
}

func newImports(f importFlags, dataDir, publicIP string, db store.Store, data *p2, srv *agentsrv.Server, log *slog.Logger) *dbimport.Manager {
	return dbimport.New(importConfig(f, dataDir, publicIP, log), db, data.dbs, data.backups, srv.Registry(), importOffers{srv})
}

// importConfig: publicIP joins the interface addresses as "the panel itself", because behind
// cloud NAT an import URL naming the panel's public address would otherwise hairpin back to it.
func importConfig(f importFlags, dataDir, publicIP string, log *slog.Logger) dbimport.Config {
	dir := f.dir
	if dir == "" {
		dir = filepath.Join(dataDir, "imports")
	}
	return dbimport.Config{Dir: dir, MaxBytes: f.maxBytes, OrgMaxBytes: f.orgMaxBytes, TotalMaxBytes: f.totalBytes,
		MinFreeBytes: f.minFreeBytes, AllowPrivateURLs: f.allowPrivate, LocalAddrs: hostAddrsWith(publicIP), Log: log.With("component", "dbimport")}
}

// ---- end database dump imports ----
