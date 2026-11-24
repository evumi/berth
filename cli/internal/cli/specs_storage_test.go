package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const storage = prj + "/storage"

var storageCases = []specCase{
	{spec: "storage get", args: []string{"storage", "get", "--org", "org_1", "--project", "prj_1", "--env", "env_1"}, method: "GET", uri: storage + "?environment=env_1"},
	{spec: "storage set", args: []string{"storage", "set", "--org", "org_1", "--project", "prj_1", "--enabled", "--mode", "managed", "--node", "node_1"}, method: "PUT", uri: storage, body: `{"enabled":true,"mode":"managed","node_id":"node_1"}`},
	{spec: "storage set", args: []string{"storage", "set", "--org", "org_1", "--project", "prj_1", "--enabled=false"}, method: "PUT", uri: storage, body: `{"enabled":false}`},
	{spec: "storage set", args: []string{"storage", "set", "--org", "org_1", "--project", "prj_1", "--enabled", "--env", "env_1"}, method: "PUT", uri: storage + "?environment=env_1", body: `{"enabled":true}`},
	{spec: "storage bucket-create", args: []string{"storage", "bucket-create", "--org", "org_1", "--project", "prj_1", "--name", "assets", "--existing"}, method: "POST", uri: storage + "/buckets", body: `{"name":"assets","existing":true}`},
	{spec: "storage bucket-update", args: []string{"storage", "bucket-update", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--public", "--cors", "[]"}, method: "PATCH", uri: storage + "/buckets/bkt_1", body: `{"public":true,"cors":[]}`},
	{spec: "storage objects", args: []string{"storage", "objects", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--prefix", "img/", "--limit", "50"}, method: "GET", uri: storage + "/buckets/bkt_1/objects?limit=50&prefix=img%2F"},
	{spec: "storage upload", args: []string{"storage", "upload", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--key", "a.txt", "--file", "@FILE@"}, file: "x", method: "PUT", uri: storage + "/buckets/bkt_1/objects/content?key=a.txt"},
	{spec: "storage download", args: []string{"storage", "download", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--key", "a.txt"}, method: "GET", uri: storage + "/buckets/bkt_1/objects/content?key=a.txt"},
	{spec: "storage delete", args: []string{"storage", "delete", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--keys", "a.txt,b/c.txt"}, method: "POST", uri: storage + "/buckets/bkt_1/objects/delete", body: `{"keys":["a.txt","b/c.txt"]}`},
	{spec: "storage presign", args: []string{"storage", "presign", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--key", "up.bin", "--method", "PUT", "--content-type", "text/plain", "--expires-seconds", "600"}, method: "POST", uri: storage + "/buckets/bkt_1/presign", body: `{"key":"up.bin","method":"PUT","content_type":"text/plain","expires_seconds":600}`},
	{spec: "storage presign", args: []string{"storage", "presign", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--key", "a"}, method: "POST", uri: storage + "/buckets/bkt_1/presign", body: `{"key":"a","method":"GET"}`},
	{spec: "storage bind", args: []string{"storage", "bind", "--org", "org_1", "--project", "prj_1", "--service", "svc_1", "--bucket", "bkt_1", "--permission", "write"}, method: "POST", uri: storage + "/bindings", body: `{"service_id":"svc_1","bucket":"bkt_1","permission":"write"}`},
	{spec: "storage unbind", args: []string{"storage", "unbind", "--org", "org_1", "--project", "prj_1", "--binding", "bnd_1"}, method: "DELETE", uri: storage + "/bindings/bnd_1"},
	{spec: "storage replica-add", args: []string{"storage", "replica-add", "--org", "org_1", "--project", "prj_1", "--mode", "node", "--source-bucket", "bkt_1", "--node", "node_2"}, method: "POST", uri: storage + "/replicas", body: `{"mode":"node","source_bucket":"bkt_1","node_id":"node_2"}`},
	{spec: "storage replica-sync", args: []string{"storage", "replica-sync", "--org", "org_1", "--project", "prj_1", "--replica", "rep_1"}, method: "POST", uri: storage + "/replicas/rep_1/sync"},
	{spec: "storage replica-remove", args: []string{"storage", "replica-remove", "--org", "org_1", "--project", "prj_1", "--replica", "rep_1"}, method: "DELETE", uri: storage + "/replicas/rep_1"},
	{spec: "storage domains", args: []string{"storage", "domains", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: storage + "/domains"},
	{spec: "storage domain-add", args: []string{"storage", "domain-add", "--org", "org_1", "--project", "prj_1", "--hostname", "assets.example.com", "--bucket", "bkt_1"}, method: "POST", uri: storage + "/domains", body: `{"hostname":"assets.example.com","bucket":"bkt_1"}`},
	{spec: "storage domain-add", args: []string{"storage", "domain-add", "--org", "org_1", "--project", "prj_1", "--hostname", "s3.example.com", "--kind", "endpoint"}, method: "POST", uri: storage + "/domains", body: `{"hostname":"s3.example.com","kind":"endpoint"}`},
	{spec: "storage domain-remove", args: []string{"storage", "domain-remove", "--org", "org_1", "--project", "prj_1", "--domain", "dom_1"}, method: "DELETE", uri: storage + "/domains/dom_1"},
	{spec: "storage domain-dns-check", args: []string{"storage", "domain-dns-check", "--org", "org_1", "--project", "prj_1", "--domain", "dom_1"}, method: "POST", uri: storage + "/domains/dom_1/dns-check"},
	{spec: "storage endpoint", args: []string{"storage", "endpoint", "--org", "org_1", "--project", "prj_1", "--domain", "dom_1"}, method: "PUT", uri: storage + "/endpoint", body: `{"domain_id":"dom_1"}`},

	{spec: "d2 get", args: []string{"d2", "get", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: prj + "/d2"},
	{spec: "d2 set", args: []string{"d2", "set", "--org", "org_1", "--project", "prj_1", "--enabled"}, method: "PUT", uri: prj + "/d2", body: `{"enabled":true}`},
	{spec: "d2 set", args: []string{"d2", "set", "--org", "org_1", "--project", "prj_1", "--enabled", "--env", "env_1"}, method: "PUT", uri: prj + "/d2?environment=env_1", body: `{"enabled":true}`},
	{spec: "d2 bind", args: []string{"d2", "bind", "--org", "org_1", "--project", "prj_1", "--service", "svc_1"}, method: "POST", uri: prj + "/d2/bindings", body: `{"service_id":"svc_1"}`},
	{spec: "d2 unbind", args: []string{"d2", "unbind", "--org", "org_1", "--project", "prj_1", "--service", "svc_1"}, method: "DELETE", uri: prj + "/d2/bindings/svc_1"},
	{spec: "d2 browse", args: []string{"d2", "browse", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--collection", "t"}, method: "POST", uri: prj + "/d2/data?environment=env_1", body: `{"collection":"t"}`},
	{spec: "d2 query", args: []string{"d2", "query", "--org", "org_1", "--project", "prj_1", "--sql", "select 1"}, method: "POST", uri: prj + "/d2/query", body: `{"sql":"select 1"}`},

	{spec: "worker get", args: []string{"worker", "get", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: prj + "/worker"},
	{spec: "worker create", args: []string{"worker", "create", "--org", "org_1", "--project", "prj_1"}, method: "POST", uri: prj + "/worker", body: `{}`},
	{spec: "worker create", args: []string{"worker", "create", "--org", "org_1", "--project", "prj_1", "--database", "libsql", "--d2", "--repo-url", "https://github.com/x/w", "--branch", "main"}, method: "POST", uri: prj + "/worker", body: `{"database":"libsql","d2":true,"source":{"repo_url":"https://github.com/x/w","branch":"main"}}`},
	{spec: "worker create", args: []string{"worker", "create", "--org", "org_1", "--project", "prj_1", "--github-repo-id", "12345"}, method: "POST", uri: prj + "/worker", body: `{"source":{"github_repo_id":12345}}`},
	{spec: "worker save", args: []string{"worker", "save", "--org", "org_1", "--project", "prj_1", "--data-file", "@FILE@"}, file: `{"revision":"abc","files":[{"path":"index.js","content":"x"}],"dependencies":{},"database":"none"}`, method: "PUT", uri: prj + "/worker", body: `{"revision":"abc","files":[{"path":"index.js","content":"x"}],"dependencies":{},"database":"none"}`},
	{spec: "worker save", args: []string{"worker", "save", "--org", "org_1", "--project", "prj_1", "--data-file", "@FILE@", "--dependencies", `{"hono":"4.6.0"}`}, file: `{"revision":"abc","files":[{"path":"index.js","content":"x"}]}`, method: "PUT", uri: prj + "/worker", body: `{"revision":"abc","files":[{"path":"index.js","content":"x"}],"dependencies":{"hono":"4.6.0"}}`},
	{spec: "worker versions", args: []string{"worker", "versions", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: prj + "/worker/versions"},
	{spec: "worker version", args: []string{"worker", "version", "--org", "org_1", "--project", "prj_1", "--revision", "abc123"}, method: "GET", uri: prj + "/worker/versions/abc123"},
	{spec: "worker deploy", args: []string{"worker", "deploy", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--revision", "abc123"}, method: "POST", uri: prj + "/worker/deploy", body: `{"environment_id":"env_1","revision":"abc123"}`},
	{spec: "worker deploy", args: []string{"worker", "deploy", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--override-reason", "hotfix"}, method: "POST", uri: prj + "/worker/deploy", body: `{"environment_id":"env_1","override_reason":"hotfix"}`},
	{spec: "worker invoke", args: []string{"worker", "invoke", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--path", "/health"}, method: "POST", uri: prj + "/worker/invoke", body: `{"environment_id":"env_1","method":"GET","path":"/health"}`},
	{spec: "worker invoke", args: []string{"worker", "invoke", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--path", "/items", "--method", "POST", "--headers", `{"X-A":"1"}`, "--body", `{"n":1}`}, method: "POST", uri: prj + "/worker/invoke", body: `{"environment_id":"env_1","method":"POST","path":"/items","headers":{"X-A":"1"},"body":"{\"n\":1}"}`},

	// validation
	{args: []string{"storage", "set", "--org", "org_1", "--project", "prj_1", "--mode", "managed"}, errContains: "--enabled"},
	{args: []string{"storage", "upload", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--file", "x"}, errContains: "--key is required"},
	{args: []string{"storage", "upload", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--key", "k"}, errContains: "--file is required"},
	{args: []string{"storage", "download", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1"}, errContains: "--key is required"},
	{args: []string{"worker", "save", "--org", "org_1", "--project", "prj_1"}, errContains: "--revision is required"},
	{args: []string{"d2", "set", "--org", "org_1", "--project", "prj_1"}, errContains: "--enabled"},
	{spec: "storage standbys", args: []string{"storage", "standbys", "--org", "org_1", "--project", "prj_1", "--nodes", "node_2,node_3"}, method: "PUT", uri: storage + "/standbys", body: `{"nodes":["node_2","node_3"]}`},
	{spec: "storage standbys", args: []string{"storage", "standbys", "--org", "org_1", "--project", "prj_1", "--nodes", ""}, method: "PUT", uri: storage + "/standbys", body: `{"nodes":[]}`},
	{spec: "storage standbys", args: []string{"storage", "standbys", "--org", "org_1", "--project", "prj_1", "--nodes", "node_2,node_3", "--read-nodes", "node_3"}, method: "PUT", uri: storage + "/standbys", body: `{"nodes":["node_2","node_3"],"read_nodes":["node_3"]}`},
	{spec: "storage standbys", args: []string{"storage", "standbys", "--org", "org_1", "--project", "prj_1", "--nodes", "node_2", "--read-nodes", ""}, method: "PUT", uri: storage + "/standbys", body: `{"nodes":["node_2"],"read_nodes":[]}`},
	{spec: "storage cluster-set", args: []string{"storage", "cluster-set", "--org", "org_1", "--project", "prj_1", "--nodes", "n1,n2,n3", "--replicas", "2", "--allow-stretch"}, method: "PUT", uri: storage + "/cluster", body: `{"nodes":["n1","n2","n3"],"replicas":2,"allow_stretch":true}`},
	{spec: "storage member-remove", args: []string{"storage", "member-remove", "--org", "org_1", "--project", "prj_1", "--member", "svc_m1"}, method: "POST", uri: storage + "/cluster/members/svc_m1/remove"},
	{spec: "storage member-replace", args: []string{"storage", "member-replace", "--org", "org_1", "--project", "prj_1", "--member", "svc_m1", "--node", "n4"}, method: "POST", uri: storage + "/cluster/members/svc_m1/replace", body: `{"node_id":"n4"}`},
	{spec: "storage member-replace", args: []string{"storage", "member-replace", "--org", "org_1", "--project", "prj_1", "--member", "svc_m1"}, method: "POST", uri: storage + "/cluster/members/svc_m1/replace"},
	{spec: "storage cluster-repair", args: []string{"storage", "cluster-repair", "--org", "org_1", "--project", "prj_1"}, method: "POST", uri: storage + "/cluster/repair"},
	{spec: "storage migrate", args: []string{"storage", "migrate", "--org", "org_1", "--project", "prj_1", "--nodes", "n1,n2,n3"}, method: "POST", uri: storage + "/cluster/migrate", body: `{"nodes":["n1","n2","n3"]}`},
	{spec: "storage migrate", args: []string{"storage", "migrate", "--org", "org_1", "--project", "prj_1"}, method: "POST", uri: storage + "/cluster/migrate", body: `{}`},
	{spec: "storage migrate-cancel", args: []string{"storage", "migrate-cancel", "--org", "org_1", "--project", "prj_1"}, method: "POST", uri: storage + "/cluster/migrate/cancel"},
	{spec: "storage archive-rollback", args: []string{"storage", "archive-rollback", "--org", "org_1", "--project", "prj_1", "--confirm", "demo"}, method: "POST", uri: storage + "/archive/rollback", body: `{"confirm":"demo"}`},
	{args: []string{"storage", "archive-rollback", "--org", "org_1", "--project", "prj_1"}, errContains: "--confirm is required"},
	{spec: "storage archive-delete", args: []string{"storage", "archive-delete", "--org", "org_1", "--project", "prj_1", "--confirm", "demo"}, method: "DELETE", uri: storage + "/archive", body: `{"confirm":"demo"}`},
	{spec: "storage bucket-cache", args: []string{"storage", "bucket-cache", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1"}, method: "GET", uri: storage + "/buckets/bkt_1/cache"},
	{spec: "storage bucket-cache-set", args: []string{"storage", "bucket-cache-set", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--mode", "revalidate", "--ttl-seconds", "120", "--max-object-mb", "16"}, method: "PUT", uri: storage + "/buckets/bkt_1/cache", body: `{"mode":"revalidate","ttl_seconds":120,"max_object_mb":16}`},
	{args: []string{"storage", "bucket-cache-set", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1"}, errContains: "one of --mode"},
	{spec: "storage bucket-cache-purge", args: []string{"storage", "bucket-cache-purge", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--prefix", "/img/"}, method: "POST", uri: storage + "/buckets/bkt_1/cache/purge", body: `{"prefix":"/img/"}`},
}

func TestTextUploadDownload(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	var got capture
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		got.method, got.uri, got.contentType, got.length = r.Method, r.URL.RequestURI(), r.Header.Get("Content-Type"), r.ContentLength
		got.body, _ = io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/build-log"):
			w.Header().Set("Content-Type", "text/plain")
			io.WriteString(w, "==> Build\nstep 1\n")
		case r.Method == "PUT":
			w.WriteHeader(204)
		default:
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write([]byte{0, 1, 2})
		}
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	common := []string{"--panel", server.URL, "--config-dir", s.dir}
	var out bytes.Buffer
	if err := Run(context.Background(), append([]string{"deployment", "log", "--org", "org_1", "--deployment", "dep_1"}, common...), &out, io.Discard, "test"); err != nil {
		t.Fatal(err)
	}
	if out.String() != "==> Build\nstep 1\n" {
		t.Fatalf("text %q", out.String())
	}
	dir := t.TempDir()
	in := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(in, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Run(context.Background(), append([]string{"storage", "upload", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--key", "a/b.txt", "--file", in, "--content-type", "text/plain", "--overwrite", "true"}, common...), &out, io.Discard, "test"); err != nil {
		t.Fatal(err)
	}
	if got.method != "PUT" || got.uri != "/api/v1/orgs/org_1/projects/prj_1/storage/buckets/bkt_1/objects/content?key=a%2Fb.txt&overwrite=true" || got.contentType != "text/plain" || got.length != 7 || string(got.body) != "payload" {
		t.Fatalf("upload %+v", got)
	}
	if !strings.Contains(out.String(), "7 bytes") {
		t.Fatalf("upload output %q", out.String())
	}
	target := filepath.Join(dir, "out.bin")
	if err := Run(context.Background(), append([]string{"storage", "download", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--key", "a/b.txt", "--output", target}, common...), io.Discard, io.Discard, "test"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(target); err != nil || !bytes.Equal(b, []byte{0, 1, 2}) {
		t.Fatalf("download %v %v", b, err)
	}
	if got.uri != "/api/v1/orgs/org_1/projects/prj_1/storage/buckets/bkt_1/objects/content?key=a%2Fb.txt" {
		t.Fatalf("download uri %s", got.uri)
	}
	// An existing file is never overwritten.
	if err := Run(context.Background(), append([]string{"storage", "download", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--key", "a/b.txt", "--output", target}, common...), io.Discard, io.Discard, "test"); err == nil {
		t.Fatal("overwrote the output file")
	}
	if err := Run(context.Background(), append([]string{"storage", "upload", "--org", "org_1", "--project", "prj_1", "--bucket", "bkt_1", "--key", "k", "--file", dir}, common...), io.Discard, io.Discard, "test"); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("directory upload: %v", err)
	}
}
