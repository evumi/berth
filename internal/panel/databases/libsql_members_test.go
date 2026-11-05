package databases

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"reflect"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestLibSQLReplicationTLS(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	ca, cert, priv, err := LibSQLReplicationTLS(key, "d2--m1")
	if err != nil {
		t.Fatal(err)
	}
	ca2, cert2, priv2, _ := LibSQLReplicationTLS(key, "d2--m1")
	if string(ca) != string(ca2) || string(cert) != string(cert2) || string(priv) != string(priv2) {
		t.Fatal("derivation is not deterministic: a restart would change the member's identity")
	}
	if _, err := tls.X509KeyPair(cert, priv); err != nil {
		t.Fatalf("certificate and key do not match: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		t.Fatal("CA does not parse")
	}
	leaf := parseCert(t, cert)
	for _, name := range []string{libsqlTLSName, "d2--m1"} {
		for _, use := range []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth} {
			if _, err := leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: pool, KeyUsages: []x509.ExtKeyUsage{use}, CurrentTime: libsqlNotBefore.AddDate(1, 0, 0)}); err != nil {
				t.Errorf("%s %v: %v", name, use, err)
			}
		}
	}
	// Members of one database share the CA; another database's members never verify.
	caOther, certOther, _, _ := LibSQLReplicationTLS(key, "d2--m2")
	if string(caOther) != string(ca) {
		t.Fatal("members of one database got different CAs")
	}
	if string(certOther) == string(cert) {
		t.Fatal("two members share a certificate")
	}
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	_, foreign, _, _ := LibSQLReplicationTLS(other, "d2--m1")
	if _, err := parseCert(t, foreign).Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, CurrentTime: libsqlNotBefore.AddDate(1, 0, 0)}); err == nil {
		t.Fatal("a member of another database verified")
	}
	if _, _, _, err := LibSQLReplicationTLS(nil, "d2--m1"); err == nil {
		t.Fatal("accepted no key")
	}
}

func parseCert(t *testing.T, b []byte) *x509.Certificate {
	t.Helper()
	blk, _ := pem.Decode(b)
	c, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestLibSQLMemberScript(t *testing.T) {
	for _, want := range []string{
		"chown sqld:sqld " + ExternalTLSDir + LibSQLReplicationCA + " " + ExternalTLSDir + LibSQLReplicationCert + " " + ExternalTLSDir + LibSQLReplicationKey + "\n",
		"SQLD_ADMIN_LISTEN_ADDR=" + LibSQLAdminAddr,
		"--grpc-tls", "--grpc-key-file " + ExternalTLSDir + LibSQLReplicationKey,
		"--primary-grpc-tls", "--primary-grpc-ca-cert-file " + ExternalTLSDir + LibSQLReplicationCA,
		`SQLD_PRIMARY_URL="https://$BERTH_PRIMARY_HOST:5001"`,
		"exec /usr/local/bin/docker-wrapper.sh /bin/sqld",
	} {
		if !strings.Contains(libsqlMemberScript, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	if strings.Contains(libsqlMemberScript, "$dreplication") {
		t.Error("script refers to an unset variable")
	}
	if !strings.HasPrefix(LibSQLAdminAddr, "127.0.0.1:") {
		t.Error("the admin API must stay on loopback")
	}
}

func TestReplicatedD2(t *testing.T) {
	d2 := func(n int) *core.Service {
		return &core.Service{Platform: core.PlatformD2, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}, Replicas: n}
	}
	if ReplicatedD2(d2(1)) || Replicated(d2(1)) || MemberCommandFor(d2(1)) != nil && len(MemberCommandFor(d2(1))) != 0 {
		t.Fatal("a single D2 runs the image's standalone server")
	}
	if !ReplicatedD2(d2(3)) || !Replicated(d2(3)) || IsCluster(d2(3)) {
		t.Fatal("a D2 with replicas is replicated but not a user-facing cluster")
	}
	if got := MemberCommandFor(d2(2)); !reflect.DeepEqual(got, []string{"sh", "-c", libsqlMemberScript}) {
		t.Fatalf("member command %q", got)
	}
	user := &core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}, Replicas: 3}
	if ReplicatedD2(user) || Replicated(user) {
		t.Fatal("a user libSQL database is never replicated")
	}

	for _, tc := range []struct {
		replicas int
		ok       bool
		strategy core.Strategy
	}{{0, true, core.StrategyRecreate}, {1, true, core.StrategyRecreate}, {3, true, core.StrategyRolling}, {MaxMembers + 1, false, ""}} {
		s := d2(tc.replicas)
		err := Normalize(s)
		if (err == nil) != tc.ok {
			t.Fatalf("%d replicas: %v", tc.replicas, err)
		}
		if err == nil && (s.Strategy != tc.strategy || s.Replicas != max(tc.replicas, 1)) {
			t.Fatalf("%d replicas normalized to %d %s", tc.replicas, s.Replicas, s.Strategy)
		}
	}
	if err := CheckMemberCount(d2(3), d2(1)); err == nil {
		t.Fatal("a replicated D2 went back to one member")
	}
	for _, tc := range [][2]int{{1, 2}, {2, 3}, {3, 2}, {1, 1}} {
		if err := CheckMemberCount(d2(tc[0]), d2(tc[1])); err != nil {
			t.Fatalf("%d to %d: %v", tc[0], tc[1], err)
		}
	}
}
