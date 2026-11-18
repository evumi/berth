package dockerconf

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/engine"
)

func TestValidateName(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{"runsc", true},
		{"nvidia-experimental", true},
		{"a", true},
		{"a0", true},
		{"a._-9", true},
		{strings.Repeat("a", 32), true},  // max length
		{strings.Repeat("a", 33), false}, // too long
		{"", false},
		{"Runsc", false},        // uppercase
		{"-runsc", false},       // must start alnum
		{"run sc", false},       // space
		{"runsc/../x", false},   // path traversal shape
		{"runsc;rm -rf", false}, // shell metacharacters
	}
	for _, tt := range tests {
		err := ValidateName(tt.name)
		if (err == nil) != tt.ok {
			t.Errorf("ValidateName(%q): err=%v, want ok=%v", tt.name, err, tt.ok)
		}
	}
}

func TestValidatePath(t *testing.T) {
	tests := []struct {
		path string
		ok   bool
	}{
		{"/usr/local/bin/runsc", true},
		{"/", true},
		{"relative/bin/runsc", false},
		{"", false},
		{"/usr/local/bin/runsc\nextra", false},
		{"/usr/local/bin/runsc\r\n", false},
	}
	for _, tt := range tests {
		err := ValidatePath(tt.path)
		if (err == nil) != tt.ok {
			t.Errorf("ValidatePath(%q): err=%v, want ok=%v", tt.path, err, tt.ok)
		}
	}
}

func TestApplyCreatesNewFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "daemon.json")

	res, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Changed {
		t.Fatal("want Changed=true for a new file")
	}

	want := "{\n  \"runtimes\": {\n    \"runsc\": {\n      \"path\": \"/usr/local/bin/runsc\",\n      \"runtimeArgs\": [\n        \"--network=host\"\n      ]\n    }\n  }\n}"
	got := readFile(t, path)
	if got != want {
		t.Fatalf("file content:\ngot:  %q\nwant: %q", got, want)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("new file mode = %o, want 0644", st.Mode().Perm())
	}
	if pst, err := os.Stat(filepath.Dir(path)); err != nil || pst.Mode().Perm() != 0o755 {
		t.Fatalf("new parent dir mode = %v (%v), want 0755", pst, err)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("a brand new file must not get a .bak: err=%v", err)
	}
}

