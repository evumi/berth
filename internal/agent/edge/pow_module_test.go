package edge

import (
	"bytes"
	"os"
	"testing"
)

func TestPoWWasmModuleStructure(t *testing.T) {
	b := powWasmBytes()
	if len(b) < 350 || len(b) > 2048 {
		t.Fatalf("unexpected wasm size: %d bytes", len(b))
	}
	if !bytes.Equal(b[:8], []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}) {
		t.Fatalf("invalid wasm magic/version: %x", b[:8])
	}
	// If dump path is requested by a local verifier script, emit raw module bytes there.
	if out := os.Getenv("BERTH_DUMP_POW_WASM"); out != "" {
		if err := os.WriteFile(out, b, 0o600); err != nil {
			t.Fatalf("write dump: %v", err)
		}
	}
}
