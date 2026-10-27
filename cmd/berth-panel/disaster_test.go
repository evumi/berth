package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestRecoveryKeyCommandCreatesPrivateKeyWithoutPrintingIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recovery.key")
	var out bytes.Buffer
	handled, err := recoveryCommand([]string{"recovery-key", "--key-file", path}, &out)
	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	key, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(key) != 32 || st.Mode().Perm() != 0600 || bytes.Contains(out.Bytes(), key) {
		t.Fatal("key generation exposed or misconfigured the key")
	}
	if _, err = recoveryCommand([]string{"recovery-key", "--key-file", path}, &out); err == nil {
		t.Fatal("replaced an existing key")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(key, after) {
		t.Fatal("existing key changed")
	}
}

func TestRecoveryCommandsValidateArguments(t *testing.T) {
	for _, args := range [][]string{{"backup"}, {"restore"}, {"backup", "--key-file", "missing"}, {"restore", "--key-file", "missing", "--output", "new"}, {"recovery-key", "--key-file", "unused", "extra"}} {
		var out bytes.Buffer
		if handled, err := recoveryCommand(args, &out); !handled || err == nil {
			t.Fatalf("%v: handled=%v err=%v", args, handled, err)
		}
	}
	if handled, err := recoveryCommand([]string{"--version"}, &bytes.Buffer{}); handled || err != nil {
		t.Fatal("intercepted an ordinary panel command")
	}
}
