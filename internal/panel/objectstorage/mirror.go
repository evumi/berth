package objectstorage

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// How a mirror decides that an object has to be copied.
const (
	// mirrorMissing copies what the target lacks and never touches what it holds (a standby that
	// was a primary: it must not overwrite what the new primary wrote since).
	mirrorMissing = iota
	// mirrorDiffer also copies what the target holds in another version. The target is written
	// by this copy alone (a standby, a cluster still being filled, an archive nothing writes to).
	mirrorDiffer
	// mirrorStale copies what the target lacks and what the target holds as a copy of an older
	// version of the source object. An object the target wrote itself is newer and stays: this is
	// the catch-up after a switch, when the target already serves writes.
	mirrorStale
)

// passStats counts one pass over the buckets while it runs.
type passStats struct {
	scanned, scannedBytes atomic.Int64 // objects the source listed
	copied, copiedBytes   atomic.Int64 // objects written to the target
}

// sameVersion reports whether the target already holds the source object. A copy carries the
// source's ETag in its metadata, so a copy of the version that is still current counts; so does
// the reverse (the source is a copy of the target's version).
func sameVersion(existing, o Object) bool {
	return existing.Size == o.Size && (existing.ETag == o.ETag || existing.Metadata["berth-source-etag"] == o.ETag || (o.Metadata["berth-source-etag"] != "" && o.Metadata["berth-source-etag"] == existing.ETag))
}

// staleCopy reports whether the target object is a copy of an older version of o.
func staleCopy(existing, o Object) bool {
	modified := existing.Metadata["berth-source-modified"]
	if modified == "" {
		return false // written on the target itself
	}
	return existing.Metadata["berth-source-etag"] != o.ETag || modified != o.LastModified.UTC().Format(time.RFC3339Nano)
}

func needsCopy(mode int, existing Object, found bool, o Object) bool {
	switch {
	case !found:
		return true
	case mode == mirrorDiffer:
		return !sameVersion(existing, o)
	case mode == mirrorStale:
		return staleCopy(existing, o)
	}
	return false
}

// mirrorBucket copies the objects of one bucket that the target needs (see the modes), three at a
// time, and counts them in st. The bucket is created on the target first. A non-zero since skips
// objects last modified before it.
func (m *Manager) mirrorBucket(ctx context.Context, source, target Client, bucketName string, mode int, since time.Time, st *passStats) error {
	if err := target.CreateBucket(ctx, bucketName); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan Object)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if first == nil {
			first = err
			cancel()
		}
	}
	for range 3 {
		wg.Go(func() {
			for o := range jobs {
				existing, err := target.Stat(ctx, bucketName, o.Key)
				if err != nil && !notFoundObject(err) {
					fail(err)
					return
				}
				if !needsCopy(mode, existing, err == nil, o) {
					continue
				}
				release, err := m.transferSlot(ctx)
				if err != nil {
					fail(err)
					return
				}
				n, err := copyObject(ctx, source, target, bucketName, bucketName, o.Key)
				release()
				if err != nil {
					fail(err)
					return
				}
				if n >= 0 {
					st.copied.Add(1)
					st.copiedBytes.Add(n)
				}
			}
		})
	}
	cursor := ""
scan:
	for {
		page, err := source.List(ctx, bucketName, "", cursor, 1000, true)
		if err != nil {
			fail(err)
			break
		}
		for _, o := range page.Items {
			if !since.IsZero() && o.LastModified.Before(since) {
				continue
			}
			st.scanned.Add(1)
			st.scannedBytes.Add(o.Size)
			select {
			case jobs <- o:
			case <-ctx.Done():
				break scan
			}
		}
		if page.Next == "" {
			break
		}
		if page.Next == cursor {
			fail(errors.New("storage repeated a continuation cursor"))
			break
		}
		cursor = page.Next
	}
	close(jobs)
	wg.Wait()
	return first
}
