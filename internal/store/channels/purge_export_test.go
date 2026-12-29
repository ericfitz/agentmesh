//go:build store

package channels

import "context"

// PurgeWithBatch runs Purge with a custom parent-row batch size for tests.
func (s *Store) PurgeWithBatch(ctx context.Context, batch int) error {
	return s.purge(ctx, batch)
}
