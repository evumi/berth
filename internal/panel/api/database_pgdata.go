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

// checkDatabaseCredentialVariable rejects control characters (and invalid PG usernames) on
// credential variables that apply to a database service so they cannot inject directives into
// member or proxy startup config files.
func checkDatabaseCredentialVariable(ctx context.Context, os store.OrgStore, projectID, serviceID, key, value, field string) error {
	switch key {
	case "POSTGRES_USER", "POSTGRES_PASSWORD", "MYSQL_USER", "MYSQL_PASSWORD", "MYSQL_ROOT_PASSWORD", "REDIS_PASSWORD", "MONGO_INITDB_ROOT_USERNAME", "MONGO_INITDB_ROOT_PASSWORD", "MONGO_REPLICA_KEY", "MONGO_INITDB_DATABASE":
	default:
		return nil
	}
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
		if !databases.IsDatabase(svc) || svc.Platform != "" {
			continue
		}
		if err := databases.ValidateCredentialVariable(svc.Source.DatabaseKind, key, value); err != nil {
			return invalid(field, err.Error())
		}
	}
	return nil
}
