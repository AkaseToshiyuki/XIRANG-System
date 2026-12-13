package bolt

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/scheduler"
	"go.etcd.io/bbolt"
)

func workspaceFromBucket(tx *bbolt.Tx, id string) (domain.InteractiveWorkspace, bool, error) {
	var workspace domain.InteractiveWorkspace
	data := tx.Bucket(interactiveWorkspacesBucket).Get([]byte(id))
	if data == nil {
		return workspace, false, nil
	}
	err := json.Unmarshal(data, &workspace)
	return workspace, true, err
}
func putInteractiveWorkspace(tx *bbolt.Tx, workspace domain.InteractiveWorkspace) error {
	data, err := json.Marshal(workspace)
	if err != nil {
		return err
	}
	return tx.Bucket(interactiveWorkspacesBucket).Put([]byte(workspace.ID), data)
}

// The project quota and its reservation belong to the persistent workspace.
// Each allocation carries the same physical limit in its lease and holds
// only its own compute resources in Task.Resources.
func reserveWorkspace(tx *bbolt.Tx, job *domain.Job, node *domain.Node, now time.Time) error {
	limit := job.Task.Resources.EphemeralStorageBytes
	if limit == 0 {
		return nil
	}
	id := domain.InteractiveWorkspaceID(job.Interactive.Identity)
	workspace, found, err := workspaceFromBucket(tx, id)
	if err != nil {
		return err
	}
	if !found {
		workspace = domain.InteractiveWorkspace{ID: id, Identity: job.Interactive.Identity, OwnerName: job.OwnerName, CreatedAt: now.UTC(), Usage: domain.InteractiveAllocation{Identity: job.Interactive.Identity, Revision: 1}}
	}
	if workspace.Identity != job.Interactive.Identity || limit < workspace.LimitBytes {
		return scheduler.ErrConflict
	}
	// Attribute a new or increased reservation to the queue and project
	// whose admission is being checked in this transaction.
	if workspace.ActiveJobID == "" || limit > workspace.LimitBytes {
		workspace.Queue, workspace.ProjectID = job.Queue, job.ProjectID
	}
	if workspace.ActiveJobID == "" {
		workspace.ActiveJobID = job.ID
	}
	if err := setWorkspaceReservation(tx, &workspace, node, limit); err != nil {
		return err
	}
	job.Task.Resources.EphemeralStorageBytes = 0
	return nil
}

func setWorkspaceReservation(tx *bbolt.Tx, workspace *domain.InteractiveWorkspace, node *domain.Node, limit int64) error {
	remaining, err := node.Allocated.Subtract(domain.ResourceVector{EphemeralStorageBytes: workspace.LimitBytes})
	if err != nil {
		return err
	}
	node.Allocated, err = addResourcesChecked(remaining, domain.ResourceVector{EphemeralStorageBytes: limit})
	if err != nil {
		return err
	}
	workspace.LimitBytes = limit
	return putInteractiveWorkspace(tx, *workspace)
}

func retainWorkspace(tx *bbolt.Tx, job domain.Job, limit int64, now time.Time) error {
	if limit == 0 {
		return nil
	}
	workspace, found, err := workspaceFromBucket(tx, domain.InteractiveWorkspaceID(job.Interactive.Identity))
	if err != nil {
		return err
	}
	if !found {
		return scheduler.ErrConflict
	}
	if workspace.ActiveJobID == job.ID {
		workspace.ActiveJobID = ""
		if err := eachActiveJob(tx, func(other domain.Job) error {
			if workspace.ActiveJobID == "" && other.ID != job.ID && other.Interactive != nil && other.Interactive.Identity == workspace.Identity {
				workspace.ActiveJobID = other.ID
			}
			return nil
		}); err != nil {
			return err
		}
	}
	node, err := nodeFromBucket(tx, job.NodeID)
	if err != nil {
		return err
	}
	if err := setWorkspaceReservation(tx, &workspace, &node, limit); err != nil {
		return err
	}
	node.Revision++
	node.UpdatedAt = now.UTC()
	return putNode(tx, node)
}

// Schema 3 charged the sole active allocation for its workspace. Move that
// charge to the existing workspace row without changing Node.Allocated.
func migrateInteractiveWorkspaceReservations(tx *bbolt.Tx) error {
	if err := eachActiveJob(tx, func(job domain.Job) error {
		if job.Interactive == nil || job.Task.Resources.EphemeralStorageBytes == 0 {
			return nil
		}
		workspace, found, err := workspaceFromBucket(tx, domain.InteractiveWorkspaceID(job.Interactive.Identity))
		if err != nil {
			return err
		}
		if !found || workspace.ActiveJobID != job.ID || workspace.LimitBytes != job.Task.Resources.EphemeralStorageBytes {
			return fmt.Errorf("workspace reservation mismatch for %s", job.ID)
		}
		lease := job.Interactive.AppliedResources(job.Task.Resources)
		job.Interactive.Lease = &lease
		job.Task.Resources.EphemeralStorageBytes = 0
		raw, err := json.Marshal(job)
		if err != nil {
			return err
		}
		return tx.Bucket(jobsBucket).Put([]byte(job.ID), raw)
	}); err != nil {
		return err
	}
	return requireInteractiveSchema(tx)
}

