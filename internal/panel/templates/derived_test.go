package templates

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"golang.org/x/crypto/bcrypt"
)

const derivedHead = "id: derived\nname: n\nicon: i\ndescription: {en: e, zh: z}\n"

const derivedTemplate = derivedHead + `compose: |
  services:
    app:
      image: nginx:1.27
      ports: ["8080"]
      environment:
        ADMIN_PASSWORD: ${ADMIN_PASSWORD}
        ADMIN_PASSWORD_HASH: ${ADMIN_PASSWORD_HASH}
variables:
  - key: ADMIN_PASSWORD
    description: {en: e, zh: z}
    generate: password
  - key: ADMIN_PASSWORD_HASH
    description: {en: e, zh: z}
    generate: bcrypt
    from: ADMIN_PASSWORD
`

func TestDerivedValidation(t *testing.T) {
	v := func(extra string) string {
		return derivedHead + "compose: |\n  services:\n    app:\n      image: a:1\n      ports: [\"8080\"]\nvariables:\n" + extra
	}
	d := "    description: {en: e, zh: z}\n"
	cases := []struct{ name, doc, want string }{
		{"missing from", v("  - key: A\n" + d + "    generate: bcrypt\n"), "needs from"},
		{"unknown from", v("  - key: A\n" + d + "    generate: bcrypt\n    from: NOPE\n"), "must name another variable"},
		{"from itself", v("  - key: A\n" + d + "    generate: bcrypt\n    from: A\n"), "must name another variable"},
		{"from a derived one", v("  - key: P\n" + d + "    generate: password\n  - key: A\n" + d + "    generate: bcrypt\n    from: P\n  - key: B\n" + d + "    generate: bcrypt\n    from: A\n"), "itself derived"},
		{"from on a plain generator", v("  - key: P\n" + d + "    generate: password\n  - key: A\n" + d + "    generate: secret\n    from: P\n"), "only valid with generate: bcrypt"},
		{"from without generator", v("  - key: P\n" + d + "  - key: A\n" + d + "    from: P\n"), "only valid with generate: bcrypt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCustom([]byte(tc.doc))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	if _, err := ParseCustom([]byte(derivedTemplate)); err != nil {
		t.Fatal(err)
	}
}

func TestResolveDerived(t *testing.T) {
	tpl, err := ParseCustom([]byte(derivedTemplate))
	if err != nil {
		t.Fatal(err)
	}
	check := func(vars map[string]string, plain string) {
		t.Helper()
		if err := bcrypt.CompareHashAndPassword([]byte(vars["ADMIN_PASSWORD_HASH"]), []byte(plain)); err != nil {
			t.Fatalf("hash %q does not verify %q: %v", vars["ADMIN_PASSWORD_HASH"], plain, err)
		}
		if cost, _ := bcrypt.Cost([]byte(vars["ADMIN_PASSWORD_HASH"])); cost != 10 {
			t.Fatalf("cost = %d", cost)
		}
	}
	got, err := tpl.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	check(got, got["ADMIN_PASSWORD"])
	// A user-supplied source is what is hashed.
	got, err = tpl.Resolve(map[string]string{"ADMIN_PASSWORD": "hunter2"})
	if err != nil {
		t.Fatal(err)
	}
	check(got, "hunter2")
	// A user-supplied derived value wins and is kept as it is.
	got, err = tpl.Resolve(map[string]string{"ADMIN_PASSWORD_HASH": "$2a$10$own"})
	if err != nil || got["ADMIN_PASSWORD_HASH"] != "$2a$10$own" {
		t.Fatalf("got %v, %v", got, err)
	}
	// bcrypt refuses more than 72 bytes: a clear input error, not a silent truncation.
	_, err = tpl.Resolve(map[string]string{"ADMIN_PASSWORD": strings.Repeat("x", 80)})
	var ie *InputError
	if !errors.As(err, &ie) || ie.Field != "variables.ADMIN_PASSWORD" {
		t.Fatalf("err = %v", err)
	}
	// Each environment of a Git template gets its own password and a hash that matches it.
	fresh := tpl.generatedValues()
	check(fresh, fresh["ADMIN_PASSWORD"])
}

// The hash contains `$`. It must reach the service exactly as generated: Compose interpolation
// substitutes it once and never reads the substituted text again.
func TestDerivedInstallKeepsHash(t *testing.T) {
	ctx := context.Background()
	for _, dry := range []bool{true, false} {
		ms, org, p, env, in := setup(t)
		tpl, err := ParseCustom([]byte(derivedTemplate))
		if err != nil {
			t.Fatal(err)
		}
		res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, map[string]string{"ADMIN_PASSWORD": "correct horse"}, dry, nil)
		if err != nil {
			t.Fatal(err)
		}
		if dry {
			vals := res.Planned[0].Values()
			if bcrypt.CompareHashAndPassword([]byte(vals["ADMIN_PASSWORD_HASH"]), []byte("correct horse")) != nil {
				t.Fatalf("dry run hash = %q", vals["ADMIN_PASSWORD_HASH"])
			}
			continue
		}
		vars, _ := ms.Org(org).Variables(ctx, env.ID)
		found := false
		for _, v := range vars {
			if v.ServiceID == res.Services[0].ID && v.Key == "ADMIN_PASSWORD_HASH" {
				found = true
				if err := bcrypt.CompareHashAndPassword(v.Ciphertext, []byte("correct horse")); err != nil {
					t.Fatalf("stored %q does not verify: %v", v.Ciphertext, err)
				}
			}
		}
		if !found {
			t.Fatal("ADMIN_PASSWORD_HASH not stored")
		}
	}
}

