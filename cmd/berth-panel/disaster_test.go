package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

func TestRecoveryKeyCommandCreatesPrivateKeyWithoutPrintingIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recovery.key")
	var out bytes.Buffer
	handled, err := recoveryCommand([]string{"recovery-key", "--key-file", path}, &out)
	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	key, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(key) != 32 || st.Mode().Perm() != 0600 || bytes.Contains(out.Bytes(), key) {
		t.Fatal("key generation exposed or misconfigured the key")
	}
	if _, err = recoveryCommand([]string{"recovery-key", "--key-file", path}, &out); err == nil {
		t.Fatal("replaced an existing key")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(key, after) {
		t.Fatal("existing key changed")
	}
}

func TestRecoveryCommandsValidateArguments(t *testing.T) {
	for _, args := range [][]string{{"backup"}, {"restore"}, {"backup", "--key-file", "missing"}, {"restore", "--key-file", "missing", "--output", "new"}, {"recovery-key", "--key-file", "unused", "extra"}} {
		var out bytes.Buffer
		if handled, err := recoveryCommand(args, &out); !handled || err == nil {
			t.Fatalf("%v: handled=%v err=%v", args, handled, err)
		}
	}
	if handled, err := recoveryCommand([]string{"--version"}, &bytes.Buffer{}); handled || err != nil {
		t.Fatal("intercepted an ordinary panel command")
	}
}

func TestDisasterFlagsIncludeColdArchiveAndEnv(t *testing.T) {
	t.Setenv("BERTH_DR_EXCLUDE_TELEMETRY", "0")
	t.Setenv("BERTH_DR_INCLUDE_HOT_TELEMETRY", "1")
	t.Setenv("BERTH_DR_INCLUDE_COLD_ARCHIVE", "1")
	t.Setenv("BERTH_DR_S3_ACCESS_KEY_ID", "ak")
	t.Setenv("BERTH_DR_S3_SECRET_ACCESS_KEY", "sk")

	dataDir := t.TempDir()
	keyFile := filepath.Join(t.TempDir(), "dr.key")
	if err := os.WriteFile(keyFile, bytes.Repeat([]byte{0x42}, 32), 0o600); err != nil {
		t.Fatal(err)
	}

	var df disasterFlags
	fs := flag.NewFlagSet("panel", flag.ContinueOnError)
	df.register(fs)
	if err := fs.Parse([]string{
		"--dr-key-file", keyFile,
		"--dr-s3-endpoint", "https://s3.example.test",
		"--dr-s3-bucket", "berth-dr",
	}); err != nil {
		t.Fatal(err)
	}
	cfg, err := df.config(dataDir, nil)
	if err != nil {
		t.Fatalf("disasterFlags.config: %v", err)
	}
	if !cfg.IncludeHotTelemetry || !cfg.IncludeColdArchive || cfg.ExcludeTelemetry {
		t.Fatalf("unexpected DR telemetry flags: exclude=%v hot=%v cold=%v", cfg.ExcludeTelemetry, cfg.IncludeHotTelemetry, cfg.IncludeColdArchive)
	}
}

func TestRecoveryCommandRejectsContradictoryAndLocalDRTelemetryFlags(t *testing.T) {
	dataDir := t.TempDir()
	keyFile := filepath.Join(t.TempDir(), "dr.key")
	if err := os.WriteFile(keyFile, bytes.Repeat([]byte{0x42}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(t.TempDir(), "out.bdr")

	// Local backup rejects --dr-* telemetry flags instead of silently ignoring them.
	for _, drFlag := range []string{"--dr-exclude-telemetry", "--dr-include-hot-telemetry", "--dr-include-cold-archive"} {
		var out bytes.Buffer
		handled, err := recoveryCommand([]string{"backup", "--data-dir", dataDir, "--key-file", keyFile, "--output", outFile, drFlag}, &out)
		if !handled || err == nil {
			t.Fatalf("expected local backup with %s to fail, handled=%v err=%v", drFlag, handled, err)
		}
	}

	// Local backup rejects contradictory --exclude-telemetry + --include-hot-telemetry.
	var out bytes.Buffer
	if handled, err := recoveryCommand([]string{"backup", "--data-dir", dataDir, "--key-file", keyFile, "--output", outFile, "--exclude-telemetry", "--include-hot-telemetry"}, &out); !handled || err == nil {
		t.Fatalf("expected contradictory local telemetry flags to fail, handled=%v err=%v", handled, err)
	}

	// Upload backup rejects BERTH_DR_EXCLUDE_TELEMETRY=1 combined with --include-hot-telemetry.
	t.Setenv("BERTH_DR_EXCLUDE_TELEMETRY", "1")
	if handled, err := recoveryCommand([]string{"backup", "--upload", "--data-dir", dataDir, "--key-file", keyFile, "--include-hot-telemetry"}, &out); !handled || err == nil {
		t.Fatalf("expected BERTH_DR_EXCLUDE_TELEMETRY=1 + --include-hot-telemetry to fail, handled=%v err=%v", handled, err)
	}
}
