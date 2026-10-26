package updates

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"

	minisign "github.com/jedisct1/go-minisign"
)

// ReleasePublicKey is the minisign public key whose secret half (GitHub secret
// MINISIGN_SECRET_KEY) signs SHA256SUMS of every release (.github/workflows/release.yml). Key id
// A0CDA3D514D9BD8E. Rotating it means a release that carries both signatures or a manual
// upgrade, since panels in the field only trust this one.
const ReleasePublicKey = "RWSOvdkU1aPNoMMiHBmB3ukc7m7vwfpU3V0iROFdY+jbfq7Gzku/kbkK"

// ErrBadSignature means SHA256SUMS.minisig exists but does not verify: never install it.
var ErrBadSignature = errors.New("the release signature does not verify")

// CheckPublicKey reports whether publicKey is a usable minisign Ed25519 public key.
func CheckPublicKey(publicKey string) error {
	pk, err := minisign.NewPublicKey(publicKey)
	if err != nil {
		return err
	}
	if pk.SignatureAlgorithm != [2]byte{'E', 'd'} {
		return errors.New("not an Ed25519 minisign key")
	}
	return nil
}

// VerifySignature checks a minisign signature file (the .minisig content) over data.
func VerifySignature(publicKey string, data, sig []byte) error {
	pk, err := minisign.NewPublicKey(publicKey)
	if err != nil {
		return fmt.Errorf("release public key: %w", err)
	}
	s, err := minisign.DecodeSignature(string(sig))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBadSignature, err)
	}
	if ok, err := pk.Verify(data, s); !ok || err != nil {
		return fmt.Errorf("%w: %v", ErrBadSignature, err)
	}
	return nil
}

var sumLineRE = regexp.MustCompile(`^([a-f0-9]{64}) [ *]([A-Za-z0-9._-]+)$`)

// ParseSums reads `sha256sum` output: "<hex>  <name>" per line.
func ParseSums(b []byte) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			continue
		}
		m := sumLineRE.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("SHA256SUMS: malformed line %q", line)
		}
		if prev, dup := out[m[2]]; dup && prev != m[1] {
			return nil, fmt.Errorf("SHA256SUMS: %s listed twice", m[2])
		}
		out[m[2]] = m[1]
	}
	if len(out) == 0 {
		return nil, errors.New("SHA256SUMS is empty")
	}
	return out, sc.Err()
}