func TestStrictAndLenientLoad(t *testing.T) {
	doc := derivedHead + "future: 1\ncompose: |\n  services:\n    app:\n      image: a:1\n      ports: [\"8080\"]\n"
	fsys := fstest.MapFS{"catalog/x.yaml": &fstest.MapFile{Data: []byte(doc)}}
	if _, err := load(fsys); err == nil {
		t.Fatal("strict load accepted an unknown field")
	}
	if _, err := ParseCustom([]byte(doc)); err == nil || !strings.Contains(err.Error(), "future") {
		t.Fatalf("custom err = %v", err)
	}
	if _, err := loadWith(fsys, false); err != nil {
		t.Fatalf("lenient load: %v", err)
	}
}

func TestCategories(t *testing.T) {
	doc := func(c string) []byte {
		return []byte(derivedHead + "category: " + c + "\ncompose: |\n  services:\n    app:\n      image: a:1\n      ports: [\"8080\"]\n")
	}
	if tpl, err := ParseCustom(doc("ai")); err != nil || tpl.Category != "ai" || tpl.Source != SourceCustom {
		t.Fatalf("%+v %v", tpl, err)
	}
	if _, err := ParseCustom(doc("nonsense")); err == nil || !strings.Contains(err.Error(), "unknown category") {
		t.Fatalf("err = %v", err)
	}
}

