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
)

type disasterFlags struct {
	keyFile, endpoint, bucket, region, prefix string
	interval, retention                       time.Duration
	allowHTTP                                 bool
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
	c := &disaster.Config{DataDir: dataDir, KeyFile: f.keyFile, Version: version, Prefix: f.prefix, Interval: f.interval, Retention: f.retention, Remote: r, Log: log}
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
	if *keyFile == "" {
		*keyFile = remote.keyFile
	}
	if *keyFile == "" {
		return true, errors.New("--key-file is required")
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
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if command == "backup" && *upload {
		remote.keyFile = *keyFile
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
		if err := disaster.ValidateKeyLocation(*dataDir, *keyFile); err != nil {
			return true, err
		}
		manifest, err = disaster.Create(ctx, *dataDir, *output, key, version)
	} else {
		if *input == "" {
			return true, errors.New("--input is required")
		}
		manifest, err = disaster.Restore(ctx, *input, *output, key)
	}
	if err != nil {
		return true, err
	}
	return true, json.NewEncoder(out).Encode(manifest)
}
