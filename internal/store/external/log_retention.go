package external

import (
	"context"
	"github.com/xirang-grid/xirang/internal/domain"
)

func (store *Store) SetLogRetention(ctx context.Context, limit int64, actor domain.Principal) (domain.LogRetention, error) {
	return afterCall(func() (domain.LogRetention, error) { return store.Store.SetLogRetention(ctx, limit, actor) }, func() error { return store.persist(ctx) })
}
