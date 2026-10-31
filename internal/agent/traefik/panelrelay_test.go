package traefik

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestPanelRelayTokenReplacedOrFailsClosed(t *testing.T) {
	doc := "http:\n  services:\n    panel:\n      loadBalancer:\n        servers:\n          - url: \"" + PanelRelayURLToken + "\"\n"
	tests := []struct {
		name        string
		relayURL    string
		wantURL     string
		wantWarning bool
	}{
		{"relay running", "http://127.0.0.1:18091", "http://127.0.0.1:18091", false},
		{"relay not running", "", EdgeClosedURL, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			w := &Writer{Dir: dir, PanelRelayURL: tt.relayURL}
			_, warn, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
				Version:     "0000000000000001-a",
				TraefikYaml: []byte(doc),
			})
			if err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(filepath.Join(dir, configFile))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), PanelRelayURLToken) || !strings.Contains(string(b), tt.wantURL) {
				t.Fatalf("config = %q, want %s in place of the token", b, tt.wantURL)
			}
			if (warn != "") != tt.wantWarning {
				t.Fatalf("warning = %q, want warning %v", warn, tt.wantWarning)
			}
		})
	}
}
