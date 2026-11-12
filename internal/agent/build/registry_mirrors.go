package build

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/moby/moby/client"
)

const labelMirrors = "berth.buildkit.mirrors"
const buildkitMirrorConfigPath = "/tmp/berth-buildkitd.toml"
const buildkitGHCRMirrorsEnv = "BERTH_BUILDKIT_GHCR_MIRRORS"

// Only node administrator settings are inherited. BuildKit mirrors also resolve tags,
// so Docker's pull-only GHCR hosts.toml must not be imported as equivalent configuration.
// No credentials or tenant build variables enter this registry configuration.
// skipped counts Docker's plain-HTTP mirrors, which BuildKit never inherits.
func (m *daemons) registryMirrors(ctx context.Context) (config []byte, hash string, skipped int, err error) {
	ghcr := configuredGHCRMirrors(os.Getenv(buildkitGHCRMirrorsEnv))
	info, err := m.docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		return nil, "", 0, errors.New("build: cannot read Docker registry mirror configuration")
	}
	var dockerHub []string
	if info.Info.RegistryConfig != nil {
		dockerHub, skipped = withoutPlainHTTP(info.Info.RegistryConfig.Mirrors)
	}
	config, hash, err = buildkitMirrorConfig(dockerHub, ghcr)
	return config, hash, skipped, err
}

// withoutPlainHTTP drops Docker's http:// mirrors (LAN pull-through caches, CI runners):
// BuildKit then reaches Docker Hub over HTTPS instead of downgrading tag resolution or
// refusing to build. Other malformed entries still fail validation.
func withoutPlainHTTP(mirrors []string) ([]string, int) {
	kept := make([]string, 0, len(mirrors))
	for _, value := range mirrors {
		if u, err := url.Parse(value); err == nil && u.Scheme == "http" {
			continue
		}
		kept = append(kept, value)
	}
	return kept, len(mirrors) - len(kept)
}

func configuredGHCRMirrors(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	mirrors := strings.Split(value, ",")
	for i := range mirrors {
		mirrors[i] = strings.TrimSpace(mirrors[i])
	}
	return mirrors
}

func buildkitMirrorConfig(dockerHub, ghcr []string) ([]byte, string, error) {
	if len(dockerHub) == 0 && len(ghcr) == 0 {
		return nil, "", nil
	}
	type registryConfig struct {
		Mirrors []string `toml:"mirrors,omitempty"`
		HTTP    bool     `toml:"http"`
	}
	registries := map[string]registryConfig{}
	sources := []struct {
		host, setting string
		urls          []string
	}{
		{"docker.io", "Docker registry mirrors", dockerHub},
		{"ghcr.io", buildkitGHCRMirrorsEnv, ghcr},
	}
	for _, source := range sources {
		if len(source.urls) == 0 {
			continue
		}
		if len(source.urls) > 32 {
			return nil, "", fmt.Errorf("build: %s has too many mirrors (maximum 32)", source.setting)
		}
		var mirrors []string
		for i, value := range source.urls {
			u, err := url.Parse(value)
			valid := err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Opaque == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.ContainsAny(value, "\\#\r\n\t") && !strings.Contains(u.Path, "\\") && len(value) <= 2048
			if valid {
				if port := u.Port(); port != "" {
					n, e := strconv.Atoi(port)
					valid = e == nil && n > 0 && n <= 65535
				} else if strings.HasSuffix(u.Host, ":") {
					valid = false
				}
				for segment := range strings.SplitSeq(u.Path, "/") {
					if segment == "." || segment == ".." {
						valid = false
					}
				}
			}
			if !valid {
				return nil, "", fmt.Errorf("build: %s entry %d must be HTTPS without credentials, query, fragment, or dot path segments", source.setting, i+1)
			}
			// BuildKit expects host[:port][/path]. Explicitly disable its localhost HTTP
			// default so an administrator's HTTPS URL keeps its original transport.
			mirrors = append(mirrors, u.Host+strings.TrimRight(u.EscapedPath(), "/"))
			if _, exists := registries[u.Host]; !exists {
				registries[u.Host] = registryConfig{HTTP: false}
			}
		}
		registries[source.host] = registryConfig{Mirrors: mirrors, HTTP: false}
	}
	config := struct {
		Registry map[string]registryConfig `toml:"registry"`
	}{Registry: registries}
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(config); err != nil {
		return nil, "", errors.New("build: encode registry mirror configuration")
	}
	sum := sha256.Sum256(b.Bytes())
	return b.Bytes(), hex.EncodeToString(sum[:]), nil
}

func (m *daemons) copyMirrorConfig(ctx context.Context, name string, config []byte) error {
	if len(config) == 0 {
		return nil
	}
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	if err := tw.WriteHeader(&tar.Header{Name: "berth-buildkitd.toml", Mode: 0644, Size: int64(len(config)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := tw.Write(config); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if _, err := m.docker.CopyToContainer(ctx, name, client.CopyToContainerOptions{DestinationPath: "/tmp", Content: &archive}); err != nil {
		return errors.New("build: write BuildKit registry mirror configuration")
	}
	return nil
}
