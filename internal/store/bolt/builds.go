package bolt

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"

	buildmanager "github.com/xirang-grid/xirang/internal/build"
	"github.com/xirang-grid/xirang/internal/domain"
	"go.etcd.io/bbolt"
)

func (store *Store) PutBuild(ctx context.Context, build domain.Build) error {
	return store.PutBuildWithAudit(ctx, build, nil)
}

func (store *Store) PutBuildWithAudit(ctx context.Context, build domain.Build, audit *domain.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		if !build.Status.Terminal() && tx.Bucket(buildsBucket).Get([]byte(build.ID)) == nil {
			if err := admitWork(tx); err != nil {
				return err
			}
		}
		if raw := tx.Bucket(buildsBucket).Get([]byte(build.ID)); raw != nil {
			var old domain.Build
			if err := json.Unmarshal(raw, &old); err != nil {
				return err
			}
			if old.Published() {
				if err := tx.Bucket(softwareBucket).Delete(softwareKey(old)); err != nil {
					return err
				}
			}
		}
		if err := indexSoftware(tx, build); err != nil {
			return err
		}
		if err := trackBuildTail(tx, &build); err != nil {
			return err
		}
		encoded, err := json.Marshal(build)
		if err != nil {
			return err
		}
		if err := tx.Bucket(buildsBucket).Put([]byte(build.ID), encoded); err != nil {
			return err
		}
		if audit != nil {
			if err := putAudit(tx, *audit); err != nil {
				return err
			}
		}
		return applyLogBudget(tx)
	})
}

func (store *Store) GetBuild(ctx context.Context, id string) (domain.Build, error) {
	if err := ctx.Err(); err != nil {
		return domain.Build{}, err
	}
	var build domain.Build
	err := store.database.View(func(tx *bbolt.Tx) error {
		encoded := tx.Bucket(buildsBucket).Get([]byte(id))
		if encoded == nil {
			return buildmanager.ErrNotFound
		}
		return json.Unmarshal(encoded, &build)
	})
	return build, err
}

func (store *Store) ListBuilds(ctx context.Context, limit int) ([]domain.Build, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	builds := make([]domain.Build, 0)
	err := store.database.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(buildsBucket).ForEach(func(_, encoded []byte) error {
			var build domain.Build
			if err := json.Unmarshal(encoded, &build); err != nil {
				return err
			}
			builds = append(builds, build)
			return nil
		})
	})
	sort.Slice(builds, func(i, j int) bool { return builds[i].CreatedAt.After(builds[j].CreatedAt) })
	if len(builds) > limit {
		builds = builds[:limit]
	}
	return builds, err
}

func (store *Store) DeleteBuild(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(buildsBucket)
		if bucket.Get([]byte(id)) == nil {
			return buildmanager.ErrNotFound
		}
		var b domain.Build
		if err := json.Unmarshal(bucket.Get([]byte(id)), &b); err != nil {
			return err
		}
		if b.Published() {
			return buildmanager.ErrConflict
		}
		if err := dropLogEntry(tx, logKey('b', id, "")); err != nil {
			return err
		}
		return bucket.Delete([]byte(id))
	})
}

func (store *Store) GetBuildRetentionPolicy(ctx context.Context) (domain.BuildRetentionPolicy, error) {
	if err := ctx.Err(); err != nil {
		return domain.BuildRetentionPolicy{}, err
	}
	var policy domain.BuildRetentionPolicy
	err := store.database.View(func(tx *bbolt.Tx) error {
		encoded := tx.Bucket(buildSettingsBucket).Get([]byte("retention"))
		if encoded == nil {
			return buildmanager.ErrNotFound
		}
		return json.Unmarshal(encoded, &policy)
	})
	return policy, err
}

func (store *Store) PutBuildRetentionPolicy(ctx context.Context, policy domain.BuildRetentionPolicy) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(buildSettingsBucket).Put([]byte("retention"), encoded)
	})
}

var softwareBucket = []byte("published_software_v1")

// Populate existing approved variants once during migration. Later routing
// changes and their index entries share the build write transaction.
func ensureSoftwareIndex(tx *bbolt.Tx) error {
	if tx.Bucket(softwareBucket) != nil {
		return nil
	}
	if _, err := tx.CreateBucket(softwareBucket); err != nil {
		return err
	}
	return tx.Bucket(buildsBucket).ForEach(func(_, raw []byte) error {
		var b domain.Build
		if err := json.Unmarshal(raw, &b); err != nil {
			return err
		}
		return indexSoftware(tx, b)
	})
}

func softwareKey(b domain.Build) []byte {
	a := b.Artifact
	return []byte(a.Application + "\x00" + a.Variant + "\x00" + a.Architecture + "\x00" + b.ID)
}

func indexSoftware(tx *bbolt.Tx, b domain.Build) error {
	if !b.Published() {
		return nil
	}
	index := tx.Bucket(softwareBucket)
	key := softwareKey(b)
	if b.RegisteredSoftware {
		prefix := key[:len(key)-len(b.ID)]
		if k, _ := index.Cursor().Seek(prefix); bytes.HasPrefix(k, prefix) {
			return buildmanager.ErrConflict
		}
	}
	return index.Put(key, []byte(b.ID))
}

func (store *Store) PublishedBuilds(ctx context.Context, application string) ([]domain.Build, error) {
	var prefix []byte
	if application != "" {
		prefix = []byte(application + "\x00")
	}
	var builds []domain.Build
	err := store.database.View(func(tx *bbolt.Tx) error {
		c := tx.Bucket(softwareBucket).Cursor()
		for k, id := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, id = c.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var b domain.Build
			if err := json.Unmarshal(tx.Bucket(buildsBucket).Get(id), &b); err != nil {
				return err
			}
			builds = append(builds, b)
		}
		return ctx.Err()
	})
	return builds, err
}