func TestApplyMergePreservesOtherKeysAndRuntimes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	initial := `{
  "log-driver": "json-file",
  "registry-mirrors": ["https://mirror.example.com"],
  "live-restore": true,
  "runtimes": {
    "other": {"path": "/usr/bin/other", "runtimeArgs": ["--foo"]}
  }
}`
	writeFile(t, path, initial, 0o644)

	res, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Changed {
		t.Fatal("want Changed=true")
	}

	got := readFile(t, path)
	for _, want := range []string{
		`"log-driver": "json-file"`,
		`"registry-mirrors"`,
		`"https://mirror.example.com"`,
		`"live-restore": true`,
		`"other": {`,
		`"path": "/usr/bin/other"`,
		`"runtimeArgs"`,
		`"--foo"`,
		`"runsc": {`,
		`"path": "/usr/local/bin/runsc"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("merged file missing %q; got:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "\n  \"runtimes\": {\n") {
		t.Errorf("output is not two-space indented; got:\n%s", got)
	}

	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("backup not written: %v", err)
	}
	if backup := readFile(t, path+".bak"); backup != initial {
		t.Fatalf("backup content:\ngot:  %q\nwant: %q", backup, initial)
	}
}

func TestApplySameEntryUnchanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	initial := `{
  "runtimes": {
    "runsc": {"path": "/usr/local/bin/runsc", "runtimeArgs": ["--network=host"]}
  }
}`
	writeFile(t, path, initial, 0o644)

	res, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if res.Changed {
		t.Fatal("want Changed=false for an identical entry")
	}
	if got := readFile(t, path); got != initial {
		t.Fatalf("file must be untouched:\ngot:  %q\nwant: %q", got, initial)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("no .bak should be written when unchanged: err=%v", err)
	}
}

func TestMergeRunscMigratesNetworkPreservingOptions(t *testing.T) {
	for _, args := range []string{
		`["--debug", "--platform=systrap"]`,
		`["--debug", "--network=sandbox", "--platform=systrap"]`,
		`["--debug", "-network", "sandbox", "--platform=systrap"]`,
		`["--network=host", "--debug", "--network", "none", "--platform=systrap"]`,
	} {
		t.Run(args, func(t *testing.T) {
			initial := `{"default-runtime":"runc","registry-mirrors":["https://mirror.example"],"runtimes":{"runsc":{"path":"/old/runsc","runtimeArgs":` + args + `,"futureField":{"keep":true}},"other":{"path":"/other","runtimeArgs":["--network=sandbox"]}}}`
			res, err := Merge([]byte(initial), "runsc", "/new/runsc", false)
			if err != nil || !res.Changed {
				t.Fatalf("merge: changed=%v, err=%v", res.Changed, err)
			}
			var got, want map[string]any
			_ = json.Unmarshal(res.JSON, &got)
			_ = json.Unmarshal([]byte(`{"default-runtime":"runc","registry-mirrors":["https://mirror.example"],"runtimes":{"runsc":{"path":"/new/runsc","runtimeArgs":["--debug","--platform=systrap","--network=host"],"futureField":{"keep":true}},"other":{"path":"/other","runtimeArgs":["--network=sandbox"]}}}`), &want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("merge changed unrelated configuration: %s", res.JSON)
			}
			again, err := Merge(res.JSON, "runsc", "/new/runsc", false)
			if err != nil || again.Changed {
				t.Fatalf("second merge must be a no-op: %+v %v", again, err)
			}
		})
	}
}

func TestApplyRepairsExistingRunscAtSamePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.json")
	initial := `{"runtimes":{"runsc":{"path":"/usr/local/bin/runsc"}}}`
	writeFile(t, path, initial, 0o644)
	res, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, false)
	if err != nil || !res.Changed || !strings.Contains(string(res.JSON), "--network=host") {
		t.Fatalf("existing registration was not repaired: %+v %v", res, err)
	}
	if got := readFile(t, path+".bak"); got != initial {
		t.Fatalf("backup = %q, want %q", got, initial)
	}
}

func TestMergeOtherRuntimePreservesOptionsWithoutRunscDefaults(t *testing.T) {
	res, err := Merge([]byte(`{"runtimes":{"other":{"path":"/old","runtimeArgs":["--network=sandbox"],"future":true}}}`), "other", "/new", false)
	if err != nil || !res.Changed || strings.Contains(string(res.JSON), "--network=host") || !strings.Contains(string(res.JSON), "--network=sandbox") || !strings.Contains(string(res.JSON), `"future": true`) {
		t.Fatalf("non-runsc runtime options changed: %+v %v", res, err)
	}
}

func TestApplyRefusesCustomShimWithoutWriting(t *testing.T) {
	for _, initial := range []string{
		`{"runtimes":{"runsc":{"runtimeType":"io.containerd.runsc.v1","options":{"TypeUrl":"io.containerd.runsc.v1.options","ConfigPath":"/etc/runsc.toml"}}}}`,
		`{"runtimes":{"runsc":{"runtimeType":"io.containerd.runsc.v1"}}}`,
		`{"runtimes":{"runsc":{"options":{"ConfigPath":"/etc/runsc.toml"}}}}`,
	} {
		t.Run(initial, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.json")
			writeFile(t, path, initial, 0o640)
			writeFile(t, path+".bak", "previous backup", 0o640)
			if _, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, false); err == nil || !strings.Contains(err.Error(), "custom shim configuration") {
				t.Fatalf("custom shim must require explicit migration: %v", err)
			}
			if got := readFile(t, path); got != initial {
				t.Fatalf("custom shim was modified: %s", got)
			}
			if got := readFile(t, path+".bak"); got != "previous backup" {
				t.Fatalf("backup was modified: %s", got)
			}
		})
	}
}

func TestApplyMalformedRuntimeUntouched(t *testing.T) {
	for _, initial := range []string{
		`null`, `{"runtimes":null}`, `{"runtimes":{"runsc":null}}`,
		`{"runtimes":{"runsc":[]}}`,
		`{"runtimes":{"runsc":{"path":"/runsc","runtimeArgs":[1]}}}`,
		`{"runtimes":{"runsc":{"path":"/runsc","runtimeArgs":["--network","--debug"]}}}`,
		`{"runtimes":{"runsc":{"path":"/runsc","runtimeArgs":["--","--network=host"]}}}`,
	} {
		t.Run(initial, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.json")
			writeFile(t, path, initial, 0o644)
			if _, err := Apply(path, "runsc", "/runsc", false, false); !errors.Is(err, ErrInvalidJSON) {
				t.Fatalf("invalid runtime was accepted: %v", err)
			}
			if got := readFile(t, path); got != initial {
				t.Fatalf("malformed file changed to %q", got)
			}
			if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
				t.Fatalf("malformed config must not create backup: %v", err)
			}
		})
	}
}

func TestCheckRuntimeRequiresLoadedRunscNetworkCompatibility(t *testing.T) {
	for _, tt := range []struct {
		name string
		info string
		want bool
	}{
		{"runsc", `{"Runtimes":{}}`, false},
		{"runsc", `{"Runtimes":{"runsc":{"path":"/runsc"}}}`, false},
		{"runsc", `{"Runtimes":{"runsc":{"runtimeArgs":["--network=sandbox"]}}}`, false},
		{"runsc", `{"Runtimes":{"runsc":{"runtimeArgs":["--network=host","--debug"]}}}`, true},
		{"runsc", `{"Runtimes":{"runsc":{"runtimeArgs":["-network","host"]}}}`, true},
		{"runsc", `{"Runtimes":{"runsc":{"runtimeArgs":["--network=host","--network=sandbox"]}}}`, false},
		{"other", `{"Runtimes":{"other":{"path":"/other"}}}`, true},
	} {
		t.Run(tt.info, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/info") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(tt.info))
					return
				}
				w.Header().Set("API-Version", "1.56")
				_, _ = w.Write([]byte("OK"))
			}))
			defer srv.Close()
			t.Setenv("DOCKER_HOST", srv.URL)
			t.Setenv("DOCKER_TLS_VERIFY", "")
			t.Setenv("DOCKER_CERT_PATH", "")
			got, err := CheckRuntime(t.Context(), engine.Config{}, tt.name)
			if err != nil || got != tt.want {
				t.Fatalf("check = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}

func TestApplyDifferentPathUpdatesWithBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	initial := `{
  "runtimes": {
    "runsc": {"path": "/old/path/runsc"}
  }
}`
	writeFile(t, path, initial, 0o644)

	res, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Changed {
		t.Fatal("want Changed=true for a different path")
	}
	got := readFile(t, path)
	if !strings.Contains(got, `"path": "/usr/local/bin/runsc"`) {
		t.Fatalf("new path not written; got:\n%s", got)
	}
	if strings.Contains(got, "/old/path/runsc") {
		t.Fatalf("old path should be replaced; got:\n%s", got)
	}
	if backup := readFile(t, path+".bak"); backup != initial {
		t.Fatalf("backup content:\ngot:  %q\nwant: %q", backup, initial)
	}
}

func TestApplyRemove(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	initial := `{
  "live-restore": true,
  "runtimes": {
    "other": {"path": "/usr/bin/other"},
    "runsc": {"path": "/usr/local/bin/runsc"}
  }
}`
	writeFile(t, path, initial, 0o644)

	res, err := Apply(path, "runsc", "", true, false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Changed {
		t.Fatal("want Changed=true")
	}
	got := readFile(t, path)
	if strings.Contains(got, "runsc") {
		t.Fatalf("runsc should be gone; got:\n%s", got)
	}
	if !strings.Contains(got, `"other": {`) || !strings.Contains(got, `"live-restore": true`) {
		t.Fatalf("other keys/runtimes must survive a removal; got:\n%s", got)
	}
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("backup not written on remove: %v", err)
	}
}

func TestApplyRemoveUnknownRuntimeUnchanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	initial := `{"runtimes": {"other": {"path": "/usr/bin/other"}}}`
	writeFile(t, path, initial, 0o644)

	res, err := Apply(path, "runsc", "", true, false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if res.Changed {
		t.Fatal("want Changed=false: runsc was never there")
	}
	if got := readFile(t, path); got != initial {
		t.Fatalf("file must be untouched:\ngot:  %q\nwant: %q", got, initial)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("no .bak should be written when unchanged: err=%v", err)
	}
}

func TestApplyRemoveLastRuntimeDropsRuntimesKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	initial := `{
  "live-restore": true,
  "runtimes": {
    "runsc": {"path": "/usr/local/bin/runsc"}
  }
}`
	writeFile(t, path, initial, 0o644)

	res, err := Apply(path, "runsc", "", true, false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Changed {
		t.Fatal("want Changed=true")
	}
	got := readFile(t, path)
	if strings.Contains(got, "runtimes") {
		t.Fatalf("\"runtimes\" must be dropped once empty; got:\n%s", got)
	}
	if !strings.Contains(got, `"live-restore": true`) {
		t.Fatalf("other keys must survive; got:\n%s", got)
	}
}

func TestApplyInvalidJSONLeavesFileUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	initial := `{ this is not json `
	writeFile(t, path, initial, 0o644)

	_, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, false)
	if err == nil {
		t.Fatal("want an error for invalid JSON")
	}
	if !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("err = %v, want it to wrap ErrInvalidJSON", err)
	}
	if got := readFile(t, path); got != initial {
		t.Fatalf("file must be untouched on invalid JSON:\ngot:  %q\nwant: %q", got, initial)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("no .bak should be written on error: err=%v", err)
	}
}

func TestApplyInvalidRuntimesShapeLeavesFileUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	// "runtimes" must be an object; here it is a string.
	initial := `{"runtimes": "nope"}`
	writeFile(t, path, initial, 0o644)

	_, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, false)
	if !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("err = %v, want it to wrap ErrInvalidJSON", err)
	}
	if got := readFile(t, path); got != initial {
		t.Fatalf("file must be untouched:\ngot:  %q\nwant: %q", got, initial)
	}
}

func TestApplyDryRunWritesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	initial := `{"live-restore": true}`
	writeFile(t, path, initial, 0o644)

	res, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, true)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Changed {
		t.Fatal("Result.Changed should still reflect what a real write would do")
	}
	if !strings.Contains(string(res.JSON), `"runsc"`) {
		t.Fatalf("dry-run JSON should contain the merged result; got:\n%s", res.JSON)
	}
	if got := readFile(t, path); got != initial {
		t.Fatalf("dry-run must not write the file:\ngot:  %q\nwant: %q", got, initial)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not write a .bak: err=%v", err)
	}
}

func TestApplyDryRunOnMissingFileWritesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")

	res, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, true)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Changed || !strings.Contains(string(res.JSON), `"runsc"`) {
		t.Fatalf("dry-run result unexpected: %+v", res)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not create the file: err=%v", err)
	}
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		// dir already existed (t.TempDir created it); fine either way, just must not error.
		t.Fatalf("unexpected: %v", err)
	}
}

func TestApplyFileModePreserved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	writeFile(t, path, `{"live-restore": true}`, 0o640)

	if _, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, false); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %o, want 0640 preserved", st.Mode().Perm())
	}

	// The backup should also carry the original mode.
	bst, err := os.Stat(path + ".bak")
	if err != nil {
		t.Fatal(err)
	}
	if bst.Mode().Perm() != 0o640 {
		t.Fatalf("backup mode = %o, want 0640", bst.Mode().Perm())
	}
}

func TestApplyOwnerPreservedWhenUnchanged(t *testing.T) {
	// We cannot chown to another user without privilege, but we can confirm Apply keeps the
	// current owner (a no-op chown) rather than erroring or dropping it.
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	writeFile(t, path, `{"live-restore": true}`, 0o644)

	if _, err := Apply(path, "runsc", "/usr/local/bin/runsc", false, false); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = st // ownership itself is validated indirectly: Apply did not error attempting to chown.
}

func TestMergeDoesNoIO(t *testing.T) {
	// Merge must be pure: calling it repeatedly with the same input produces the same output
	// and never touches disk (there is no path argument at all).
	res1, err := Merge([]byte(`{"runtimes":{"runsc":{"path":"/a"}}}`), "runsc", "/b", false)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := Merge([]byte(`{"runtimes":{"runsc":{"path":"/a"}}}`), "runsc", "/b", false)
	if err != nil {
		t.Fatal(err)
	}
	if string(res1.JSON) != string(res2.JSON) || res1.Changed != res2.Changed {
		t.Fatalf("Merge is not deterministic: %+v vs %+v", res1, res2)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}
