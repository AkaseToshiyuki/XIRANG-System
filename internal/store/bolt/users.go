package bolt

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"go.etcd.io/bbolt"
)

type storedUser struct {
	DirectoryRemoved bool        `json:"directoryRemoved,omitempty"`
	MailGeneration   uint64      `json:"mailGeneration,omitempty"`
	User             domain.User `json:"user"`
	PasswordHash     string      `json:"passwordHash"`
}

func (store *Store) RequestRetiredDataPurge(ctx context.Context, id, username string, uid uint32, audit domain.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(usersBucket)
		raw := bucket.Get([]byte(id))
		if raw == nil {
			return identity.ErrNotFound
		}
		var r storedUser
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		u := &r.User
		if u.ID != id || u.Username != username || u.ComputeUID != uid || u.Status != domain.UserStatusRetired || u.Role != "user" {
			return identity.ErrConflict
		}
		if u.PurgeRetiredData {
			return nil
		}
		u.PurgeRetiredData = true
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if err := bucket.Put([]byte(id), raw); err != nil {
			return err
		}
		return putAudit(tx, audit)
	})
}

// RemoveRetiredDirectoryEntry keeps the reserved login and UID available to node
// reconciliation, accounting and audit without listing the identity for management.
func (store *Store) RemoveRetiredDirectoryEntry(ctx context.Context, id, username string, uid uint32, audit domain.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		record, err := storedAccount(tx, id)
		if err != nil {
			return err
		}
		user := record.User
		if user.ID != id || user.Username != username || user.ComputeUID != uid || user.Status != domain.UserStatusRetired || user.Role != "user" {
			return identity.ErrConflict
		}
		if record.DirectoryRemoved {
			return nil
		}
		record.DirectoryRemoved = true
		encoded, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if err := tx.Bucket(usersBucket).Put([]byte(id), encoded); err != nil {
			return err
		}
		return putAudit(tx, audit)
	})
}

// A retired record keeps its UID permanently: existing files may still carry
// that numeric owner even after every machine has removed the passwd record.
func allocateComputeUID(users *bbolt.Bucket) (uint32, error) {
	next, err := users.NextSequence()
	if err != nil {
		return 0, err
	}
	if next > uint64(domain.MaxComputeUID-domain.ComputeGID) {
		return 0, identity.ErrConflict
	}
	return domain.ComputeGID + uint32(next), nil
}

func backfillComputeUIDs(tx *bbolt.Tx) error {
	users := tx.Bucket(usersBucket)
	var missing []storedUser
	seen := make(map[uint32]bool)
	var highest uint64
	if err := users.ForEach(func(_, raw []byte) error {
		var record storedUser
		if err := json.Unmarshal(raw, &record); err != nil {
			return err
		}
		if record.User.ComputeUID == 0 {
			missing = append(missing, record)
		} else if record.User.ComputeUID > domain.ComputeGID && record.User.ComputeUID <= domain.MaxComputeUID {
			if seen[record.User.ComputeUID] {
				return identity.ErrConflict
			}
			seen[record.User.ComputeUID] = true
			highest = max(highest, uint64(record.User.ComputeUID-domain.ComputeGID))
		} else {
			return identity.ErrInvalid
		}
		return nil
	}); err != nil {
		return err
	}
	if highest > users.Sequence() {
		if err := users.SetSequence(highest); err != nil {
			return err
		}
	}
	for _, record := range missing {
		uid, err := allocateComputeUID(users)
		if err != nil {
			return err
		}
		record.User.ComputeUID = uid
		raw, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if err := users.Put([]byte(record.User.ID), raw); err != nil {
			return err
		}
	}
	return nil
}

func (store *Store) HasUsers(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var found bool
	err := store.database.View(func(tx *bbolt.Tx) error {
		key, _ := tx.Bucket(usersBucket).Cursor().First()
		found = key != nil
		return nil
	})
	return found, err
}

func (store *Store) CreateFirstUser(ctx context.Context, user domain.User, passwordHash string, audit domain.AuditEvent) error {
	_, err := store.createUser(ctx, user, passwordHash, audit, true)
	return err
}

func (store *Store) CreateUser(ctx context.Context, user domain.User, passwordHash string, audit domain.AuditEvent) (domain.User, error) {
	return store.createUser(ctx, user, passwordHash, audit, false)
}

func (store *Store) createUser(ctx context.Context, user domain.User, passwordHash string, audit domain.AuditEvent, requireEmpty bool) (domain.User, error) {
	if err := ctx.Err(); err != nil {
		return domain.User{}, err
	}
	err := store.database.Update(func(tx *bbolt.Tx) error {
		users, names := tx.Bucket(usersBucket), tx.Bucket(usernamesBucket)
		if requireEmpty {
			key, _ := users.Cursor().First()
			if key != nil {
				return identity.ErrConflict
			}
		}
		nameKey := []byte(strings.ToLower(user.Username))
		if users.Get([]byte(user.ID)) != nil || names.Get(nameKey) != nil {
			return identity.ErrConflict
		}
		uid, err := allocateComputeUID(users)
		if err != nil {
			return err
		}
		user.ComputeUID = uid
		if !requireEmpty {
			var settings domain.AccessSettings
			if encoded := tx.Bucket(accessSettingsBucket).Get([]byte("cluster")); encoded != nil {
				if err := json.Unmarshal(encoded, &settings); err != nil {
					return err
				}
			}
			if settings.DefaultUserGroupID != "" {
				if tx.Bucket(userGroupsBucket).Get([]byte(settings.DefaultUserGroupID)) == nil {
					return identity.ErrNotFound
				}
				user.GroupIDs = []string{settings.DefaultUserGroupID}
			}
		}
		record, err := json.Marshal(storedUser{User: user, PasswordHash: passwordHash})
		if err != nil {
			return err
		}
		if err := users.Put([]byte(user.ID), record); err != nil {
			return err
		}
		if user.Email != "" {
			if err := requestChallenge(tx, user, domain.MailVerify, time.Now().UTC()); err != nil {
				return err
			}
		}
		if err := names.Put(nameKey, []byte(user.ID)); err != nil {
			return err
		}
		return putAudit(tx, audit)
	})
	return user, err
}

