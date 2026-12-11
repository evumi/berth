package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/coldarchive"
	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
)

// archiveCommand implements operator CLI commands for Step 2 cold Parquet archives:
//
//	berth-panel archive status    --data-dir <dir>
//	berth-panel archive export    --data-dir <dir> --org <slug> --dataset otel-traces|waf-events --from YYYY-MM-DD --to YYYY-MM-DD --out <dir> [--key-file <path>]
//	berth-panel archive sync-down --data-dir <dir> [--org <slug>] [--database-url <postgres-dsn>]
func archiveCommand(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: berth-panel archive <status|export|sync-down> [flags]")
	}
	sub := args[0]
	fs := flag.NewFlagSet("archive "+sub, flag.ContinueOnError)
	fs.SetOutput(out)
	dataDir := fs.String("data-dir", "/var/lib/berth/panel", "panel data directory")
	dbURL := fs.String("database-url", os.Getenv("BERTH_DATABASE_URL"), "optional PostgreSQL DSN when panel runs on PostgreSQL")
	orgSlug := fs.String("org", "", "organization slug")
	dataset := fs.String("dataset", "", "dataset to export: otel-traces or waf-events")
	fromDay := fs.String("from", "", "start UTC date (YYYY-MM-DD, inclusive)")
	toDay := fs.String("to", "", "end UTC date (YYYY-MM-DD, inclusive)")
	outDir := fs.String("out", "", "export output directory for decrypted .parquet files")
	keyFile := fs.String("key-file", "", "optional raw 32-byte archive decryption key file (when exporting offline without master.key/DB)")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected archive command arguments")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()

	switch sub {
	case "status":
		st, err := coldarchive.Status(*dataDir)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(map[string]any{"orgs": st})

	case "export":
		if strings.TrimSpace(*orgSlug) == "" {
			return errors.New("--org is required")
		}
		if err := telemetry.ValidateOrgSlug(*orgSlug); err != nil {
			return err
		}
		if err := coldarchive.ValidateDataset(*dataset); err != nil {
			return err
		}
		if *fromDay != "" {
			if _, err := coldarchive.ValidateDayUTC(*fromDay); err != nil {
				return err
			}
		}
		if *toDay != "" {
			if _, err := coldarchive.ValidateDayUTC(*toDay); err != nil {
				return err
			}
		}
		rawOut := strings.TrimSpace(*outDir)
		if rawOut == "" {
			return errors.New("--out directory is required")
		}
		cleanOut := filepath.Clean(rawOut)
		if st, err := os.Lstat(cleanOut); err == nil && st.Mode()&os.ModeSymlink != 0 {
			return errors.New("--out directory cannot be a symlink")
		}
		if err := os.MkdirAll(cleanOut, 0o700); err != nil {
			return err
		}

		mgr, cleanup, err := openColdArchiveCLI(ctx, *dataDir, *dbURL, *keyFile)
		if err != nil {
			return err
		}
		defer cleanup()

		parts, err := mgr.ListOrgPartitions(ctx, "", *orgSlug, *dataset)
		if err != nil {
			return err
		}
		dayCounts := map[string]int{}
		for _, p := range parts {
			if (*fromDay != "" && p.DayUTC < *fromDay) || (*toDay != "" && p.DayUTC > *toDay) {
				continue
			}
			dayCounts[p.DayUTC]++
		}
		exported := []string{}
		for _, p := range parts {
			if *fromDay != "" && p.DayUTC < *fromDay {
				continue
			}
			if *toDay != "" && p.DayUTC > *toDay {
				continue
			}
			if err := coldarchive.ValidateDataset(p.Dataset); err != nil {
				return err
			}
			if _, err := coldarchive.ValidateDayUTC(p.DayUTC); err != nil {
				return err
			}
			if err := coldarchive.ValidatePartName(p.Part); err != nil {
				return err
			}
			partStem := strings.TrimSuffix(strings.TrimSuffix(p.Part, ".berth"), ".parquet")
			dstName := fmt.Sprintf("%s-%s-%s.parquet", *orgSlug, *dataset, p.DayUTC)
			if dayCounts[p.DayUTC] > 1 || (partStem != "" && partStem != "part-0001") {
				dstName = fmt.Sprintf("%s-%s-%s-%s.parquet", *orgSlug, *dataset, p.DayUTC, partStem)
			}
			dstPath := filepath.Join(cleanOut, dstName)
			if st, err := os.Lstat(dstPath); err == nil && st.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to overwrite symlink at %s", dstPath)
			}
			f, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			_, expErr := mgr.ExportPartition(ctx, p.OrgID, *orgSlug, p.Dataset, p.DayUTC, p.Part, true, f)
			if expErr == nil {
				expErr = f.Sync()
			}
			cerr := f.Close()
			if expErr != nil || cerr != nil {
				_ = os.Remove(dstPath)
				if errors.Is(expErr, core.ErrNotFound) {
					// All rows in this partition were filtered by pending service purges; skip cleanly.
					continue
				}
				if expErr != nil {
					return expErr
				}
				return cerr
			}
			exported = append(exported, dstPath)
		}
		return json.NewEncoder(out).Encode(map[string]any{"exported": exported, "count": len(exported)})

	case "sync-down":
		mgr, telMgr, db, cleanup, err := openFullColdArchiveCLI(ctx, *dataDir, *dbURL)
		if err != nil {
			return err
		}
		defer cleanup()
		cfg, err := telMgr.Settings(ctx)
		if err != nil {
			return err
		}
		orgs, err := db.System().ListOrgs(ctx)
		if err != nil {
			return err
		}
		total := 0
		for _, o := range orgs {
			if *orgSlug != "" && o.Slug != *orgSlug {
				continue
			}
			n, err := mgr.SyncDownOrg(ctx, o.ID, o.Slug, cfg)
			if err != nil {
				return fmt.Errorf("sync-down %s: %w", o.Slug, err)
			}
			total += n
		}
		return json.NewEncoder(out).Encode(map[string]any{"downloaded": total})

	default:
		return fmt.Errorf("unknown archive subcommand %q (expected status, export, or sync-down)", sub)
	}
}

func openColdArchiveCLI(ctx context.Context, dataDir, dbURL, keyFile string) (*coldarchive.Manager, func(), error) {
	if keyFile != "" {
		key, err := disaster.ReadKey(keyFile)
		if err != nil {
			return nil, nil, err
		}
		mgr := coldarchive.New(coldarchive.Config{
			DataDir:     dataDir,
			KeyOverride: key,
		})
		return mgr, func() { clear(key) }, nil
	}
	mgr, _, _, cleanup, err := openFullColdArchiveCLI(ctx, dataDir, dbURL)
	return mgr, cleanup, err
}

func openFullColdArchiveCLI(ctx context.Context, dataDir, dbURL string) (*coldarchive.Manager, *telemetry.Manager, store.Store, func(), error) {
	db, err := openStore(ctx, dataDir, dbURL)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	box, err := secrets.Open(filepath.Join(dataDir, "master.key"), db.System())
	if err != nil {
		_ = db.Close()
		return nil, nil, nil, nil, err
	}
	telMgr := telemetry.NewManager(telemetry.ManagerConfig{
		MainStore: db,
		Box:       box,
	})
	mgr := coldarchive.New(coldarchive.Config{
		DataDir:   dataDir,
		MainStore: db,
		Telemetry: telMgr,
		Box:       box,
	})
	return mgr, telMgr, db, func() { _ = db.Close() }, nil
}
