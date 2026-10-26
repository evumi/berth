//go:build docker

package backup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

func jwt(priv ed25519.PrivateKey, claims string) string {
	b := base64.RawURLEncoding
	s := b.EncodeToString([]byte(`{"alg":"EdDSA","typ":"JWT"}`)) + "." + b.EncodeToString([]byte(claims))
	return s + "." + b.EncodeToString(ed25519.Sign(priv, []byte(s)))
}

func TestBackupLibSQLToMinIO(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pub, priv, _ := ed25519.GenerateKey(nil)
	rw, ro := jwt(priv, `{"a":"rw"}`), jwt(priv, `{"a":"ro"}`)
	id := h.start("libsql", img("BERTH_TEST_LIBSQL_IMAGE", "ghcr.io/tursodatabase/libsql-server:v0.24.33"),
		map[string]string{"SQLD_NODE": "standalone", "SQLD_AUTH_JWT_KEY": base64.RawURLEncoding.EncodeToString(pub)}, 8080, nil)
	ins, err := h.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := httpAddr(ins.Container)
	if !ok {
		t.Fatal("no backend binding")
	}
	marker := "hello-berth-" + h.run
	h.retry("libsql accepts writes", func() bool {
		body := `{"requests":[{"type":"execute","stmt":{"sql":"CREATE TABLE IF NOT EXISTS notes(body TEXT)"}},` +
			`{"type":"execute","stmt":{"sql":"INSERT INTO notes VALUES ('` + marker + `')"}},{"type":"close"}]}`
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v2/pipeline", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+rw)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == 200
	})

	key := h.key("sql")
	res, err := h.runner.Run(ctx, &agentpb.RunBackup{ContainerId: id, Kind: "libsql", ObjectKey: key, Target: h.target,
		DbEnv: map[string]string{"BERTH_DB_TOKEN": ro}})
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	dump, size := h.fetch(key)
	if res.GetSizeBytes() != size || !bytes.Contains(dump, []byte(marker)) || !bytes.HasSuffix(dump, []byte("COMMIT;\n")) {
		t.Fatalf("dump (%d/%d bytes): %s", res.GetSizeBytes(), size, dump)
	}

	t.Run("wrong token: error without the token, no object", func(t *testing.T) {
		_, other, _ := ed25519.GenerateKey(nil)
		bad, k := jwt(other, `{"a":"ro"}`), h.key("sql")
		_, err := h.runner.Run(ctx, &agentpb.RunBackup{ContainerId: id, Kind: "libsql", ObjectKey: k, Target: h.target,
			DbEnv: map[string]string{"BERTH_DB_TOKEN": bad}})
		if err == nil || !strings.Contains(err.Error(), "HTTP 401") || strings.Contains(err.Error(), bad) {
			t.Fatalf("err = %v", err)
		}
		if _, err := h.s3.StatObject(ctx, h.target.Bucket, k, minio.StatObjectOptions{}); err == nil {
			t.Fatal("a refused dump left an object")
		}
	})
}
