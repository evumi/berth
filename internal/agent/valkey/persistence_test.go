package valkey

import "testing"

func TestCheckPersistence(t *testing.T) {
	for _, tc := range []struct {
		name, info string
		healthy    bool
	}{
		{"healthy", "# Persistence\r\naof_enabled:1\r\naof_last_write_status:ok\r\n", true},
		{"disabled", "aof_enabled:0\r\naof_last_write_status:ok\r\n", false},
		{"disk full", "aof_enabled:1\r\naof_last_write_status:err\r\n", false},
		{"missing fields", "# Persistence\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckPersistence(tc.info); (err == nil) != tc.healthy {
				t.Fatalf("healthy=%v error=%v", tc.healthy, err)
			}
		})
	}
}
