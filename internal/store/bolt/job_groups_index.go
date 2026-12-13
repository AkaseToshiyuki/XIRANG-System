package bolt

import (
	"context"
	"encoding/json"

	"github.com/xirang-grid/xirang/internal/domain"
	"go.etcd.io/bbolt"
)

var jobsByGroupBucket = []byte("jobs_by_group")

var finishedAssignmentsBucket = []byte("finished_job_assignments")

func ensureJobUsageIndexes(tx *bbolt.Tx) error {
	if tx.Bucket(jobsByGroupBucket) != nil && tx.Bucket(finishedAssignmentsBucket) != nil {
		return nil
	}
	if _, err := tx.CreateBucketIfNotExists(jobsByGroupBucket); err != nil {
		return err
	}
	if _, err := tx.CreateBucketIfNotExists(finishedAssignmentsBucket); err != nil {
		return err
	}
	return tx.Bucket(jobsBucket).ForEach(func(id, data []byte) error {
		var job domain.Job
		if err := json.Unmarshal(data, &job); err != nil {
			return err
		}
		if err := indexFinishedAssignments(tx, job); err != nil {
			return err
		}
		return updateJobGroupIndex(tx, string(id), "", job.GroupID)
	})
}

func updateJobGroupIndex(tx *bbolt.Tx, id, previous, current string) error {
	if previous == current {
		return nil
	}
	index := tx.Bucket(jobsByGroupBucket)
	if previous != "" {
		if bucket := index.Bucket([]byte(previous)); bucket != nil {
			if err := bucket.Delete([]byte(id)); err != nil {
				return err
			}
		}
	}
	if current == "" {
		return nil
	}
	group, err := index.CreateBucketIfNotExists([]byte(current))
	if err != nil {
		return err
	}
	return group.Put([]byte(id), nil)
}

// ListJobsForGroup includes completed jobs because their workspaces can remain on disk.
func (store *Store) ListJobsForGroup(ctx context.Context, groupID string) ([]domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var jobs []domain.Job
	err := store.database.View(func(tx *bbolt.Tx) error {
		group := tx.Bucket(jobsByGroupBucket).Bucket([]byte(groupID))
		if group == nil {
			return nil
		}
		records := tx.Bucket(jobsBucket)
		return group.ForEach(func(id, _ []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			job, found, err := jobByIndexedID(records, id)
			if err == nil && found {
				jobs = append(jobs, job)
			}
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	sortJobsForListing(jobs)
	return jobs, nil
}

// Only usage receipts consult this index. Late samples must not restore an
// assignment to the live control-command index after its reservation ends.
func indexFinishedAssignments(tx *bbolt.Tx, job domain.Job) error {
	if !job.Status.Terminal() {
		return nil
	}
	index := tx.Bucket(finishedAssignmentsBucket)
	if job.Allocation != nil {
		for _, m := range job.Allocation.Members {
			if m.AssignmentID != "" {
				if err := index.Put([]byte(m.AssignmentID), []byte(job.ID)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if job.AssignmentID != "" {
		return index.Put([]byte(job.AssignmentID), []byte(job.ID))
	}
	return nil
}
