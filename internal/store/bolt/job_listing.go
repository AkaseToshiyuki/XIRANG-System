package bolt

import (
	"bytes"
	"context"
	"encoding/binary"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"go.etcd.io/bbolt"
)

var jobListingBucket = []byte("jobs_in_listing_order")

const (
	globalListing byte = iota
	ownerListing
	activeOwnerListing
)

type listingFields struct {
	ID        string           `json:"id"`
	OwnerID   string           `json:"ownerId"`
	Status    domain.JobStatus `json:"status"`
	Priority  int32            `json:"priority"`
	CreatedAt time.Time        `json:"createdAt"`
}

func listingPrefix(scope byte, owner string) []byte {
	prefix := []byte{scope}
	if scope == globalListing {
		return prefix
	}
	prefix = binary.AppendUvarint(prefix, uint64(len(owner)))
	return append(prefix, owner...)
}

// Fixed-width complemented integers sort higher priorities and newer times first.
// The job ID breaks ties identically in indexed and in-memory listings.
func (f listingFields) key(scope byte) []byte {
	key := listingPrefix(scope, f.OwnerID)
	if f.Status == domain.JobStatusQueued {
		key = append(key, 0)
		key = binary.BigEndian.AppendUint32(key, ^uint32(f.Priority)^(1<<31))
	} else {
		key = append(key, 1)
	}
	key = binary.BigEndian.AppendUint64(key, ^uint64(f.CreatedAt.Unix())^(1<<63))
	key = binary.BigEndian.AppendUint32(key, ^uint32(f.CreatedAt.Nanosecond()))
	return append(key, f.ID...)
}

func (f listingFields) indexed(scope byte) bool {
	return f.ID != "" && (scope == globalListing || f.OwnerID != "" && (scope == ownerListing || !f.Status.Terminal()))
}

func updateListingIndexes(tx *bbolt.Tx, old jobIndexFields, job domain.Job) error {
	next := listingFields{job.ID, job.OwnerID, job.Status, job.Priority, job.CreatedAt}
	if old.listingFields == next {
		return nil
	}
	index := tx.Bucket(jobListingBucket)
	for _, scope := range []byte{globalListing, ownerListing, activeOwnerListing} {
		had, has := old.indexed(scope), next.indexed(scope)
		if had && has && bytes.Equal(old.key(scope), next.key(scope)) {
			continue
		}
		if had {
			if err := index.Delete(old.key(scope)); err != nil {
				return err
			}
		}
		if has {
			if err := index.Put(next.key(scope), []byte(job.ID)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (store *Store) listOrderedJobs(ctx context.Context, scope byte, owner string, limit int) ([]domain.Job, error) {
	jobs := []domain.Job{}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if scope != globalListing && owner == "" {
		return jobs, nil
	}
	prefix := listingPrefix(scope, owner)
	err := store.database.View(func(tx *bbolt.Tx) error {
		records := tx.Bucket(jobsBucket)
		cursor := tx.Bucket(jobListingBucket).Cursor()
		for key, id := cursor.Seek(prefix); bytes.HasPrefix(key, prefix); key, id = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			job, ok, err := jobByIndexedID(records, id)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			jobs = append(jobs, job)
			if limit > 0 && len(jobs) == limit {
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return jobs, nil
}
