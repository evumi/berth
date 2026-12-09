package templates

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/compose"
)

// fileBox is plainBox that also stores config files: the content stays readable as Ciphertext.
type fileBox struct{ plainBox }

func (fileBox) EncryptServiceFile(_ context.Context, f *core.ServiceFile, content []byte) error {
	f.Ciphertext, f.Nonce, f.Size = append([]byte(nil), content...), []byte("n"), len(content)
	return nil
}

// A template carries config files and an entrypoint in its compose document: ${VAR} in the
// content is filled from the template variables like the rest of the document and $$ stays a
// literal $. The files land in the production environment, the entrypoint on the service.
func TestTemplateInstallsConfigFilesAndEntrypoint(t *testing.T) {
	ctx := context.Background()
	ms, org, project, env, in := setup(t)
	in.Importer = &compose.Importer{Secrets: fileBox{}, Validate: validate}
	tpl := &Template{ID: "gatus-like", Variables: []Variable{{Key: "SITE", Required: true}}, Compose: `services:
  gatus:
    image: twinproduction/gatus:v5.12.0
    ports: [8080]
    entrypoint: ["/gatus"]
    configs:
      - source: gatus
        target: /config/config.yaml
configs:
  gatus:
    content: |
      endpoints:
        - name: site
          url: "${SITE}/health"
          conditions: ["[BODY] == $${EXPECTED}"]
`}
	given := map[string]string{"SITE": "https://example.org"}
	dry, err := in.Install(ctx, org, project.ID, "usr_x", tpl, given, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.Planned) != 1 || len(dry.Planned[0].Files) != 1 || dry.Planned[0].Files[0].Path != "/config/config.yaml" {
		t.Fatalf("dry run %+v", dry.Planned)
	}
	res, err := in.Install(ctx, org, project.ID, "usr_x", tpl, given, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := ms.Org(org).Service(ctx, res.Services[0].ID)
	if err != nil || len(svc.Entrypoint) != 1 || svc.Entrypoint[0] != "/gatus" {
		t.Fatalf("service %+v %v", svc, err)
	}
	files, err := ms.Org(org).ServiceFiles(ctx, env.ID, svc.ID)
	if err != nil || len(files) != 1 {
		t.Fatalf("files %+v %v", files, err)
	}
	f := files[0]
	if f.Mode != 0o444 || f.UID != 0 || !strings.Contains(string(f.Ciphertext), `url: "https://example.org/health"`) || !strings.Contains(string(f.Ciphertext), "== ${EXPECTED}") {
		t.Fatalf("file %+v\n%s", f, f.Ciphertext)
	}
}
