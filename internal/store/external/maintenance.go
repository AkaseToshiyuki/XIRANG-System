package external

import (
	"context"
	"github.com/xirang-grid/xirang/internal/domain"
)

func (store *Store) SaveMaintenance(ctx context.Context, state domain.Maintenance, previous uint64) error {
	if err := store.Store.SaveMaintenance(ctx, state, previous); err != nil {
		return err
	}
	return store.persist(ctx)
}
