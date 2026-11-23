package deploy

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/secrets"
)

type trigReadiness struct {
	fakeReadiness
	n int
}

func (r *trigReadiness) Trigger() { r.n++ }

// A renewal of the shared certificate rewrites the row the ingress listeners read it from, so the
// ingress manager is asked to push the new one.
func TestOnDBCertificateTriggersIngress(t *testing.T) {
	e := newTestEnv(t, 2)
	defer e.stop()
	ctx := context.Background()
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.o.secrets = box
	svc, _ := platformProxySetup(t, e, "org12", "lambda", "svc_pg12", "mydb12", "postgres")
	a, err := e.st.Org("org12").ExternalAccess(ctx, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.MultiIngress = true
	if err := e.st.Org("org12").SetExternalAccess(ctx, a); err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, err := dbexternal.IssueCert([]string{"lambda-mydb12.db.example.com"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tr := &trigReadiness{fakeReadiness: fakeReadiness{}}
	e.o.SetIngressReadiness(tr)
	e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert(string(certPEM), keyPEM, nil))
	if err := e.o.OnDBCertificate(ctx, core.Certificate{CertPEM: certPEM, Purpose: "db-external"}); err != nil {
		t.Fatal(err)
	}
	if tr.n == 0 {
		t.Fatal("the ingress manager was not told the certificate changed")
	}
	if got, _ := e.st.Org("org12").ExternalAccess(ctx, svc.ID); got.TLSCertPEM != string(certPEM) {
		t.Fatal("certificate not persisted")
	}
}
