package moeruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
)

func TestCompiledModuleCacheConcurrentIsolation(t *testing.T) {
	const src = `let calls = 0; export default function(input) { globalThis.seen = (globalThis.seen || 0) + 1; calls++; return { id: input.id, calls, seen: globalThis.seen }; }`
	const workers = 16
	const iters = 20

	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)
	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := range iters {
				id := workerID*1000 + i
				in := json.RawMessage(fmt.Sprintf(`{"id":%d}`, id))
				out, err := Execute(context.Background(), Request, src, in, Limits{})
				if err != nil {
					errCh <- fmt.Errorf("worker %d iter %d: %w", workerID, i, err)
					return
				}
				var got struct {
					ID    int `json:"id"`
					Calls int `json:"calls"`
					Seen  int `json:"seen"`
				}
				if err := json.Unmarshal(out, &got); err != nil {
					errCh <- err
					return
				}
				if got.ID != id || got.Calls != 1 || got.Seen != 1 {
					errCh <- fmt.Errorf("isolation violated: got %+v want id=%d calls=1 seen=1", got, id)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
