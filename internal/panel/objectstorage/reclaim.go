package objectstorage

import (
	"context"
)

// Reclaim retains capability data when a deployment preview closes.
func (m *Manager) Reclaim(ctx context.Context, orgID, envID string) error { return nil }

// purge deletes every object in a bucket, following listing pages until none remain.
func purge(ctx context.Context, c Client, bucket string) error {
	cursor := ""
	bd, hasBatch := c.(batchDeleter)
	for {
		page, err := c.List(ctx, bucket, "", cursor, 1000, true)
		if err != nil {
			return upstreamError(err)
		}
		if hasBatch && len(page.Items) > 1 {
			keys := make([]string, len(page.Items))
			for i, o := range page.Items {
				keys[i] = o.Key
			}
			if err = bd.DeleteBatch(ctx, bucket, keys); err != nil {
				return upstreamError(err)
			}
		} else {
			for _, o := range page.Items {
				if err = c.Delete(ctx, bucket, o.Key); err != nil {
					return upstreamError(err)
				}
			}
		}
		if page.Next == "" {
			return nil
		}
		cursor = page.Next
	}
}
