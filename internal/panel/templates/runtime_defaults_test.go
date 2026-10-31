package templates

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/compose"
)

func TestVaultwardenPublicURLDefault(t *testing.T) {
	tpl, ok := Get("vaultwarden")
	if !ok {
		t.Fatal("missing template")
	}
	plan, err := compose.Parse(context.Background(), []byte(tpl.Compose), compose.Options{})
	if err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(t.TempDir(), "start.sh")
	if err := os.WriteFile(entry, []byte("#!/bin/sh\nprintf '%s' \"$DOMAIN\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	args := append([]string(nil), plan.Services[0].Service.Command...)
	if len(args) != 3 || args[0] != "/bin/sh" || args[1] != "-c" || !strings.HasSuffix(args[2], "exec /start.sh") {
		t.Fatalf("unexpected startup command: %v", args)
	}
	// Substitute only the fixed image entrypoint; inputs remain environment values.
	args[2] = strings.Replace(args[2], "/start.sh", "\"$QA_ENTRYPOINT\"", 1)
	for _, tc := range []struct{ name, domain, public, want string }{
		{"assigned", "", "https://vault.example.com", "https://vault.example.com"},
		{"custom", "https://custom.example.com", "https://assigned.example.com", "https://custom.example.com"},
		{"literal", "", "https://vault.example.com/$(false);literal", "https://vault.example.com/$(false);literal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "QA_ENTRYPOINT=" + entry, "DOMAIN=" + tc.domain, "BERTH_PUBLIC_URL=" + tc.public}
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != tc.want {
				t.Fatalf("output %q, error %v; want %q", out, err, tc.want)
			}
		})
	}
}
