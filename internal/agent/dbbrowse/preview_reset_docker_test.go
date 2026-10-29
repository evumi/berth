//go:build docker

package dbbrowse

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

func TestPreviewResetRealLibSQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	rt, err := docker.New(ctx, docker.Options{BackendIP: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	pub, priv, _ := ed25519.GenerateKey(nil)
	b64 := base64.RawURLEncoding
	body := b64.EncodeToString([]byte(`{"alg":"EdDSA","typ":"JWT"}`)) + "." + b64.EncodeToString([]byte(`{"a":"rw"}`))
	token := body + "." + b64.EncodeToString(ed25519.Sign(priv, []byte(body)))
	run, err := rt.RunContainer(ctx, &agentpb.RunContainer{InstanceId: fmt.Sprintf("ins_reset_%d", time.Now().UnixNano()), Name: fmt.Sprintf("berth-reset-test-%d", time.Now().UnixNano()), Image: "ghcr.io/tursodatabase/libsql-server:v0.24.33", ContainerPort: 8080, MemoryMb: 256, Env: map[string]string{"SQLD_NODE": "standalone", "SQLD_AUTH_JWT_KEY": b64.EncodeToString(pub)}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.RemoveContainer(context.Background(), run.ContainerId)
	query := func(sql string) (*QueryResult, error) {
		out := &QueryResult{}
		err := queryLibSQL(ctx, run.BackendAddr, &agentpb.DatabaseQuery{Sql: sql, Write: true, Token: token}, out)
		return out, err
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err = query(`CREATE TABLE IF NOT EXISTS "parent" (id INTEGER PRIMARY KEY)`); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, sql := range []string{`CREATE TABLE "quoted""table" (id INTEGER REFERENCES parent(id))`, `INSERT INTO parent VALUES(1)`, `INSERT INTO "quoted""table" VALUES(1)`, `CREATE VIEW sample AS SELECT * FROM parent`, `CREATE TRIGGER example AFTER INSERT ON parent BEGIN INSERT INTO "quoted""table" VALUES(new.id); END`, `CREATE TABLE sqliteXuser (id INTEGER)`, `CREATE VIRTUAL TABLE search USING fts5(body)`} {
		if _, err = query(sql); err != nil {
			t.Fatal(sql, err)
		}
	}
	if err = resetPreviewLibSQL(ctx, run.BackendAddr, "bad-token"); err == nil {
		t.Fatal("invalid token accepted")
	}
	out, err := query(`SELECT count(*) FROM parent`)
	if err != nil || len(out.Rows) != 1 || *out.Rows[0][0] != "1" {
		t.Fatalf("unauthorized reset changed data: %+v %v", out, err)
	}
	if err = resetPreviewLibSQL(ctx, run.BackendAddr, token); err != nil {
		t.Fatal(err)
	}
	out, err = query(`SELECT name FROM sqlite_schema WHERE substr(name,1,7) <> 'sqlite_'`)
	if err != nil || len(out.Rows) != 0 {
		raw, _ := json.Marshal(out)
		t.Fatalf("remaining schema: %s %v", raw, err)
	}
	if _, err = query(`CREATE TABLE parent (id INTEGER)`); err != nil {
		t.Fatalf("cannot migrate after reset: %v", err)
	}
}
