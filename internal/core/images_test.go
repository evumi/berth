package core

import "testing"

func TestImageRegistryHost(t *testing.T) {
	for _, tt := range []struct {
		image, host string
		ok          bool
	}{
		{"ghcr.io/acme/app:1", "ghcr.io", true},
		{"registry.example.com:5000/app", "registry.example.com:5000", true},
		{"localhost/app", "localhost", true},
		{"localhost:5000/app", "localhost:5000", true},
		{"[::1]:5000/app", "[::1]:5000", true},
		{"Registry/app", "Registry", true}, // upper case: Docker reads a host
		// Docker Hub namespaces, whatever credential has the same name.
		{"acme/postgres:17", "", false},
		{"registry/app", "", false},
		{"postgres:17", "", false},
		{"/app", "", false},
	} {
		host, ok := ImageRegistryHost(tt.image)
		if host != tt.host || ok != tt.ok {
			t.Errorf("%s: %q %v", tt.image, host, ok)
		}
	}
}
