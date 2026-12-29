//go:build store

package channels

import "context"

// PurgeWithBatch runs Purge with a custom parent-row batch size for tests.
func (s *Store) PurgeWithBatch(ctx context.Context, batch int) error {
	return s.purge(ctx, batch)
}

// PurgeChannelForTest runs purgeChannel directly on ch to test the repeated
// deleted_at guard against a live channel.
func (s *Store) PurgeChannelForTest(ctx context.Context, ch int64) error {
	return s.purgeChannel(ctx, ch, purgeBatch)
}
