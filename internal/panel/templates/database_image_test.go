package templates

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"
)

const pgvectorImage = "pgvector/pgvector:0.8.0-pg17@sha256:0000000000000000000000000000000000000000000000000000000000000001"

func imageTemplateYAML(image string) string {
	return "id: vec\nname: n\nicon: i\ndescription: {en: e, zh: z}\ncompose: |\n  services:\n    app:\n      image: a:1\n      ports: [\"8080\"]\n" +
		"databases:\n  - {name: pg, kind: postgres, env_prefix: DATABASE, image: \"" + image + "\", link_to: [app]}\n"
}

func TestDatabaseImageLoader(t *testing.T) {
	all, err := load(fstest.MapFS{"catalog/t.yaml": &fstest.MapFile{Data: []byte(imageTemplateYAML(pgvectorImage))}})
	if err != nil || len(all) != 1 || all[0].Databases[0].Image != pgvectorImage {
		t.Fatalf("valid image: %+v %v", all, err)
	}
	for name, img := range map[string]string{
		"not a reference": "not an image",
		"image id":        "sha256:" + strings.Repeat("a", 64),
		"no digest":       "pgvector/pgvector:0.8.0-pg17",
		"short digest":    "pgvector/pgvector@sha256:abc",
		"reserved":        "berth/pg@sha256:" + strings.Repeat("a", 64),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := load(fstest.MapFS{"catalog/t.yaml": &fstest.MapFile{Data: []byte(imageTemplateYAML(img))}}); err == nil {
				t.Fatalf("accepted %q", img)
			}
		})
	}
}

func TestDatabaseImageInstallApplies(t *testing.T) {
	ctx := context.Background()
	ms, org, p, _, in := setup(t)
	in.ValidateDatabase = validate
	tpl := &Template{ID: "vec", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{{Name: "pg", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "new", Image: pgvectorImage, LinkTo: []string{"app"}}},
		Compose:   "services:\n  app:\n    image: a:1\n    ports: [\"8080\"]\n    environment:\n      DATABASE_HOST: ${DATABASE_HOST}\n"}
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Databases) != 1 {
		t.Fatalf("databases = %+v", res.Databases)
	}
	got, err := ms.Org(org).Service(ctx, res.Databases[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	// What the API stores for database_custom_image: the user's image, the flag, and the
	// version still deciding the rest.
	if got.Source.Image != pgvectorImage || !got.Source.DatabaseCustomImage || got.Source.DatabaseVersion == "" {
		t.Fatalf("source = %+v", got.Source)
	}
}

func TestDatabaseImageStockWhenUnset(t *testing.T) {
	ctx := context.Background()
	ms, org, p, _, in := setup(t)
	res, err := in.Install(ctx, org, p.ID, "usr_x", multiDBTemplate(), nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range res.Databases {
		got, _ := ms.Org(org).Service(ctx, d.ID)
		if got.Source.DatabaseCustomImage || strings.Contains(got.Source.Image, "pgvector") {
			t.Fatalf("source = %+v", got.Source)
		}
	}
}

func TestDatabaseImageIgnoredWhenBindingExisting(t *testing.T) {
	ctx := context.Background()
	ms, org, p, _, in := setup(t)
	in.Databases.Isolator = &fakeIsolator{}
	pg := existingDB(t, in, org, p, "postgres")
	stock := pg.Source.Image
	tpl := &Template{ID: "vec", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{{Name: "db", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "existing", Image: pgvectorImage, LinkTo: []string{"app"}}},
		Compose:   `services: {app: {image: a:1, ports: ["8080"], environment: {DATABASE_HOST: "${DATABASE_HOST}"}}}`}
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, false, map[string]DatabaseChoice{"DATABASE": {Mode: "existing", ServiceID: pg.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Databases) != 0 || len(res.Bound) != 1 {
		t.Fatalf("databases = %+v bound = %+v", res.Databases, res.Bound)
	}
	got, _ := ms.Org(org).Service(ctx, pg.ID)
	if got.Source.Image != stock || got.Source.DatabaseCustomImage {
		t.Fatalf("bound database changed: %+v", got.Source)
	}
}
