package external

import (
	"context"

	"github.com/xirang-grid/xirang/internal/domain"
)

func (store *Store) PutPowerBatch(ctx context.Context, batch domain.NodePowerBatch, events []domain.AuditEvent, create bool) error {
	if err := store.Store.PutPowerBatch(ctx, batch, events, create); err != nil {
		return err
	}
	return store.persist(ctx)
}
