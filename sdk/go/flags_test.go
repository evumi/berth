package config

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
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
	// Closing client causes subsequent calls to return ErrClosed (H7).
	c.Close()
	if _, err := c.IsEnabled(context.Background(), "beta_ui", EvalContext{Subject: "u_1"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("after Close() got %v, want ErrClosed", err)
	}
}

func TestFlagsClientUnauthorizedDoesNotMaskWithFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"bad token"}}`))
	}))
	defer srv.Close()

	c, err := NewFlags(FlagsOptions{
		URL:      srv.URL,
		Token:    "bcfg_bad_token",
		Fallback: &FlagsDocument{Flags: []Flag{{Key: "beta_ui", Status: FlagCompleted, Percentage: 100, Salt: "salt_12345678"}}},
		NoPoll:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, err = c.IsEnabled(context.Background(), "beta_ui", EvalContext{Subject: "u_1"})
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("401 with fallback got %v, want ErrUnauthorized", err)
	}
}

func TestFlagsClientWatchStartsPollAndDetectsEmptyETagChange(t *testing.T) {
	var stage atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := stage.Load()
		if st == 0 {
			stage.Store(1)
			w.Header().Set("Berth-Flags-Version", "1")
			_, _ = w.Write([]byte(`{"flags":[{"key":"f1","status":"off","percentage":0,"salt":"salt_12345678"}]}`))
			return
		}
		w.Header().Set("Berth-Flags-Version", "2")
		_, _ = w.Write([]byte(`{"flags":[{"key":"f1","status":"completed","percentage":100,"salt":"salt_12345678"}]}`))
	}))
	defer srv.Close()

	c, err := NewFlags(FlagsOptions{
		URL:        srv.URL,
		Token:      "bcfg_test_token",
		MinBackoff: 10 * time.Millisecond,
		MaxBackoff: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	updated := make(chan FlagStatus, 4)
	stop := c.Watch(func(doc FlagsDocument) {
		if len(doc.Flags) > 0 {
			// Mutate our copy to ensure Watch deep-clones without racing with the client.
			st := doc.Flags[0].Status
			doc.Flags[0].Key = "mutated_by_watcher"
			select {
			case updated <- st:
			default:
			}
		}
	})
	defer stop()

	deadline := time.After(2 * time.Second)
	for {
		select {
		case st := <-updated:
			if st == FlagCompleted {
				// Ensure watcher mutation did not corrupt internal cache.
				ok, err := c.IsEnabled(context.Background(), "f1", EvalContext{Subject: "u_1"})
				if err != nil || !ok {
					t.Fatalf("cache corrupted after watcher mutation: ok=%v err=%v", ok, err)
				}
				return
			}
		case <-deadline:
			t.Fatal("Watch did not observe change when ETag was empty")
		}
	}
}

func TestFlagsNaNPercentageSafe(t *testing.T) {
	res := EvaluateFlag(Flag{
		Key:        "nan_flag",
		Status:     FlagRunning,
		Percentage: math.NaN(),
		Salt:       "salt_12345678",
	}, EvalContext{Subject: "u_1"})
	if res.Enabled {
		t.Fatalf("NaN percentage must not enable flag: %+v", res)
	}
}