// Nothing in the compose references ${ADMIN_PASSWORD}, yet the plaintext behind the hash must be
// stored on the service that receives the hash, or nobody can sign in.
func TestDerivedSourceStoredWhenUnreferenced(t *testing.T) {
	ctx := context.Background()
	doc := derivedHead + `compose: |
  services:
    app:
      image: nginx:1.27
      ports: ["8080"]
      environment:
        HASH: ${ADMIN_PASSWORD_HASH}
    other:
      image: nginx:1.27
      environment:
        UNRELATED: x
variables:
  - key: ADMIN_PASSWORD
    description: {en: e, zh: z}
    generate: password
  - key: ADMIN_PASSWORD_HASH
    description: {en: e, zh: z}
    generate: bcrypt
    from: ADMIN_PASSWORD
`
	ms, org, p, env, in := setup(t)
	tpl, err := ParseCustom([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, map[string]string{"ADMIN_PASSWORD": "correct horse"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	has := map[string]map[string]bool{}
	for _, s := range res.Services {
		has[s.Slug] = map[string]bool{}
	}
	vars, _ := ms.Org(org).Variables(ctx, env.ID)
	for _, v := range vars {
		for _, s := range res.Services {
			if v.ServiceID == s.ID {
				has[s.Slug][v.Key] = true
			}
		}
	}
	if !has["app"]["ADMIN_PASSWORD"] || !has["app"]["HASH"] {
		t.Fatalf("app variables %v: the plaintext source is missing", has["app"])
	}
	if has["other"]["ADMIN_PASSWORD"] {
		t.Fatal("a service that gets no derived value received the source")
	}
}

func TestTemplateDeclaresGRPCKind(t *testing.T) {
	doc := derivedHead + "compose: |\n  services:\n    rpc:\n      image: a:1\n      ports: [\"50051\"]\n      x-berth-kind: grpc\n"
	tpl, err := ParseCustom([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	_, org, p, _, inst := setup(t)
	res, err := inst.Install(context.Background(), org, p.ID, "usr_x", tpl, nil, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Planned[0].Service.Kind != "grpc" {
		t.Fatalf("kind %q", res.Planned[0].Service.Kind)
	}
}

// A derived bcrypt hash used only inside an inline config file (not in environment, command,
// or entrypoint) still stores the plaintext source variable on that service.
func TestDerivedSourceStoredWhenUsedOnlyInInlineConfig(t *testing.T) {
	ctx := context.Background()
	doc := derivedHead + `compose: |
  services:
    app:
      image: nginx:1.27
      ports: ["8080"]
      configs:
        - source: web
          target: /etc/app/web.yml
    other:
      image: nginx:1.27
      environment:
        UNRELATED: x
  configs:
    web:
      content: "admin_hash: ${ADMIN_PASSWORD_HASH}\n"
variables:
  - key: ADMIN_PASSWORD
    description: {en: e, zh: z}
    generate: password
  - key: ADMIN_PASSWORD_HASH
    description: {en: e, zh: z}
    generate: bcrypt
    from: ADMIN_PASSWORD
`
	ms, org, p, env, in := setup(t)
	tpl, err := ParseCustom([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, map[string]string{"ADMIN_PASSWORD": "correct horse"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]string{}
	for _, s := range res.Services {
		got[s.Slug] = map[string]string{}
	}
	vars, _ := ms.Org(org).Variables(ctx, env.ID)
	for _, v := range vars {
		for _, s := range res.Services {
			if v.ServiceID == s.ID {
				got[s.Slug][v.Key] = string(v.Ciphertext)
			}
		}
	}
	if got["app"]["ADMIN_PASSWORD"] != "correct horse" {
		t.Fatalf("app variables %v: plaintext source missing when hash is in inline config", got["app"])
	}
	if _, ok := got["other"]["ADMIN_PASSWORD"]; ok {
		t.Fatal("unrelated service received derived source variable")
	}
}

func TestGeneratedValuesUsesDefaultSourceForDerived(t *testing.T) {
	def := "initial-default-pass"
	tpl := &Template{
		Variables: []Variable{
			{Key: "ADMIN_PASS", Default: &def},
			{Key: "ADMIN_HASH", Generate: "bcrypt", From: "ADMIN_PASS"},
		},
	}
	fresh := tpl.generatedValues()
	if err := bcrypt.CompareHashAndPassword([]byte(fresh["ADMIN_HASH"]), []byte(def)); err != nil {
		t.Fatalf("generatedValues hash %q does not match default %q: %v", fresh["ADMIN_HASH"], def, err)
	}
	if _, ok := fresh["ADMIN_PASS"]; ok {
		t.Fatal("non-generated variable should not be in generatedValues output")
	}
}
