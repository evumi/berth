package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/headscale"
	"github.com/evumi/berth/internal/panel/store/backend"
)

type disasterFlags struct {
	keyFile, endpoint, bucket, region, prefix            string
	interval, retention                                  time.Duration
	allowHTTP                                            bool
	excludeTelemetry, includeHotTelemetry, includeColdArchive bool
}

func (f *disasterFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.keyFile, "dr-key-file", os.Getenv("BERTH_DR_KEY_FILE"), "independent 32-byte recovery key file outside the panel data directory")
	fs.StringVar(&f.endpoint, "dr-s3-endpoint", os.Getenv("BERTH_DR_S3_ENDPOINT"), "HTTPS origin for encrypted control-plane backups")
	fs.StringVar(&f.bucket, "dr-s3-bucket", os.Getenv("BERTH_DR_S3_BUCKET"), "control-plane backup bucket (empty disables scheduled DR backups)")
	fs.StringVar(&f.region, "dr-s3-region", os.Getenv("BERTH_DR_S3_REGION"), "backup bucket region")
	fs.StringVar(&f.prefix, "dr-s3-prefix", "berth-control-plane", "backup object prefix; a CA identity is appended")
	fs.DurationVar(&f.interval, "dr-interval", 24*time.Hour, "time between verified control-plane backups (minimum 1h)")
	fs.DurationVar(&f.retention, "dr-retention", 14*24*time.Hour, "retention of successfully uploaded control-plane backups")
	fs.BoolVar(&f.allowHTTP, "dr-allow-http", false, "allow plaintext HTTP to an operator-controlled local test object store")
	fs.BoolVar(&f.excludeTelemetry, "dr-exclude-telemetry", os.Getenv("BERTH_DR_EXCLUDE_TELEMETRY") == "1", "exclude warm 3-year telemetry shards from scheduled DR backups")
	fs.BoolVar(&f.includeHotTelemetry, "dr-include-hot-telemetry", os.Getenv("BERTH_DR_INCLUDE_HOT_TELEMETRY") == "1", "also include active hot telemetry working databases (hot.db, otel metrics.db/traces.db) in scheduled DR backups")
	fs.BoolVar(&f.includeColdArchive, "dr-include-cold-archive", os.Getenv("BERTH_DR_INCLUDE_COLD_ARCHIVE") == "1", "also include local cold Parquet raw detail archives (<DataDir>/archive/) in scheduled DR backups")
}