func (store *Store) ListInteractiveWorkspaces(ctx context.Context, owner string) ([]domain.InteractiveWorkspace, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := []domain.InteractiveWorkspace{}
	err := store.database.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(interactiveWorkspacesBucket).ForEach(func(_, data []byte) error {
			var workspace domain.InteractiveWorkspace
			if err := json.Unmarshal(data, &workspace); err != nil {
				return err
			}
			if owner == "" || workspace.Identity.OwnerID == owner {
				result = append(result, workspace)
			}
			return nil
		})
	})
	return result, err
}

func (store *Store) ApplyWorkspaceUsage(ctx context.Context, binding domain.InteractiveIdentity, record domain.InteractiveUsageRecord, received time.Time) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	id := domain.InteractiveWorkspaceID(binding)
	if binding.Validate() != nil || record.JobID != id || record.AllocationID != id || record.NodeID != binding.NodeID || record.Revision != 1 || record.Phase != "storage" || record.ResourceChange != nil || record.Final || record.EmptyVerified || record.Counters.CPUUsageMicros != 0 || record.Counters.MemoryByteSeconds != (domain.FractionalCounter{}) || record.Counters.GPUDeviceSeconds != (domain.FractionalCounter{}) || record.Counters.WallTimeNanos != 0 || !record.Counters.WorkspaceByteSeconds.Valid() || !domain.ValidInteractiveID(record.Epoch) || !domain.ValidInteractiveID(record.BootID) || record.Sequence == 0 || record.IntervalStart.IsZero() || record.IntervalEnd.Before(record.IntervalStart) || record.IntervalEnd.After(received.Add(time.Minute)) {
		return 0, scheduler.ErrInvalidJob
	}
	key := []byte(fmt.Sprintf("%s\x00%020d", id, record.Sequence))
	err := store.updateReceipt(ctx, key, func(tx *bbolt.Tx, readPrevious func(*domain.InteractiveUsageInterval) error) error {
		workspace, found, err := workspaceFromBucket(tx, id)
		if err != nil {
			return err
		}
		if !found || workspace.Identity != binding {
			return identity.ErrForbidden
		}
		current := &workspace.Usage
		if record.Sequence <= current.Sequence {
			var previous domain.InteractiveUsageInterval
			if err := readPrevious(&previous); err != nil {
				return err
			}
			a, _ := json.Marshal(previous.InteractiveUsageRecord)
			b, _ := json.Marshal(record)
			if !slices.Equal(a, b) {
				return scheduler.ErrConflict
			}
			return nil
		}
		if record.Sequence != current.Sequence+1 {
			return scheduler.ErrConflict
		}
		previous := current.Counters
		if current.Sequence > 0 {
			if record.IntervalStart.Before(current.LastIntervalEnd) || !record.Gap && !record.IntervalStart.Equal(current.LastIntervalEnd) {
				return scheduler.ErrConflict
			}
			if record.Epoch != current.Epoch || record.BootID != current.BootID {
				if !record.Gap || record.Epoch == current.Epoch {
					return scheduler.ErrConflict
				}
				previous = domain.InteractiveCounters{}
			}
		}
		delta, err := record.Counters.Subtract(previous)
		if err != nil {
			return err
		}
		if record.IntervalEnd.Equal(record.IntervalStart) && delta != (domain.InteractiveCounters{}) {
			return scheduler.ErrInvalidJob
		}
		current.Total.WorkspaceByteSeconds, err = current.Total.WorkspaceByteSeconds.Add(delta.WorkspaceByteSeconds)
		if err != nil {
			return err
		}
		var gapStart *time.Time
		if record.Gap {
			at := current.LastIntervalEnd
			if at.IsZero() {
				at = workspace.CreatedAt
			}
			gapStart = &at
		}
		current.Counters, current.BootID, current.Epoch, current.Sequence, current.LastIntervalEnd = record.Counters, record.BootID, record.Epoch, record.Sequence, record.IntervalEnd.UTC()
		current.AccountingGap = current.AccountingGap || record.Gap
		workspace.Bytes = record.WorkspaceBytes
		workspace.PeakBytes = max(workspace.PeakBytes, record.WorkspaceBytes)
		interval := domain.InteractiveUsageInterval{InteractiveUsageRecord: record, OwnerID: binding.OwnerID, OwnerName: workspace.OwnerName, Delta: delta, GapStart: gapStart}
		if err := putUsageInterval(tx, key, interval); err != nil {
			return err
		}
		return putInteractiveWorkspace(tx, workspace)
	})
	return record.Sequence, err
}
