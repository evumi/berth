package objectstorage

import (
	"context"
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

type mirrorJob struct {
	obj       Object
	targetHit bool
}

// copyListed copies one listed object; n is -1 when there was nothing to copy.
//
// The listing can be long out of date, and outside mirrorDiffer the target serves writes: only a
// Stat right before the copy, after any wait for a slot, keeps what an application just wrote.
func copyListed(ctx context.Context, source, target Client, bucket string, mode int, j mirrorJob) (int64, error) {
	if j.targetHit || mode != mirrorDiffer {
		existing, err := target.Stat(ctx, bucket, j.obj.Key)
		if err != nil && !notFoundObject(err) {
			return -1, err
		}
		if !needsCopy(mode, existing, err == nil, j.obj) {
			return -1, nil
		}
	}
	return copyObject(ctx, source, target, bucket, bucket, j.obj.Key)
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
	jobs := make(chan mirrorJob)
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
			for j := range jobs {
				release, err := m.bgTransferSlot(ctx)
				if err != nil {
					fail(err)
					return
				}
				n, err := copyListed(ctx, source, target, bucketName, mode, j)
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
	srcStream := &listStream{c: source, bucket: bucketName}
	tgtStream := &listStream{c: target, bucket: bucketName}
	tgtAvailable := true
scan:
	for {
		srcObj, hasSrc, err := srcStream.peek(ctx)
		if err != nil {
			fail(err)
			break
		}
		if !hasSrc {
			break
		}
		srcStream.advance()

		if !since.IsZero() && srcObj.LastModified.Before(since) {
			continue
		}
		st.scanned.Add(1)
		st.scannedBytes.Add(srcObj.Size)

		// Merge-join source and target listings to avoid Stat() HEAD storms on unchanged objects.
		skip := false
		targetHit := false
		for tgtAvailable {
			tgtObj, hasTgt, err := tgtStream.peek(ctx)
			if err != nil {
				tgtAvailable = false
				targetHit = true
				break
			}
			if !hasTgt {
				tgtAvailable = false
				break
			}
			if tgtObj.Key < srcObj.Key {
				tgtStream.advance()
				continue
			}
			if tgtObj.Key == srcObj.Key {
				tgtStream.advance()
				targetHit = true
				switch mode {
				case mirrorMissing:
					skip = true
				case mirrorDiffer:
					if tgtObj.Size == srcObj.Size && srcObj.ETag != "" && tgtObj.ETag == srcObj.ETag {
						skip = true
					}
				case mirrorStale:
					if listingUnchanged(srcObj, tgtObj) {
						skip = true
					}
				}
			}
			break
		}
		if skip {
			continue
		}
		select {
		case jobs <- mirrorJob{obj: srcObj, targetHit: targetHit}:
		case <-ctx.Done():
			break scan
		}
	}
	close(jobs)
	wg.Wait()
	return first
}
