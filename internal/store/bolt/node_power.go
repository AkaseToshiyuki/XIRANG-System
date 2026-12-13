package bolt

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"go.etcd.io/bbolt"
)

var powerBatchesBucket = []byte("node_power_batches")
var powerNodeRequestsBucket = []byte("node_power_latest")

func (store *Store) GetPowerBatch(ctx context.Context, id string) (domain.NodePowerBatch, error) {
	var batch domain.NodePowerBatch
	if err := ctx.Err(); err != nil {
		return batch, err
	}
	err := store.database.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(powerBatchesBucket)
		if bucket == nil {
			return identity.ErrNotFound
		}
		data := bucket.Get([]byte(id))
		if data == nil {
			return identity.ErrNotFound
		}
		return json.Unmarshal(data, &batch)
	})
	return batch, err
}

func (store *Store) PutPowerBatch(ctx context.Context, batch domain.NodePowerBatch, events []domain.AuditEvent, create bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		batches, err := tx.CreateBucketIfNotExists(powerBatchesBucket)
		if err != nil {
			return err
		}
		exists := batches.Get([]byte(batch.ID)) != nil
		if create == exists {
			return identity.ErrConflict
		}
		if create {
			index, err := tx.CreateBucketIfNotExists(powerNodeRequestsBucket)
			if err != nil {
				return err
			}
			for _, target := range batch.Targets {
				if raw := index.Get([]byte(target.NodeID)); raw != nil {
					until, err := time.Parse(time.RFC3339Nano, string(raw))
					if err != nil {
						return err
					}
					if batch.CreatedAt.Before(until) {
						return fmt.Errorf("%w: node already has a recent power request", identity.ErrConflict)
					}
				}
				if target.Status != "failed" {
					if err := index.Put([]byte(target.NodeID), []byte(batch.ExpiresAt.UTC().Format(time.RFC3339Nano))); err != nil {
						return err
					}
				}
			}
		}
		if err := batches.Put([]byte(batch.ID), data); err != nil {
			return err
		}
		for _, event := range events {
			if err := putAudit(tx, event); err != nil {
				return err
			}
		}
		return nil
	})
}
