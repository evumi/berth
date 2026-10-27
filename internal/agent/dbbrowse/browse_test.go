package dbbrowse

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/client"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestDatabaseBrowseContainerScope(t *testing.T) {
	for _, label := range []string{"berth.org", "berth.service", "berth.env", "berth.instance"} {
		t.Run(label, func(t *testing.T) {
			cli, err := client.NewClientWithOpts(client.WithHost("http://docker.invalid"), client.WithAPIVersion("1.52"), client.WithHTTPClient(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(r.URL.Path, "/containers/ctr/json") {
					t.Fatalf("foreign container executed: %s", r.URL.Path)
				}
				labels := map[string]string{"berth.org": "o", "berth.service": "s", "berth.env": "e", "berth.instance": "i"}
				labels[label] = "foreign"
				b, _ := json.Marshal(map[string]any{"Id": "ctr", "Config": map[string]any{"Labels": labels}, "State": map[string]any{"Running": true}})
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(b))}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			_, err = (&Runner{Docker: cli}).Browse(context.Background(), &agentpb.DatabaseBrowse{ContainerId: "ctr", OrgId: "o", ServiceId: "s", EnvironmentId: "e", InstanceId: "i", Kind: "postgres"})
			if err == nil || !strings.Contains(err.Error(), "scope mismatch") {
				t.Fatal(err)
			}
			res, err := (&Runner{Docker: cli}).Query(context.Background(), &agentpb.DatabaseQuery{ContainerId: "ctr", OrgId: "o", ServiceId: "s", EnvironmentId: "e", InstanceId: "i", Kind: "postgres", Sql: "SELECT 1"})
			if err != nil || res.GetErrorCode() != "unavailable" {
				t.Fatal("SQL container scope mismatch accepted", res, err)
			}
		})
	}
}
func TestDatabaseIdentifiersAndReadBounds(t *testing.T) {
	for _, kind := range []string{"postgres", "mysql", "mongodb"} {
		t.Run(kind, func(t *testing.T) {
			name := "evil\"`; DELETE FROM users; --"
			args, env, err := plan(&agentpb.DatabaseBrowse{Kind: kind, Collection: name}, map[string]string{"POSTGRES_PASSWORD": "test-secret", "MYSQL_PASSWORD": "test-secret"})
			if err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "test-secret") {
				t.Fatal("credential in argv")
			}
			switch kind {
			case "postgres":
				if !strings.Contains(joined, quoted(name, `"`)) || !strings.Contains(strings.Join(env, " "), "default_transaction_read_only=on") {
					t.Fatal(joined)
				}
			case "mysql":
				if !strings.Contains(joined, "START TRANSACTION READ ONLY") || !strings.Contains(joined, quoted(name, "`")) {
					t.Fatal(joined)
				}
			case "mongodb":
				if strings.Contains(joined, "toArray()") || !strings.Contains(joined, "$bsonSize") || !strings.Contains(joined, "batchSize:1") {
					t.Fatal("unbounded MongoDB read")
				}
			}
		})
	}
	var out limitedBuffer
	if _, err := out.Write(make([]byte, maxOutput+1)); err == nil || out.Len() != 0 {
		t.Fatal("unbounded output")
	}
}