func storedAccount(tx *bbolt.Tx, id string) (storedUser, error) {
	var u storedUser
	raw := tx.Bucket(usersBucket).Get([]byte(id))
	if raw == nil {
		return u, identity.ErrNotFound
	}
	err := json.Unmarshal(raw, &u)
	return u, err
}

func (store *Store) GetUser(ctx context.Context, id string) (domain.User, string, error) {
	return store.readUser(ctx, func(tx *bbolt.Tx) []byte { return []byte(id) })
}

func (store *Store) GetUserByUsername(ctx context.Context, username string) (domain.User, string, error) {
	return store.readUser(ctx, func(tx *bbolt.Tx) []byte {
		id := tx.Bucket(usernamesBucket).Get([]byte(strings.ToLower(strings.TrimSpace(username))))
		return append([]byte(nil), id...)
	})
}

func (store *Store) readUser(ctx context.Context, id func(*bbolt.Tx) []byte) (domain.User, string, error) {
	if err := ctx.Err(); err != nil {
		return domain.User{}, "", err
	}
	var record storedUser
	err := store.database.View(func(tx *bbolt.Tx) error {
		key := id(tx)
		if len(key) == 0 {
			return identity.ErrNotFound
		}
		encoded := tx.Bucket(usersBucket).Get(key)
		if encoded == nil {
			return identity.ErrNotFound
		}
		return json.Unmarshal(encoded, &record)
	})
	return record.User, record.PasswordHash, err
}

func (store *Store) ListUsers(ctx context.Context) ([]domain.User, error) {
	return store.listUsers(ctx, false)
}

func (store *Store) ListDirectoryUsers(ctx context.Context) ([]domain.User, error) {
	return store.listUsers(ctx, true)
}

func (store *Store) listUsers(ctx context.Context, directoryOnly bool) ([]domain.User, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	users := []domain.User{}
	err := store.database.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(usersBucket).ForEach(func(_, encoded []byte) error {
			var record storedUser
			if err := json.Unmarshal(encoded, &record); err != nil {
				return err
			}
			if !directoryOnly || !record.DirectoryRemoved {
				users = append(users, record.User)
			}
			return nil
		})
	})
	sort.Slice(users, func(i, j int) bool { return users[i].CreatedAt.Before(users[j].CreatedAt) })
	return users, err
}

func (store *Store) UpdateUser(ctx context.Context, id string, update func(*domain.User) error, audit domain.AuditEvent) (domain.User, error) {
	if err := ctx.Err(); err != nil {
		return domain.User{}, err
	}
	var result domain.User
	err := store.database.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(usersBucket)
		encoded := bucket.Get([]byte(id))
		if encoded == nil {
			return identity.ErrNotFound
		}
		var record storedUser
		if err := json.Unmarshal(encoded, &record); err != nil {
			return err
		}
		previous := record.User.Status
		if previous == domain.UserStatusRetired {
			return identity.ErrConflict
		}
		if err := update(&record.User); err != nil {
			return err
		}
		if previous != record.User.Status && record.User.Status != domain.UserStatusActive {
			record.MailGeneration++
			if err := invalidateMailChallenges(tx, id); err != nil {
				return err
			}
		}
		if record.User.Status == domain.UserStatusRetired {
			// Collect before writing: transitions out of queued/suspended remove
			// entries from the live-job index we are iterating.
			var owned []domain.Job
			if err := eachActiveJob(tx, func(job domain.Job) error {
				if job.OwnerID == id {
					owned = append(owned, job)
				}
				return nil
			}); err != nil {
				return err
			}
			for _, job := range owned {
				if _, err := cancelJob(&job, "owner account retired", 0, audit.OccurredAt); err != nil {
					return err
				}
				if err := putJob(tx, job); err != nil {
					return err
				}
			}
			record.PasswordHash = ""
		}
		encoded, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if err := bucket.Put([]byte(id), encoded); err != nil {
			return err
		}
		if previous != record.User.Status && record.User.Status == domain.UserStatusActive {
			now := time.Now().UTC()
			if (previous == domain.UserStatusDisabled || previous == domain.UserStatusRejected) && record.User.Email != "" && !record.User.EmailVerified {
				if err := requestChallenge(tx, record.User, domain.MailVerify, now); err != nil {
					return err
				}
			}
			if err := welcomeMail(tx, record.User, now); err != nil {
				return err
			}
		}
		if err := putAudit(tx, audit); err != nil {
			return err
		}
		result = record.User
		return nil
	})
	return result, err
}
