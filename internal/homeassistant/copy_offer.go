package homeassistant

import (
	"context"
	"errors"
)

// copyTarget returns the currently bound target, if any. Retired stores
// may still be read even when the home has no current store.
func (b *InstanceBinding) copyTarget(ctx context.Context) (string, error) {
	if b.Archives == nil {
		return "", nil
	}
	store, err := b.Archives.Bind(ctx)
	if errors.Is(err, ErrNoArchiveStore) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return store.Target(), nil
}
