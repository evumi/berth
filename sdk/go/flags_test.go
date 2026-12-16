package config

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestFlagsSharedVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "flag-vectors.json"))
	if err != nil {
		t.Fatalf("read vectors: %v", err)
	}
	var vec struct {
		Buckets []struct {
			Input  string `json:"input"`
			Bucket int    `json:"bucket"`
		} `json:"buckets"`
		Cases []struct {
			Name    string      `json:"name"`
			Flag    Flag        `json:"flag"`
			Context EvalContext `json:"context"`
			Expect  struct {
				Enabled bool            `json:"enabled"`
				Variant string          `json:"variant"`
				Value   json.RawMessage `json:"value"`
				Reason  string          `json:"reason"`
				RuleID  string          `json:"rule_id"`
			} `json:"expect"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &vec); err != nil {
		t.Fatal(err)
	}
	for _, b := range vec.Buckets {
		if got := Bucket10000(b.Input); got != b.Bucket {
			t.Errorf("Bucket10000(%q) = %d, want %d", b.Input, got, b.Bucket)
		}
	}
	for _, tc := range vec.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			got := EvaluateFlag(tc.Flag, tc.Context)
			if got.Enabled != tc.Expect.Enabled || got.Variant != tc.Expect.Variant || got.Reason != tc.Expect.Reason || got.RuleID != tc.Expect.RuleID {
				t.Fatalf("got %+v, want %+v", got, tc.Expect)
			}
			var gv, wv any
			_ = json.Unmarshal(got.Value, &gv)
			_ = json.Unmarshal(tc.Expect.Value, &wv)
			gb, _ := json.Marshal(gv)
			wb, _ := json.Marshal(wv)
			if string(gb) != string(wb) {
				t.Fatalf("value = %s, want %s", gb, wb)
			}
		})
	}
}

func TestFlagsClientFallback(t *testing.T) {
	c, err := NewFlags(FlagsOptions{
		Fallback: &FlagsDocument{Flags: []Flag{{
			Key:        "beta_ui",
			Status:     FlagRunning,
			Percentage: 0,
			Salt:       "salt_0123456789abcdef",
			Overrides:  map[string]string{"u_1": "treatment"},
		}}},
		NoPoll: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ok, err := c.IsEnabled(context.Background(), "beta_ui", EvalContext{Subject: "u_1"})
	if err != nil || !ok {
		t.Fatalf("expected enabled: ok=%v err=%v", ok, err)
	}
	ok, err = c.IsEnabled(context.Background(), "beta_ui", EvalContext{Subject: "u_2"})
	if err != nil || ok {
		t.Fatalf("expected disabled: ok=%v err=%v", ok, err)
	}
}
