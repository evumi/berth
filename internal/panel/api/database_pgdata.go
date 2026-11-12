package api

import (
	"context"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// checkPGDATAVariable refuses a PGDATA variable that would apply to a PostgreSQL database
// (serviceID, or every service of the project when ""): a catalog database's data directory is
// panel-owned, and an older database's may only stay under its data mount, or its data would
// leave the volume. Deploys enforce the same (databases.MemberDataEnv), whatever wrote it.
func checkPGDATAVariable(ctx context.Context, os store.OrgStore, projectID, serviceID, value, field string) error {
	var svcs []core.Service
	if serviceID != "" {
		svc, err := os.Service(ctx, serviceID)
		if err != nil {
			return err
		}
		svcs = []core.Service{*svc}
	} else {
		all, err := os.Services(ctx, projectID)
		if err != nil {
			return err
		}
		svcs = all
	}
	for i := range svcs {
		svc := &svcs[i]
		if !databases.IsDatabase(svc) || svc.Source.DatabaseKind != "postgres" || svc.Platform != "" {
			continue
		}
		if svc.Source.DatabaseDataDir != "" {
			return invalid(field, "Berth sets PGDATA for the PostgreSQL database "+svc.Name+" ("+svc.Source.DatabaseDataDir+"); it cannot be a variable")
		}
		if !databases.UnderDataMount(svc, value) {
			return invalid(field, "PGDATA of the PostgreSQL database "+svc.Name+" must stay on its volume, under its data mount")
		}
	}
	return nil
}
