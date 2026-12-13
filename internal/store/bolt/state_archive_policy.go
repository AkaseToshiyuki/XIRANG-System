package bolt

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"go.etcd.io/bbolt"
)

var archivePolicyKey = []byte("state_archive_policy_v1")

func stateArchivePolicy(tx *bbolt.Tx) (domain.StateArchivePolicy, error) {
	p := domain.StateArchivePolicy{LimitBytes: domain.DefaultStateLimit}
	b := tx.Bucket(clusterSettingsBucket)
	if b == nil {
		return p, nil
	}
	raw := b.Get(archivePolicyKey)
	if raw == nil {
		return p, nil
	}
	err := json.Unmarshal(raw, &p)
	if err == nil && !p.Valid() {
		err = identity.ErrInvalid
	}
	return p, err
}

func (s *Store) StateArchivePolicy(ctx context.Context) (p domain.StateArchivePolicy, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	err = s.database.View(func(tx *bbolt.Tx) error { p, err = stateArchivePolicy(tx); return err })
	return
}

func (s *Store) SaveStateArchivePolicy(ctx context.Context, p domain.StateArchivePolicy, actor domain.Principal) error {
	if actor.Subject == "" || actor.Role != "admin" {
		return identity.ErrForbidden
	}
	if !p.Valid() {
		return identity.ErrInvalid
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.database.Update(func(tx *bbolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		cur, err := stateArchivePolicy(tx)
		if err != nil || cur == p {
			return err
		}
		if err := tx.Bucket(clusterSettingsBucket).Put(archivePolicyKey, data); err != nil {
			return err
		}
		at := time.Now().UTC()
		return putAudit(tx, domain.AuditEvent{ID: "state_archive_" + strconv.FormatInt(at.UnixNano(), 10), OccurredAt: at, ActorType: actor.AuthMethod, ActorID: actor.Subject, Action: "cluster.state.archive", TargetKind: "cluster", TargetID: "state", Outcome: "updated", Details: map[string]string{"spaceId": p.SpaceID, "directory": p.Directory, "limitBytes": strconv.FormatInt(p.LimitBytes, 10)}})
	})
}

// A bbolt file keeps spare pages and preallocation after old records move out.
// Capacity pressure is measured against pages currently in use.
func (s *Store) StateArchiveSizes(ctx context.Context) (used, file int64, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	stat, err := os.Stat(s.database.Path())
	if err != nil {
		return
	}
	file = stat.Size()
	err = s.database.View(func(tx *bbolt.Tx) error {
		free := s.database.Stats()
		used = max(int64(0), tx.Size()-int64(free.FreeAlloc))
		return nil
	})
	return
}