func (f disasterFlags) config(dataDir string, log *slog.Logger) (*disaster.Config, error) {
	if f.keyFile == "" && f.endpoint == "" && f.bucket == "" {
		return nil, nil
	}
	r, err := disaster.NewS3(disaster.Target{Endpoint: f.endpoint, Bucket: f.bucket, Region: f.region, Prefix: f.prefix, AllowHTTP: f.allowHTTP,
		AccessKey: os.Getenv("BERTH_DR_S3_ACCESS_KEY_ID"), SecretKey: os.Getenv("BERTH_DR_S3_SECRET_ACCESS_KEY"), SessionToken: os.Getenv("BERTH_DR_S3_SESSION_TOKEN")})
	if err != nil {
		return nil, err
	}
	c := &disaster.Config{
		DataDir:             dataDir,
		KeyFile:             f.keyFile,
		Version:             version,
		Prefix:              f.prefix,
		Interval:            f.interval,
		Retention:           f.retention,
		ExcludeTelemetry:    f.excludeTelemetry,
		IncludeHotTelemetry: f.includeHotTelemetry,
		IncludeColdArchive:  f.includeColdArchive,
		Remote:              r,
		Log:                 log,
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Recovery is deliberately an operator CLI, never a tenant HTTP API: its archives contain
// the master key and every organization's encrypted state.
func recoveryCommand(args []string, out io.Writer) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	command := args[0]
	if command == "retire" {
		return true, retireCommand(args[1:], out)
	}
	if command == "move-in" {
		return true, moveInCommand(args[1:], out)
	}
	if command == "move-headscale" {
		return true, moveHeadscaleCommand(args[1:], out)
	}
	if command == "headscale" {
		return true, headscale.Command(args[1:], out)
	}
	if command == "telemetry-backup" || command == "telemetry-restore" {
		return true, telemetryRecoveryCommand(command, args[1:], out)
	}
	if command == "archive" {
		return true, archiveCommand(args[1:], out)
	}
	if command != "backup" && command != "restore" && command != "recovery-key" {
		return false, nil
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(out)
	dataDir := fs.String("data-dir", "/var/lib/berth/panel", "source panel data directory")
	keyFile := fs.String("key-file", "", "private recovery key file; never pass key bytes on the command line")
	input := fs.String("input", "", "encrypted .bdr archive to restore")
	output := fs.String("output", "", "new archive file (backup) or new data directory (restore)")
	upload := fs.Bool("upload", false, "create, verify and upload using the --dr-* options and BERTH_DR_S3_* credentials")
	minEpoch := fs.Uint64("min-epoch", 0, "restore only: make the restored panel's epoch at least this. Needed when the archive is older than a later restore or panel move: the nodes then follow a higher epoch than this archive would get, refuse the restored panel, and it retires itself. Use the epoch the refusing panel logs as \"newer\", plus one")
	final := fs.Bool("final", false, "backup only: the last backup of a panel that moves to another machine. Retires the data directory first (the running panel stops and never serves from it again), waits for it to stop writing, then creates the archive. If the archive cannot be created the retirement is undone")
	excludeTelemetry := fs.Bool("exclude-telemetry", false, "backup only: exclude 3-year warm telemetry shards and keep control-plane data only")
	includeHotTelemetry := fs.Bool("include-hot-telemetry", false, "backup only: also include active hot telemetry working DBs (enabled automatically with --final)")
	includeColdArchive := fs.Bool("include-cold-archive", false, "backup only: also include local cold Parquet raw detail archives (<DataDir>/archive/)")
	var remote disasterFlags
	remote.register(fs)
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, nil
		}
		return true, err
	}
	if fs.NArg() != 0 {
		return true, errors.New("unexpected recovery command arguments")
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if *keyFile == "" {
		*keyFile = remote.keyFile
	}
	if *keyFile == "" {
		return true, errors.New("--key-file is required")
	}
	if command == "backup" {
		if err := backend.RequireSQLite(*dataDir, "berth-panel backup"); err != nil {
			return true, err
		}
	}
	if command == "recovery-key" {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return true, err
		}
		defer clear(key)
		f, err := os.OpenFile(*keyFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return true, err
		}
		_, err = f.Write(key)
		if err == nil {
			err = f.Sync()
		}
		cerr := f.Close()
		if err != nil {
			os.Remove(*keyFile)
			return true, err
		}
		if cerr != nil {
			return true, cerr
		}
		// Persist the new directory entry as well as the key bytes before reporting success.
		dir, err := os.Open(filepath.Dir(*keyFile))
		if err != nil {
			return true, err
		}
		err = dir.Sync()
		cerr = dir.Close()
		if err != nil {
			return true, err
		}
		if cerr != nil {
			return true, cerr
		}
		_, err = fmt.Fprintln(out, "Recovery key created. Keep an independent copy outside the panel host.")
		return true, err
	}
	if *final && (command != "backup" || *upload) {
		return true, errors.New("--final applies to a local backup (backup --output)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if command == "backup" && *upload {
		remote.keyFile = *keyFile
		if *excludeTelemetry {
			remote.excludeTelemetry = true
		}
		if *includeHotTelemetry {
			remote.includeHotTelemetry = true
		}
		if *includeColdArchive {
			remote.includeColdArchive = true
		}
		if remote.excludeTelemetry && remote.includeHotTelemetry {
			return true, errors.New("cannot combine --exclude-telemetry / --dr-exclude-telemetry with --include-hot-telemetry / --dr-include-hot-telemetry")
		}
		c, err := remote.config(*dataDir, nil)
		if err != nil {
			return true, err
		}
		if c == nil {
			return true, errors.New("DR upload configuration is required")
		}
		object, err := c.BackupOnce(ctx)
		if err != nil {
			return true, err
		}
		if !remote.includeColdArchive && disaster.HasLocalColdArchive(*dataDir) {
			fmt.Fprintln(os.Stderr, "Note: local cold Parquet archives exist under <data-dir>/archive/orgs/ and were not included; configure S3/R2 cold sync or pass --include-cold-archive / --dr-include-cold-archive to back them up.")
		}
		return true, json.NewEncoder(out).Encode(map[string]string{"object_key": object, "status": "verified"})
	}
	if *output == "" {
		return true, errors.New("--output must name a new file or directory")
	}
	key, err := disaster.ReadKey(*keyFile)
	if err != nil {
		return true, err
	}
	defer clear(key)
	var manifest disaster.Manifest
	if command == "backup" {
		if visited["dr-exclude-telemetry"] || visited["dr-include-hot-telemetry"] || visited["dr-include-cold-archive"] {
			return true, errors.New("--dr-exclude-telemetry, --dr-include-hot-telemetry, and --dr-include-cold-archive apply only with --upload (use --exclude-telemetry, --include-hot-telemetry, or --include-cold-archive for local backup)")
		}
		if err := disaster.ValidateKeyLocation(*dataDir, *keyFile); err != nil {
			return true, err
		}
		opts := disaster.CreateOptions{
			ExcludeTelemetry:    *excludeTelemetry,
			IncludeHotTelemetry: *includeHotTelemetry,
			IncludeColdArchive:  *includeColdArchive,
		}
		if opts.ExcludeTelemetry && opts.IncludeHotTelemetry {
			return true, errors.New("cannot combine --exclude-telemetry with --include-hot-telemetry")
		}
		if *final {
			if !opts.ExcludeTelemetry {
				opts.IncludeHotTelemetry = true
			}
			manifest, err = finalBackup(ctx, *dataDir, *output, key, opts)
		} else {
			manifest, err = disaster.CreateWithOptions(ctx, *dataDir, *output, key, version, opts)
		}
		if err == nil {
			// Stdout stays the manifest alone, for scripts that read it.
			fmt.Fprintln(os.Stderr, "Not in this archive, move them separately if the old machine goes away:", disaster.NotInBackup())
			if !opts.IncludeColdArchive && disaster.HasLocalColdArchive(*dataDir) {
				fmt.Fprintln(os.Stderr, "Note: local cold Parquet archives exist under <data-dir>/archive/orgs/ and were not included; configure S3/R2 cold sync or pass --include-cold-archive to back them up.")
			}
		}
	} else {
		if *input == "" {
			return true, errors.New("--input is required")
		}
		manifest, err = disaster.Restore(ctx, *input, *output, key)
		if err == nil && *minEpoch > manifest.Epoch {
			manifest.Epoch, err = disaster.RaiseEpoch(ctx, *output, *minEpoch)
		}
	}
	if err != nil {
		return true, err
	}
	return true, json.NewEncoder(out).Encode(manifest)
}

// finalBackup is "backup --final": the panel is retired before its last snapshot, so nothing is
// written after it and the old machine cannot bring the panel back (a reboot, systemd's
// restart). The lock is held while the archive is made: no panel can start in between.
func finalBackup(ctx context.Context, dataDir, output string, key []byte, opts disaster.CreateOptions) (disaster.Manifest, error) {
	if r, _ := disaster.Retired(dataDir); r != nil {
		return disaster.Manifest{}, errors.New("this data directory is already retired; restore its final backup, or run \"berth-panel retire --undo\" if the move was given up")
	}
	if err := disaster.Retire(dataDir, disaster.Retirement{At: time.Now().UTC(), Reason: "final backup: the panel moves to another machine"}); err != nil {
		return disaster.Manifest{}, fmt.Errorf("retire the panel: %w", err)
	}
	undo := func(cause error) (disaster.Manifest, error) {
		if err := disaster.Unretire(dataDir); err != nil {
			return disaster.Manifest{}, fmt.Errorf("%w; the retirement could not be undone (%v): run \"berth-panel retire --undo\"", cause, err)
		}
		return disaster.Manifest{}, fmt.Errorf("%w; the panel was not retired and starts again", cause)
	}
	fmt.Fprintln(os.Stderr, "Panel retired; waiting for it to stop writing.")
	unlock, err := disaster.WaitLock(ctx, dataDir, 2*time.Minute)
	if err != nil {
		return undo(err)
	}
	defer unlock()
	m, err := disaster.CreateWithOptions(ctx, dataDir, output, key, version, opts)
	if err != nil {
		return undo(err)
	}
	fmt.Fprintln(os.Stderr, "Final backup created. This data directory no longer runs a panel; restore the archive on the new machine and start the panel there.")
	return m, nil
}

// telemetryRecoveryCommand implements "berth-panel telemetry-backup" and
// "berth-panel telemetry-restore" so PostgreSQL panel deployments (which use pg_dump for control
// plane state) can back up and restore local 3-year warm telemetry shards with the same encryption.
func telemetryRecoveryCommand(command string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(out)
	dataDir := fs.String("data-dir", "/var/lib/berth/panel", "panel data directory containing telemetry/ and otel/")
	keyFile := fs.String("key-file", os.Getenv("BERTH_DR_KEY_FILE"), "private recovery key file; never pass key bytes on the command line")
	input := fs.String("input", "", "encrypted telemetry archive to restore")
	output := fs.String("output", "", "new telemetry archive file (telemetry-backup)")
	includeHot := fs.Bool("include-hot-telemetry", false, "telemetry-backup only: also include active hot telemetry DBs")
	includeCold := fs.Bool("include-cold-archive", false, "telemetry-backup only: also include local cold Parquet archives")
	overwrite := fs.Bool("overwrite", false, "telemetry-restore only: overwrite existing telemetry shards in --data-dir")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected telemetry recovery arguments")
	}
	if *keyFile == "" {
		return errors.New("--key-file is required")
	}
	key, err := disaster.ReadKey(*keyFile)
	if err != nil {
		return err
	}
	defer clear(key)
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	var m disaster.Manifest
	if command == "telemetry-backup" {
		if *output == "" {
			return errors.New("--output must name a new archive file")
		}
		if err := disaster.ValidateKeyLocation(*dataDir, *keyFile); err != nil {
			return err
		}
		m, err = disaster.CreateTelemetryArchive(ctx, *dataDir, *output, key, version, disaster.CreateOptions{
			IncludeHotTelemetry: *includeHot,
			IncludeColdArchive:  *includeCold,
		})
		if err == nil && !*includeCold && disaster.HasLocalColdArchive(*dataDir) {
			fmt.Fprintln(os.Stderr, "Note: local cold Parquet archives exist under <data-dir>/archive/orgs/ and were not included; configure S3/R2 cold sync or pass --include-cold-archive to include them.")
		}
	} else {
		if *input == "" {
			return errors.New("--input is required")
		}
		m, err = disaster.RestoreTelemetryArchive(ctx, *input, *dataDir, key, *overwrite)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(m)
}

// retireCommand is "berth-panel retire": mark a data directory as left by its panel, or with
// --undo give up a move whose new panel was never promoted.
func retireCommand(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("retire", flag.ContinueOnError)
	fs.SetOutput(out)
	dataDir := fs.String("data-dir", "/var/lib/berth/panel", "panel data directory")
	startHS := fs.Bool("start-headscale", false, "with --undo, after a panel move that took Headscale along: start the Headscale the move stopped on this machine although it cannot be told from here whether the move's target runs its copy. Only after making sure that it does not (on the target: docker rm -f <container>): two Headscales must never serve the same mesh")
	undo := fs.Bool("undo", false, "remove the retirement: only when the panel that replaced this one was never promoted. A promoted one makes this panel retire itself again as soon as a node reaches it")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected retire arguments")
	}
	if err := backend.RequireSQLite(*dataDir, "berth-panel retire"); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(*dataDir, "berth.db")); err != nil {
		return fmt.Errorf("%s is not a panel data directory: %w", *dataDir, err)
	}
	if *undo {
		// A panel move that took Headscale along stopped it here at the switch. It is started
		// again only when the move's target does not run its copy: asked before anything changes.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		stopped, err := checkUndoHeadscale(ctx, *dataDir, mobyHeadscale{}, *startHS, headscaleAnswersAt)
		if err != nil {
			return err
		}
		if err := disaster.Unretire(*dataDir); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "Retirement removed. The panel serves from this directory again when it is started."); err != nil {
			return err
		}
		if !stopped {
			return nil
		}
		return restartStoppedHeadscale(ctx, *dataDir, mobyHeadscale{}, out)
	}
	if err := disaster.Retire(*dataDir, disaster.Retirement{At: time.Now().UTC(), Reason: "retired by the operator"}); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, "Panel retired. A running panel stops within seconds and takes no requests and no agents from this directory.")
	return err
}
