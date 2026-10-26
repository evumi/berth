//go:build docker

package backups_test

// libSQL end to end: the database is created by internal/panel/databases (key pair, token,
// sealed private key), deployed by the real orchestrator onto a real agent (HTTP /health check),
// queried over Hrana-over-HTTP with the generated token, backed up through the panel (sqld's
// /dump with a minted read-only token) and the dump restored into a second server.

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/databases"
)

// hrana sends one pipeline of SQL statements and returns the HTTP status and the decoded body.
func hrana(t *testing.T, addr, token string, reqs ...map[string]any) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"requests": append(reqs, map[string]any{"type": "close"})})
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v2/pipeline", bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return res.StatusCode, out
}

func stmt(sql string) map[string]any {
	return map[string]any{"type": "execute", "stmt": map[string]any{"sql": sql}}
}

// firstValue is results[0].response.result.rows[0][0].value, "" when absent; it also fails on
// a pipeline error.
func firstValue(t *testing.T, out map[string]any) string {
	t.Helper()
	b, _ := json.Marshal(out)
	var r struct {
		Results []struct {
			Type     string `json:"type"`
			Error    any    `json:"error"`
			Response struct {
				Result struct {
					Rows [][]struct {
						Value string `json:"value"`
					} `json:"rows"`
				} `json:"result"`
			} `json:"response"`
		} `json:"results"`
	}
	_ = json.Unmarshal(b, &r)
	for _, x := range r.Results {
		if x.Type != "ok" {
			t.Fatalf("pipeline error: %s", b)
		}
	}
	if len(r.Results) == 0 || len(r.Results[0].Response.Result.Rows) == 0 || len(r.Results[0].Response.Result.Rows[0]) == 0 {
		return ""
	}
	return r.Results[0].Response.Result.Rows[0][0].Value
}

func TestLibSQLEndToEnd(t *testing.T) {
	image := env("BERTH_TEST_LIBSQL_IMAGE", "ghcr.io/tursodatabase/libsql-server:v0.24.33")
	e := newE2E(t, image)
	ctx := e.ctx
	svc, inst := e.deployDatabase(t, "libsql", "lite", image)
	addr := inst.BackendAddr
	vars, _, err := e.box.Resolve(ctx, e.os, e.prod.ID, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	token := vars[databases.LibSQLTokenKey]

	// Health answers without a token (that is what the deployment waited for).
	if res, err := http.Get("http://" + addr + "/health"); err != nil || res.StatusCode != 200 {
		t.Fatalf("health: %v %v", res, err)
	}
	// Missing, foreign and read-only tokens are refused for writes.
	if code, _ := hrana(t, addr, "", stmt("SELECT 1")); code != http.StatusUnauthorized {
		t.Fatalf("no token: HTTP %d", code)
	}
	_, foreign, _ := ed25519.GenerateKey(nil)
	if code, _ := hrana(t, addr, databases.MintToken(foreign, "rw", time.Now(), 0), stmt("SELECT 1")); code != http.StatusUnauthorized {
		t.Fatalf("foreign token: HTTP %d", code)
	}
	k, err := e.os.DatabaseKey(ctx, svc.ID, e.prod.ID)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := e.box.OpenOrgSecret(ctx, e.orgID, databases.KeyPurpose, svc.ID+"/"+e.prod.ID, k.KeyCipher, k.KeyNonce)
	if err != nil {
		t.Fatal(err)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	expired := databases.MintToken(priv, "rw", time.Now().Add(-2*time.Hour), time.Hour)
	if code, _ := hrana(t, addr, expired, stmt("SELECT 1")); code != http.StatusUnauthorized {
		t.Fatalf("expired token: HTTP %d", code)
	}
	if code, _ := hrana(t, addr, databases.MintToken(priv, "ro", time.Now(), time.Hour), stmt("CREATE TABLE nope(x)")); code != http.StatusForbidden {
		t.Fatalf("read-only token wrote: HTTP %d", code)
	}

	// The generated token reads and writes.
	marker := "berth-libsql-" + e.run + ` it's "quoted"`
	code, out := hrana(t, addr, token, stmt("CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)"),
		map[string]any{"type": "execute", "stmt": map[string]any{"sql": "INSERT INTO notes (body) VALUES (?)", "args": []any{map[string]any{"type": "text", "value": marker}}}})
	if code != 200 {
		t.Fatalf("write: HTTP %d %v", code, out)
	}
	firstValue(t, out)
	code, out = hrana(t, addr, token, stmt("SELECT body FROM notes"))
	if code != 200 || firstValue(t, out) != marker {
		t.Fatalf("read back: HTTP %d %v", code, out)
	}

	// Neither the server's environment nor any variable holds the private key.
	cins, err := e.cli.ContainerInspect(ctx, inst.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	forms := []string{hex.EncodeToString(seed), base64.StdEncoding.EncodeToString(seed), base64.RawURLEncoding.EncodeToString(seed),
		base64.StdEncoding.EncodeToString(priv), base64.RawURLEncoding.EncodeToString(priv)}
	all := strings.Join(cins.Container.Config.Env, "\n")
	for _, v := range vars {
		all += "\n" + v
	}
	for _, f := range forms {
		if strings.Contains(all, strings.TrimRight(f, "=")) {
			t.Fatal("the private key reached the container or a variable")
		}
	}
	if !strings.Contains(all, "SQLD_AUTH_JWT_KEY="+k.PublicKey) || !strings.Contains(all, "SQLD_NODE=standalone") {
		t.Fatalf("server environment lacks the public key or standalone mode")
	}

	// Backup through the panel.
	got, dump := e.backup(t, svc)
	if !bytes.Contains(dump, []byte("CREATE TABLE IF NOT EXISTS notes")) || !bytes.Contains(dump, []byte(`berth-libsql-`+e.run+` it''s "quoted"`)) ||
		!bytes.HasSuffix(dump, []byte("COMMIT;\n")) {
		t.Fatalf("dump lacks the data:\n%s", dump[:min(2000, len(dump))])
	}
	if bytes.Contains(dump, []byte(token)) {
		t.Fatal("dump contains the token")
	}

	// Restore (API.md): the dump as one Hrana "sequence" into an empty second server.
	c2 := databases.Generate("libsql")
	sv := databases.ServiceVariables("libsql", c2)
	res, err := e.rt.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "ins_restore" + e.run, Image: image, Name: "berth-test-restore-" + e.run,
		Env: sv, ContainerPort: 8080, MemoryMb: 256, Labels: map[string]string{"berth.instance": "ins_restore" + e.run}})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if r, err := http.Get("http://" + res.BackendAddr + "/health"); err == nil && r.StatusCode == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("restore server not healthy")
		}
		time.Sleep(300 * time.Millisecond)
	}
	code, out = hrana(t, res.BackendAddr, c2.Password, map[string]any{"type": "sequence", "sql": string(dump)})
	if code != 200 {
		t.Fatalf("restore: HTTP %d %v", code, out)
	}
	firstValue(t, out)
	code, out = hrana(t, res.BackendAddr, c2.Password, stmt("SELECT body FROM notes"))
	if code != 200 || firstValue(t, out) != marker {
		t.Fatalf("restored data: HTTP %d %v", code, out)
	}
	t.Logf("backup %s: %d bytes gzip, %d bytes SQL; restored into a second server", got.ObjectKey, got.SizeBytes, len(dump))
}
