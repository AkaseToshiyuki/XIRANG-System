package external

import (
	"context"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

func (store *Store) PutInteractiveIdentity(ctx context.Context, binding domain.InteractiveIdentity, previous uint64, audit domain.AuditEvent) error {
	if err := store.Store.PutInteractiveIdentity(ctx, binding, previous, audit); err != nil {
		return err
	}
	return store.persist(ctx)
}

func (store *Store) ReserveInteractive(ctx context.Context, job domain.Job, now time.Time) (domain.Job, error) {
	return afterCall(func() (domain.Job, error) { return store.Store.ReserveInteractive(ctx, job, now) }, func() error { return store.persist(ctx) })
}

func (store *Store) ApplyInteractiveUsage(ctx context.Context, record domain.InteractiveUsageRecord, now time.Time) (domain.Job, bool, error) {
	job, changed, err := store.Store.ApplyInteractiveUsage(ctx, record, now)
	if err != nil {
		return domain.Job{}, false, err
	}
	// Duplicate local commits still need the external durability barrier. An
	// earlier PostgreSQL failure must never become a successful WAL ack on retry.
	if err := store.persist(ctx); err != nil {
		return domain.Job{}, false, err
	}
	return job, changed, nil
}

func (store *Store) NoteInteractiveFailure(ctx context.Context, jobID, nodeID, reason string, now time.Time) error {
	if err := store.Store.NoteInteractiveFailure(ctx, jobID, nodeID, reason, now); err != nil {
		return err
	}
	return store.persist(ctx)
}

func (store *Store) RequestInteractiveResize(ctx context.Context, id string, previous uint64, requestID string, resources domain.ResourceVector, cores uint32, now time.Time) (domain.Job, error) {
	return afterCall(func() (domain.Job, error) {
		return store.Store.RequestInteractiveResize(ctx, id, previous, requestID, resources, cores, now)
	}, func() error { return store.persist(ctx) })
}

func (store *Store) ApplyWorkspaceUsage(ctx context.Context, binding domain.InteractiveIdentity, record domain.InteractiveUsageRecord, at time.Time) (uint64, error) {
	return afterCall(func() (uint64, error) { return store.Store.ApplyWorkspaceUsage(ctx, binding, record, at) }, func() error { return store.persist(ctx) })
}
