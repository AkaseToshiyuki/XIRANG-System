package bolt

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/enrollment"
	"go.etcd.io/bbolt"
)

var maintenanceKey = []byte("cluster-maintenance")

func maintenanceIn(tx *bbolt.Tx) (domain.Maintenance, error) {
	var state domain.Maintenance
	raw := tx.Bucket(clusterSettingsBucket).Get(maintenanceKey)
	if raw == nil {
		return state, nil
	}
	err := json.Unmarshal(raw, &state)
	return state, err
}

// Test in the same write transaction as admission, including gang reservations.
func admitWork(tx *bbolt.Tx) error {
	s, err := maintenanceIn(tx)
	if err == nil && s.Active {
		return domain.ErrMaintenance
	}
	return err
}

func (store *Store) GetMaintenance(ctx context.Context) (domain.Maintenance, error) {
	var state domain.Maintenance
	if err := ctx.Err(); err != nil {
		return state, err
	}
	err := store.database.View(func(tx *bbolt.Tx) error {
		var err error
		state, err = maintenanceIn(tx)
		return err
	})
	return state, err
}

func (store *Store) SaveMaintenance(ctx context.Context, s domain.Maintenance, previous uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		old, err := maintenanceIn(tx)
		if err != nil {
			return err
		}
		if old.Revision != previous {
			return enrollment.ErrConflict
		}
		raw, err := json.Marshal(s)
		if err != nil {
			return err
		}
		if err = tx.Bucket(clusterSettingsBucket).Put(maintenanceKey, raw); err != nil {
			return err
		}
		if s.Active == old.Active {
			return nil
		}
		action := "cluster.maintenance.enter"
		if !s.Active {
			action = "cluster.maintenance.exit"
		}
		return putAudit(tx, domain.AuditEvent{ID: "maintenance_" + strconv.FormatUint(s.Revision, 10), ActorType: "admin", ActorID: s.Actor, Action: action, TargetKind: "cluster", TargetID: "maintenance", Outcome: "succeeded", OccurredAt: s.ChangedAt})
	})
}
