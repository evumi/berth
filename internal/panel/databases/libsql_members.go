package databases

// A project's D2 database (libSQL) with more than one replica runs as sqld's own primary and
// replicas: replicas pull the primary's write-ahead log over gRPC (port 5001) and forward
// writes to it, so every member serves the slug. That gRPC link has no authentication of its
// own (a client could pull the whole database), so it runs mutual TLS only: each database has
// its own CA and each member a certificate signed by it.
//
// The CA and the certificates are derived from the database's signing key (database_signing_keys,
// sealed with the org DEK): nothing new is stored, the panel re-derives them for every member
// start, and a member of another database (another key) is never accepted.

import (
	"context"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Files of a libSQL member's replication TLS, in ExternalTLSDir (container files).
const (
	LibSQLReplicationCA   = "replication-ca.pem"
	LibSQLReplicationCert = "replication.pem"
	LibSQLReplicationKey  = "replication.key"
)

// libsqlTLSName is the server name a sqld replica checks the primary's certificate against
// (it does not use the host of SQLD_PRIMARY_URL), so every member certificate carries it.
const libsqlTLSName = "sqld"

// Fixed validity: the certificates are re-derived on every start, so they never need renewal,
// and identical inputs give identical files.
var (
	libsqlNotBefore = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	libsqlNotAfter  = time.Date(2125, 1, 1, 0, 0, 0, 0, time.UTC)
)

// KeyOpener opens org secrets (*secrets.Box satisfies it).
type KeyOpener interface {
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

// OpenSigningKey opens the stored private key of (db, env); core.ErrNotFound when none is stored.
func OpenSigningKey(ctx context.Context, box KeyOpener, os store.OrgStore, serviceID, envID string) (ed25519.PrivateKey, *store.DatabaseKey, error) {
	k, err := os.DatabaseKey(ctx, serviceID, envID)
	if err != nil {
		return nil, nil, err
	}
	seed, err := box.OpenOrgSecret(ctx, os.OrgID(), KeyPurpose, keyID(serviceID, envID), k.KeyCipher, k.KeyNonce)
	if err != nil {
		return nil, nil, err
	}
	defer clear(seed)
	if len(seed) != ed25519.SeedSize {
		return nil, nil, errors.New("stored signing key is malformed")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	if publicKeyOf(priv) != k.PublicKey {
		return nil, nil, errors.New("stored signing key does not match its public key")
	}
	return priv, k, nil
}

// LibSQLReplicationTLS derives the CA certificate and member alias's certificate and key (PEM).
func LibSQLReplicationTLS(signing ed25519.PrivateKey, alias string) (caPEM, certPEM, keyPEM []byte, err error) {
	if len(signing) != ed25519.PrivateKeySize {
		return nil, nil, nil, errors.New("invalid signing key")
	}
	caKey, err := deriveKey(signing.Seed(), "berth libsql replication ca")
	if err != nil {
		return nil, nil, nil, err
	}
	memberKey, err := deriveKey(signing.Seed(), "berth libsql replication member "+alias)
	if err != nil {
		return nil, nil, nil, err
	}
	caName := pkix.Name{CommonName: "Berth libSQL replication"}
	ca := &x509.Certificate{
		SerialNumber: serial("ca"), Subject: caName, NotBefore: libsqlNotBefore, NotAfter: libsqlNotAfter,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
	}
	caDER, err := x509.CreateCertificate(nil, ca, ca, caKey.Public(), caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	leaf := &x509.Certificate{
		SerialNumber: serial(alias), Subject: pkix.Name{CommonName: alias}, NotBefore: libsqlNotBefore, NotAfter: libsqlNotAfter,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:    []string{libsqlTLSName, alias},
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, nil, nil, err
	}
	leafDER, err := x509.CreateCertificate(nil, leaf, caCert, memberKey.Public(), caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(memberKey)
	if err != nil {
		return nil, nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), nil
}

func deriveKey(seed []byte, info string) (ed25519.PrivateKey, error) {
	s, err := hkdf.Key(sha256.New, seed, nil, info, ed25519.SeedSize)
	if err != nil {
		return nil, err
	}
	defer clear(s)
	return ed25519.NewKeyFromSeed(s), nil
}

func serial(name string) *big.Int {
	sum := sha256.Sum256([]byte("berth libsql serial " + name))
	sum[0] &= 0x7f // positive, at most 20 bytes below
	return new(big.Int).SetBytes(sum[:16])
}

// LibSQLAdminAddr is where a member's sqld admin API listens: loopback only, so only the agent's
// DatabaseControl (exec in the container) reaches it, never another container.
const LibSQLAdminAddr = "127.0.0.1:9090"

// libsqlMemberScript starts sqld as the member's role. The image's wrapper chowns the data
// directory and drops to the sqld user; its entrypoint adds the gRPC listener (primary) or the
// primary's URL (replica) from SQLD_NODE and SQLD_PRIMARY_URL. BERTH_RESEED discards a
// replica's data first (a former primary that may have diverged): it copies the primary again.
// Every value comes from the environment; nothing user-supplied is part of the script. Docker
// gives copied files to the container's user (root), and sqld runs as user sqld, so the script
// hands them over before the wrapper drops privileges.
const libsqlMemberScript = `set -eu
chown sqld:sqld ` + ExternalTLSDir + LibSQLReplicationCA + ` ` + ExternalTLSDir + LibSQLReplicationCert + ` ` + ExternalTLSDir + LibSQLReplicationKey + `
export SQLD_ADMIN_LISTEN_ADDR=` + LibSQLAdminAddr + `
if [ "$BERTH_ROLE" = primary ]; then
	export SQLD_NODE=primary
	unset SQLD_PRIMARY_URL
	exec /usr/local/bin/docker-wrapper.sh /bin/sqld --grpc-tls \
		--grpc-cert-file ` + ExternalTLSDir + LibSQLReplicationCert + ` \
		--grpc-key-file ` + ExternalTLSDir + LibSQLReplicationKey + ` \
		--grpc-ca-cert-file ` + ExternalTLSDir + LibSQLReplicationCA + `
fi
if [ "${BERTH_RESEED:-}" = 1 ]; then
	db="${SQLD_DB_PATH:-iku.db}"
	case "$db" in /*) ;; *) db="` + libsqlDataDir + `/$db" ;; esac
	rm -rf -- "$db"
fi
export SQLD_NODE=replica SQLD_PRIMARY_URL="https://$BERTH_PRIMARY_HOST:5001"
exec /usr/local/bin/docker-wrapper.sh /bin/sqld --primary-grpc-tls \
	--primary-grpc-cert-file ` + ExternalTLSDir + LibSQLReplicationCert + ` \
	--primary-grpc-key-file ` + ExternalTLSDir + LibSQLReplicationKey + ` \
	--primary-grpc-ca-cert-file ` + ExternalTLSDir + LibSQLReplicationCA + "\n"

// libsqlDataDir is the image's working directory, where a relative SQLD_DB_PATH lives.
const libsqlDataDir = "/var/lib/sqld"

// LibSQLReplicationPort is sqld's gRPC replication listener (the image's default, and the port
// libsqlMemberScript dials). It is not
// the service port, so every member publishes it as an extra port and east-west forwards it
// under the member alias (eastwest.Compute).
const LibSQLReplicationPort = 5001

// ReplicatedD2 reports whether svc is a project D2 database that runs as primary and replicas.
func ReplicatedD2(svc *core.Service) bool {
	return svc.Platform == core.PlatformD2 && IsDatabase(svc) && svc.Source.DatabaseKind == "libsql" && svc.Replicas > 1
}
