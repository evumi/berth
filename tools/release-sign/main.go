// Command release-sign writes <file>.minisig, a minisign signature of a release's SHA256SUMS
// (.github/workflows/release.yml). The secret key comes from the environment, never argv:
//
//	MINISIGN_SECRET_KEY='<minisign secret key file content>' [MINISIGN_PASSWORD=...] \
//	  go run ./tools/release-sign -trusted-comment "berth v0.0.2" dist/SHA256SUMS
//
// It refuses a key whose public half is not the one panels trust (updates.ReleasePublicKey), so
// a release is never signed with a key the field would reject.
package main

import (
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	minisign "github.com/jedisct1/go-minisign"

	"github.com/evumi/berth/internal/panel/updates"
)

func main() {
	comment := flag.String("trusted-comment", "", "signed comment stored in the signature")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: release-sign [-trusted-comment TEXT] FILE")
		os.Exit(2)
	}
	if err := sign(flag.Arg(0), *comment); err != nil {
		fmt.Fprintln(os.Stderr, "release-sign:", err)
		os.Exit(1)
	}
}

func sign(file, comment string) error {
	raw := strings.TrimSpace(os.Getenv("MINISIGN_SECRET_KEY"))
	if raw == "" {
		return errors.New("MINISIGN_SECRET_KEY is empty")
	}
	var sk minisign.PrivateKey
	var err error
	if strings.HasPrefix(raw, "untrusted comment:") {
		sk, err = minisign.DecodePrivateKey(raw)
	} else {
		sk, err = minisign.NewPrivateKey(raw)
	}
	if err != nil {
		return fmt.Errorf("secret key: %w", err)
	}
	defer sk.Wipe()
	if err := sk.Decrypt(os.Getenv("MINISIGN_PASSWORD")); err != nil {
		return fmt.Errorf("secret key: %w", err)
	}
	pk := sk.PublicKey()
	pub := base64.StdEncoding.EncodeToString(append(append(pk.SignatureAlgorithm[:], pk.KeyId[:]...), pk.PublicKey[:]...))
	if pub != updates.ReleasePublicKey {
		return fmt.Errorf("the secret key's public key %s is not the one panels trust (updates.ReleasePublicKey)", pub)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	sig, err := sk.Sign(data, minisign.SignOptions{Hashed: true, TrustedComment: comment})
	if err != nil {
		return err
	}
	enc := sig.Encode()
	if err := updates.VerifySignature(updates.ReleasePublicKey, data, enc); err != nil {
		return err
	}
	return os.WriteFile(file+".minisig", enc, 0o644)
}
