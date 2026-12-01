package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/evumi/berth/cli/backupcrypto"
)

func backupCommand(args []string, out, errOut io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(out, `Offline backup utilities (no panel or master.key required)

Usage:
  berth backup decrypt --passphrase-file <file> --org <org_id> --service <service_id> --key <object_key> --in <encrypted_file> --out <output_file>

Subcommands:
  decrypt  Decrypt a BERTHBK1 encrypted backup file completely offline using your passphrase
`)
		return nil
	}
	switch args[0] {
	case "decrypt":
		return backupDecryptCommand(args[1:], out, errOut)
	default:
		return fmt.Errorf("unknown backup command %q; run berth backup help", args[0])
	}
}

func backupDecryptCommand(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("backup decrypt", flag.ContinueOnError)
	fs.SetOutput(errOut)
	passFile := fs.String("passphrase-file", "", "File containing the backup encryption passphrase (- for stdin)")
	orgID := fs.String("org", os.Getenv("BERTH_ORG"), "Organization ID that created the backup (AAD scope)")
	serviceID := fs.String("service", os.Getenv("BERTH_SERVICE"), "Source service ID that created the backup (AAD scope)")
	objectKey := fs.String("key", "", "Original S3 object key of the backup (AAD scope)")
	inPath := fs.String("in", "", "Path to the encrypted .enc backup file (- for stdin)")
	outPath := fs.String("out", "", "Path to write the decrypted output file (- for stdout)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments; use command flags")
	}
	switch {
	case *passFile == "":
		return errors.New("--passphrase-file is required")
	case *orgID == "":
		return errors.New("--org is required")
	case *serviceID == "":
		return errors.New("--service is required")
	case *objectKey == "":
		return errors.New("--key is required")
	case *inPath == "":
		return errors.New("--in is required")
	case *outPath == "":
		return errors.New("--out is required")
	case *passFile == "-" && *inPath == "-":
		return errors.New("--passphrase-file and --in cannot both read from stdin (-)")
	}

	pass, err := readPassphraseFile(*passFile)
	if err != nil {
		return fmt.Errorf("read passphrase: %w", err)
	}
	defer clear(pass)

	var inR io.Reader
	if *inPath == "-" {
		inR = os.Stdin
	} else {
		f, err := os.Open(*inPath)
		if err != nil {
			return fmt.Errorf("open input: %w", err)
		}
		defer f.Close()
		inR = f
	}

	scope := backupcrypto.Scope{
		OrgID:     *orgID,
		ServiceID: *serviceID,
		ObjectKey: *objectKey,
	}
	dec, err := backupcrypto.NewDecryptReaderWithPassphrase(inR, pass, scope)
	if err != nil {
		return fmt.Errorf("decrypt backup: %w", err)
	}
	hdr := dec.Header()

	if *outPath == "-" {
		n, err := io.Copy(out, dec)
		if err != nil {
			return fmt.Errorf("decrypt stream: %w", err)
		}
		fmt.Fprintf(errOut, "decrypted %d bytes (key version %d)\n", n, hdr.KeyVersion)
		return nil
	}

	// Write to a sibling 0600 temp file and rename only after full AEAD + trailing-frame
	// verification succeeds, so corrupt or truncated streams never leave partial plaintext.
	dir := filepath.Dir(*outPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".berth-decrypt-*")
	if err != nil {
		return fmt.Errorf("create temp output: %w", err)
	}
	tmpName := tmp.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod temp output: %w", err)
	}
	n, err := io.Copy(tmp, dec)
	if err != nil {
		return fmt.Errorf("decrypt stream: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync output: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close output: %w", err)
	}
	if err := os.Rename(tmpName, *outPath); err != nil {
		return fmt.Errorf("write output: %w", err)
	}
	keepTmp = true

	summary := map[string]any{
		"ok":          true,
		"out":         *outPath,
		"bytes":       n,
		"key_version": hdr.KeyVersion,
		"algorithm":   backupcrypto.Algorithm,
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(summary)
}

func readPassphraseFile(path string) ([]byte, error) {
	var raw []byte
	var err error
	if path == "-" {
		raw, err = io.ReadAll(io.LimitReader(os.Stdin, backupcrypto.MaxPassphraseLen+4))
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	raw = bytes.TrimSuffix(raw, []byte("\n"))
	raw = bytes.TrimSuffix(raw, []byte("\r"))
	if len(raw) == 0 {
		return nil, errors.New("passphrase file is empty")
	}
	return raw, nil
}
