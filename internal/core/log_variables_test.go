package core

import "testing"

func TestPublicLogVariable(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		public     bool
	}{
		{"PORT", "8080", true}, {"REDIS_PORT", "6379", true}, {"PGPORT", "5432", true},
		{"HTTP_PORT", "0", true}, {"SERVER_PORT", "65535", true},
		{"PORT", "65536", false}, {"PORT", "", false}, {"PORT", "-1", false},
		{"PORT", "+8080", false}, {"PORT", "8080\n", false}, {"PORT", "private-value", false},
		{"PASSWORD", "8080", false}, {"API_TOKEN", "6379", false}, {"SECRET_PORT", "5432", false},
		{"NODE_ENV", "production", true}, {"NODE_ENV", "private-value", false},
		{"LOG_LEVEL", "INFO", true}, {"LOG_LEVEL", "private-value", false},
		{"SECRET", "production", false}, {"CUSTOM", "info", false},
		{"DATABASE_URL", "postgres://user:credential@localhost:5432/db", false},
	} {
		t.Run(tc.key+"/"+tc.value, func(t *testing.T) {
			if got := PublicLogVariable(tc.key, tc.value); got != tc.public {
				t.Fatalf("public = %v, want %v", got, tc.public)
			}
		})
	}
}
