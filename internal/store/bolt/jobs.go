package bolt

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/scheduler"
	"go.etcd.io/bbolt"
)

func (store *Store) CreateJob(ctx context.Context, job domain.Job) error {
	_, err := store.CreateJobs(ctx, []domain.Job{job}, "", "")
	return err
}

type submissionReceipt struct {
	Digest string
	IDs    []string
}

var scriptReceipts = []byte("job-script-receipts-v1")

func readReceipt(tx *bbolt.Tx, b *bbolt.Bucket, key []byte, owner, digest string) ([]domain.Job, error) {
	if b == nil {
		return nil, nil
	}
	raw := b.Get(key)
	if raw == nil {
		return nil, nil
	}
	var receipt submissionReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, err
	}
	if receipt.Digest != digest || len(receipt.IDs) == 0 {
		return nil, scheduler.ErrConflict
	}
	result := make([]domain.Job, len(receipt.IDs))
	for i, id := range receipt.IDs {
		job, err := jobFromBucket(tx, id)
		if err != nil {
			return nil, err
		}
		if job.OwnerID != owner {
			return nil, scheduler.ErrConflict
		}
		result[i] = job
	}
	return result, nil
}

// ReplaySubmission can answer a lost response without resolving an application
// or rereading a mutable manifest. CreateJobs repeats this check atomically.
func (store *Store) ReplaySubmission(ctx context.Context, owner, key, digest string) ([]domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hash := sha256.Sum256([]byte(owner + "\x00" + key))
	var result []domain.Job
	err := store.database.View(func(tx *bbolt.Tx) error {
		var err error
		result, err = readReceipt(tx, tx.Bucket(scriptReceipts), hash[:], owner, digest)
		return err
	})
	return result, err
}

// Idempotency is scoped to the authenticated owner. A receipt contains only
// job IDs and a digest. It cannot disclose another owner's result or request.
func (store *Store) CreateJobs(ctx context.Context, jobs []domain.Job, key, digest string) ([]domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(jobs) == 0 || len(jobs) > 1000 || len(key) > 128 || (key != "" && len(digest) != 64) {
		return nil, scheduler.ErrInvalidJob
	}
	first := jobs[0]
	result := jobs
	err := store.database.Update(func(tx *bbolt.Tx) error {
		var bucket *bbolt.Bucket
		hash := sha256.Sum256([]byte(first.OwnerID + "\x00" + key))
		if key != "" {
			var err error
			bucket, err = tx.CreateBucketIfNotExists(scriptReceipts)
			if err != nil {
				return err
			}
			prior, err := readReceipt(tx, bucket, hash[:], first.OwnerID, digest)
			if err != nil || prior != nil {
				result = prior
				return err
			}
		}
		if err := admitWork(tx); err != nil {
			return err
		}
		if len(jobs) > 1 && (first.ArrayID == "" || int(first.ArraySize) != len(jobs)) {
			return scheduler.ErrInvalidJob
		}
		if err := checkAdmission(tx, first, jobs[1:]); err != nil {
			return err
		}
		receipt := submissionReceipt{Digest: digest}
		for _, job := range jobs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if job.ID == "" || job.IsInteractive() || job.ArrayID != first.ArrayID || job.OwnerID != first.OwnerID || job.Queue != first.Queue || job.Priority != first.Priority || job.Task.Timeout != first.Task.Timeout || job.BatchConcurrency != first.BatchConcurrency || job.Status != first.Status {
				return scheduler.ErrInvalidJob
			}
			if tx.Bucket(jobsBucket).Get([]byte(job.ID)) != nil {
				return scheduler.ErrConflict
			}
			if err := putJob(tx, job); err != nil {
				return err
			}
			if key != "" {
				receipt.IDs = append(receipt.IDs, job.ID)
			}
		}
		if key != "" {
			data, err := json.Marshal(receipt)
			if err != nil {
				return err
			}
			return bucket.Put(hash[:], data)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func checkAdmission(tx *bbolt.Tx, job domain.Job, rest []domain.Job) error {
	if tx.Bucket(jobsBucket).Get([]byte(job.ID)) != nil {
		return scheduler.ErrConflict
	}
	if job.IsInteractive() {
		return scheduler.ErrInvalidJob
	}
	if !job.Status.Terminal() {
		policy, err := queuePolicy(tx, job.Queue)
		if err != nil {
			return err
		}
		if policy.AllowPreemption {
			if err := authorizePreemptor(tx, job, policy, time.Now()); err != nil {
				return err
			}
		}
		if err := enforceOwnerAdmissionBatch(tx, job, rest); err != nil {
			return err
		}
	}
	return nil
}

func (store *Store) GetJob(ctx context.Context, id string) (domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, err
	}
	var job domain.Job
	err := store.database.View(func(tx *bbolt.Tx) error {
		encoded := tx.Bucket(jobsBucket).Get([]byte(id))
		if encoded == nil {
			return scheduler.ErrNotFound
		}
		return json.Unmarshal(encoded, &job)
	})
	return job, err
}

func (store *Store) ListJobs(ctx context.Context, limit int) ([]domain.Job, error) {
	return store.listOrderedJobs(ctx, globalListing, "", limit)
}

// ListJobsForOwner returns only the given owner's jobs in the standard listing
// order. It reads the owner index rather than scanning every job, so the cost
// follows how much work that one owner has submitted instead of how large the
// cluster's history has grown. Selecting the owner before applying the limit is
// also what keeps a caller's page from being crowded out by other owners' jobs.
func (store *Store) ListJobsForOwner(ctx context.Context, ownerID string, limit int) ([]domain.Job, error) {
	return store.listOrderedJobs(ctx, ownerListing, ownerID, limit)
}

// ListActiveJobsForOwner returns every non-terminal job belonging to an owner.
// It is deliberately unbounded: quota accounting that silently drops jobs past
// a fixed window under-counts usage and lets the quota be exceeded.
func (store *Store) ListActiveJobsForOwner(ctx context.Context, ownerID string) ([]domain.Job, error) {
	return store.listOrderedJobs(ctx, activeOwnerListing, ownerID, 0)
}

// ListAllJobs returns every job with no limit. The scheduler needs the complete
// history: dependency resolution has to see a prerequisite that already
// succeeded, and fair-share accounting decays the usage of finished jobs.
func (store *Store) ListAllJobs(ctx context.Context) ([]domain.Job, error) {
	return store.listOrderedJobs(ctx, globalListing, "", 0)
}

// ListActiveJobs returns every non-terminal job in the cluster, read from the
// active index so the cost follows the live working set rather than the whole
// history.
func (store *Store) ListActiveJobs(ctx context.Context) ([]domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	jobs := make([]domain.Job, 0)
	err := store.database.View(func(tx *bbolt.Tx) error {
		records := tx.Bucket(jobsBucket)
		return tx.Bucket(activeJobsBucket).ForEach(func(id, _ []byte) error {
			job, ok, err := jobByIndexedID(records, id)
			if err != nil || !ok {
				return err
			}
			if err := allocationCredential(tx, &job); err != nil {
				return err
			}
			jobs = append(jobs, job)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sortJobsForListing(jobs)
	return jobs, nil
}

// ListJobsFinishedSince returns the jobs that reached a terminal state at or
// after the given instant, read from the completion index so the cost follows
// the window asked for rather than the whole history.
func (store *Store) ListJobsFinishedSince(ctx context.Context, since time.Time) ([]domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lower := finishedIndexKey(since, "")
	jobs := make([]domain.Job, 0)
	err := store.database.View(func(tx *bbolt.Tx) error {
		records := tx.Bucket(jobsBucket)
		cursor := tx.Bucket(jobsFinishedBucket).Cursor()
		for key, _ := cursor.Seek(lower); key != nil; key, _ = cursor.Next() {
			separator := bytes.IndexByte(key, 0)
			if separator < 0 {
				continue
			}
			job, ok, err := jobByIndexedID(records, key[separator+1:])
			if err != nil || !ok {
				if err != nil {
					return err
				}
				continue
			}
			jobs = append(jobs, job)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortJobsForListing(jobs)
	return jobs, nil
}

// jobByIndexedID loads the record an index entry points at. A missing record
// means the index outlived its job, which is reported as absent rather than as
// an error so one stale entry cannot fail an entire listing.
func jobByIndexedID(records *bbolt.Bucket, id []byte) (domain.Job, bool, error) {
	encoded := records.Get(id)
	if encoded == nil {
		return domain.Job{}, false, nil
	}
	var job domain.Job
	if err := json.Unmarshal(encoded, &job); err != nil {
		return domain.Job{}, false, err
	}
	return job, true, nil
}

// sortJobsForListing orders queued work first by descending priority so the
// scheduler and the console agree on what is next, then everything else newest
// first.
func sortJobsForListing(jobs []domain.Job) {
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].Status == domain.JobStatusQueued && jobs[j].Status == domain.JobStatusQueued && jobs[i].Priority != jobs[j].Priority {
			return jobs[i].Priority > jobs[j].Priority
		}
		if jobs[i].Status == domain.JobStatusQueued && jobs[j].Status != domain.JobStatusQueued {
			return true
		}
		if jobs[i].Status != domain.JobStatusQueued && jobs[j].Status == domain.JobStatusQueued {
			return false
		}
		if jobs[i].CreatedAt.Equal(jobs[j].CreatedAt) {
			return jobs[i].ID < jobs[j].ID
		}
		return jobs[i].CreatedAt.After(jobs[j].CreatedAt)
	})
}

func (store *Store) UpdateGroupJobStorageQuota(ctx context.Context, groupID string, quotaBytes int64, now time.Time) ([]domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	updated := []domain.Job{}
	err := store.database.Update(func(tx *bbolt.Tx) error {
		// bbolt leaves the result undefined if the bucket being iterated is
		// modified during ForEach, so the matches are collected first and
		// written afterwards.
		if err := tx.Bucket(jobsBucket).ForEach(func(_, encoded []byte) error {
			var job domain.Job
			if err := json.Unmarshal(encoded, &job); err != nil {
				return err
			}
			if !jobUsesPolicyGroup(job, groupID) || job.Status.Terminal() {
				return nil
			}
			job.StorageQuotaBytes, job.UpdatedAt = quotaBytes, now.UTC()
			updated = append(updated, job)
			return nil
		}); err != nil {
			return err
		}
		for _, job := range updated {
			if err := putJob(tx, job); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (store *Store) UpdateUserJobStorageQuota(ctx context.Context, ownerID string, quotaBytes int64, now time.Time) ([]domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	updated := []domain.Job{}
	err := store.database.Update(func(tx *bbolt.Tx) error {
		// bbolt leaves the result undefined if the bucket being iterated is
		// modified during ForEach, so the matches are collected first and
		// written afterwards.
		if err := tx.Bucket(jobsBucket).ForEach(func(_, encoded []byte) error {
			var job domain.Job
			if err := json.Unmarshal(encoded, &job); err != nil {
				return err
			}
			if job.OwnerID != ownerID || job.Status.Terminal() {
				return nil
			}
			job.StorageQuotaBytes, job.UpdatedAt = quotaBytes, now.UTC()
			updated = append(updated, job)
			return nil
		}); err != nil {
			return err
		}
		for _, job := range updated {
			if err := putJob(tx, job); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (store *Store) SetGroupJobsSuspended(ctx context.Context, groupID string, suspended bool, reason string, now time.Time) ([]domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	updated := []domain.Job{}
	err := store.database.Update(func(tx *bbolt.Tx) error {
		// Matches are collected before anything is written: bbolt leaves the
		// result undefined if the iterated bucket is modified during ForEach.
		if err := tx.Bucket(jobsBucket).ForEach(func(_, encoded []byte) error {
			var job domain.Job
			if err := json.Unmarshal(encoded, &job); err != nil {
				return err
			}
			if !jobUsesPolicyGroup(job, groupID) {
				return nil
			}
			if job.AssignmentID != "" || (job.Status != domain.JobStatusQueued && (job.Status != domain.JobStatusSuspended || job.BlockReason == nil || job.BlockReason.Code != "group_disabled")) {
				return nil
			}
			groups := append([]string(nil), job.SuspendedPolicyGroupIDs...)
			if len(groups) == 0 && job.BlockReason != nil && job.BlockReason.Details["groupId"] != "" {
				groups = append(groups, job.BlockReason.Details["groupId"])
			}
			if suspended {
				if !containsGroup(groups, groupID) {
					groups = append(groups, groupID)
				}
				sort.Strings(groups)
				job.Status, job.Reason, job.SuspendedPolicyGroupIDs, job.UpdatedAt = domain.JobStatusSuspended, reason, groups, now.UTC()
				job.BlockReason = groupDisabledBlockReason(reason, groups, now)
			} else {
				remaining := removeGroup(groups, groupID)
				if len(remaining) == len(groups) {
					return nil
				}
				job.SuspendedPolicyGroupIDs, job.UpdatedAt = remaining, now.UTC()
				if len(remaining) == 0 {
					job.Status, job.Reason, job.BlockReason = domain.JobStatusQueued, "", nil
				} else {
					job.Status, job.Reason = domain.JobStatusSuspended, reason
					job.BlockReason = groupDisabledBlockReason(reason, remaining, now)
				}
			}
			updated = append(updated, job)
			return nil
		}); err != nil {
			return err
		}
		for _, job := range updated {
			if err := putJob(tx, job); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func groupDisabledBlockReason(reason string, groups []string, now time.Time) *domain.JobBlockReason {
	details := map[string]string{"groupIds": strings.Join(groups, ",")}
	if len(groups) > 0 {
		details["groupId"] = groups[0]
	}
	return &domain.JobBlockReason{Code: "group_disabled", Category: "policy", Message: reason, Details: details, ObservedAt: now.UTC()}
}

func containsGroup(groups []string, groupID string) bool {
	for _, id := range groups {
		if id == groupID {
			return true
		}
	}
	return false
}

func removeGroup(groups []string, groupID string) []string {
	result := make([]string, 0, len(groups))
	for _, id := range groups {
		if id != groupID {
			result = append(result, id)
		}
	}
	return result
}

func jobUsesPolicyGroup(job domain.Job, groupID string) bool {
	if job.GroupID == groupID {
		return true
	}
	for _, id := range job.PolicyGroupIDs {
		if id == groupID {
			return true
		}
	}
	return false
}

func (store *Store) FailQueuedJob(ctx context.Context, jobID, reason string, now time.Time) (domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, err
	}
	var result domain.Job
	err := store.database.Update(func(tx *bbolt.Tx) error {
		job, err := jobFromBucket(tx, jobID)
		if err != nil {
			return err
		}
		if job.Status != domain.JobStatusQueued || job.AssignmentID != "" {
			return scheduler.ErrConflict
		}
		finished := now.UTC()
		job.Status, job.Reason, job.UpdatedAt, job.FinishedAt = domain.JobStatusFailed, reason, finished, &finished
		if err := putJob(tx, job); err != nil {
			return err
		}
		result = job
		return nil
	})
	return result, err
}

// UpdateQueuedJobBlock persists scheduler diagnostics without changing queue
// order or resource reservations. Repeated identical observations are a no-op
// so the one-second scheduling reconciliation does not create write churn.
func (store *Store) UpdateQueuedJobBlock(ctx context.Context, jobID string, block *domain.JobBlockReason, now time.Time) (domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, err
	}
	var result domain.Job
	err := store.database.Update(func(tx *bbolt.Tx) error {
		job, err := jobFromBucket(tx, jobID)
		if err != nil {
			return err
		}
		if job.Status != domain.JobStatusQueued || job.AssignmentID != "" || job.Allocation != nil {
			return scheduler.ErrConflict
		}
		if equalJobBlockReason(job.BlockReason, block) {
			result = job
			return nil
		}
		if block == nil {
			job.BlockReason = nil
			job.Reason = ""
		} else {
			copy := *block
			copy.ObservedAt = now.UTC()
			copy.Details = cloneStringMap(block.Details)
			job.BlockReason = &copy
			job.Reason = copy.Message
		}
		job.UpdatedAt = now.UTC()
		if err := putJob(tx, job); err != nil {
			return err
		}
		result = job
		return nil
	})
	return result, err
}

func equalJobBlockReason(left, right *domain.JobBlockReason) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if left.Code != right.Code || left.Category != right.Category || left.Message != right.Message || len(left.Details) != len(right.Details) {
		return false
	}
	for key, value := range left.Details {
		if right.Details[key] != value {
			return false
		}
	}
	return true
}

func cloneStringMap(input map[string]string) map[string]string {
	if len(input) == 0 {
		return nil
	}
	result := make(map[string]string, len(input))
	for key, value := range input {
		result[key] = value
	}
	return result
}

func (store *Store) AssignJob(ctx context.Context, jobID, nodeID, assignmentID string, now time.Time) (domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, err
	}
	var assigned domain.Job
	err := store.database.Update(func(tx *bbolt.Tx) error {
		if err := admitWork(tx); err != nil {
			return err
		}
		job, err := jobFromBucket(tx, jobID)
		if err != nil {
			return err
		}
		if job.IsInteractive() || job.Status != domain.JobStatusQueued || job.AssignmentID != "" ||
			int64(job.Attempt) >= int64(job.MaxAttempts)+int64(job.PreemptionCount) {
			return scheduler.ErrConflict
		}
		node, err := nodeFromBucket(tx, nodeID)
		if err != nil {
			return err
		}
		if err := enforceInteractiveIsolation(tx, job, node.ID); err != nil {
			return err
		}
		if !scheduler.NodeFitsJob(node, job) {
			return scheduler.ErrNoCapacity
		}
		job.NodeID = nodeID
		if err := enforceNodeReservation(tx, job, nodeID, now); err != nil {
			return err
		}
		if err := enforceQueueAdmission(tx, job, now); err != nil {
			return err
		}
		node.Allocated = node.Allocated.Add(job.Task.Resources)
		node.UpdatedAt = now.UTC()
		node.Revision++
		job.Attempt++
		job.AssignmentID, job.NodeID = assignmentID, nodeID
		job.Status, job.UpdatedAt = domain.JobStatusAssigned, now.UTC()
		job.Reason, job.BlockReason, job.ExitCode, job.StartedAt, job.FinishedAt = "", nil, 0, nil, nil
		job.PreemptionNodeID, job.PreemptionVictims = "", nil
		job.StdoutTail, job.StderrTail, job.LogsTruncated, job.LogsObservedAt = "", "", false, nil
		job.UsageCheckpoint = domain.JobUsage{}
		if err := putNode(tx, node); err != nil {
			return err
		}
		if err := putJob(tx, job); err != nil {
			return err
		}
		if err := tx.Bucket(jobAssignmentsBucket).Put([]byte(assignmentID), []byte(jobID)); err != nil {
			return err
		}
		assigned = job
		return nil
	})
	return assigned, err
}

// Derive the same per-attempt launch material for a replayed prepare. Never
// put the root key on the wire, or a launch key in a serialized job.
func allocationCredential(tx *bbolt.Tx, job *domain.Job) error {
	a := job.Allocation
	if a == nil || a.State != domain.AllocationStatePreparing || a.Launcher == "native" {
		return nil
	}
	b := tx.Bucket(clusterSettingsBucket)
	k := []byte("mpi-bootstrap-v1")
	secret := b.Get(k)
	if secret == nil {
		if !tx.Writable() {
			return nil
		} // legacy allocation
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return err
		}
		if err := b.Put(k, secret); err != nil {
			return err
		}
	}
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "%s/%s/%d", job.ID, a.ID, a.Attempt)
	a.LaunchKey = mac.Sum(nil)
	return nil
}

// AssignJobAllocation performs the R3 gang reservation in one Bolt
// transaction. No node allocation is visible unless every member still fits.
func (store *Store) AssignJobAllocation(ctx context.Context, jobID string, allocation domain.Allocation, now time.Time) (domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, err
	}
	var assigned domain.Job
	err := store.database.Update(func(tx *bbolt.Tx) error {
		if err := admitWork(tx); err != nil {
			return err
		}
		job, err := jobFromBucket(tx, jobID)
		if err != nil {
			return err
		}
		parallel := job.Task.Parallel.Effective()
		if job.IsInteractive() || job.Status != domain.JobStatusQueued || job.AssignmentID != "" || job.Allocation != nil ||
			int64(job.Attempt) >= int64(job.MaxAttempts)+int64(job.PreemptionCount) ||
			allocation.ID == "" || len(allocation.Members) != int(parallel.Nodes) || !parallel.RequiresAllocation() || allocation.WorldSize != parallel.WorldSize() || allocation.Launcher != parallel.Launcher {
			return scheduler.ErrConflict
		}
		seenNodes, seenAssignments := make(map[string]bool), make(map[string]bool)
		if err := enforceQueueAdmission(tx, job, now); err != nil {
			return err
		}
		nodes := make([]domain.Node, 0, len(allocation.Members))
		for _, member := range allocation.Members {
			if member.NodeID == "" || member.AssignmentID == "" || seenNodes[member.NodeID] || seenAssignments[member.AssignmentID] {
				return scheduler.ErrConflict
			}
			seenNodes[member.NodeID], seenAssignments[member.AssignmentID] = true, true
			node, err := nodeFromBucket(tx, member.NodeID)
			if err != nil {
				return err
			}
			if err := enforceInteractiveIsolation(tx, job, node.ID); err != nil {
				return err
			}
			if !scheduler.NodeFitsJob(node, job) {
				return scheduler.ErrNoCapacity
			}
			if err := enforceNodeReservation(tx, job, node.ID, now); err != nil {
				return err
			}
			nodes = append(nodes, node)
		}
		updatedAt := now.UTC()
		for index, node := range nodes {
			node.Allocated = node.Allocated.Add(job.Task.Resources)
			node.UpdatedAt, node.Revision = updatedAt, node.Revision+1
			if err := putNode(tx, node); err != nil {
				return err
			}
			if err := tx.Bucket(jobAssignmentsBucket).Put([]byte(allocation.Members[index].AssignmentID), []byte(jobID)); err != nil {
				return err
			}
		}
		job.Attempt++
		allocation.Attempt, allocation.State = job.Attempt, domain.AllocationStatePreparing
		allocation.CreatedAt, allocation.UpdatedAt = updatedAt, updatedAt
		for index := range allocation.Members {
			allocation.Members[index].State = domain.AssignmentStateAccepted
			allocation.Members[index].UsageCheckpoint = domain.JobUsage{}
		}
		job.Allocation = &allocation
		if err := allocationCredential(tx, &job); err != nil {
			return err
		}
		job.AssignmentID, job.NodeID = allocation.Members[0].AssignmentID, allocation.Members[0].NodeID
		job.Status, job.UpdatedAt = domain.JobStatusAssigned, updatedAt
		job.Reason, job.BlockReason, job.ExitCode, job.StartedAt, job.FinishedAt = "preparing gang allocation", nil, 0, nil, nil
		job.StdoutTail, job.StderrTail, job.LogsTruncated, job.LogsObservedAt = "", "", false, nil
		job.UsageCheckpoint = domain.JobUsage{}
		if err := putJob(tx, job); err != nil {
			return err
		}
		assigned = job
		return nil
	})
	return assigned, err
}

func (store *Store) RollbackJobAllocation(ctx context.Context, jobID, allocationID, reason string, now time.Time) (domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, err
	}
	var updated domain.Job
	err := store.database.Update(func(tx *bbolt.Tx) error {
		job, err := jobFromBucket(tx, jobID)
		if err != nil {
			return err
		}
		if job.Status != domain.JobStatusAssigned || job.Allocation == nil || job.Allocation.ID != allocationID {
			return scheduler.ErrConflict
		}
		if err := releaseAllocationResources(tx, job, now); err != nil {
			return err
		}
		for _, member := range job.Allocation.Members {
			if err := tx.Bucket(jobAssignmentsBucket).Delete([]byte(member.AssignmentID)); err != nil {
				return err
			}
		}
		job.Status, job.AssignmentID, job.NodeID, job.Allocation = domain.JobStatusQueued, "", "", nil
		job.Reason, job.UpdatedAt = reason, now.UTC()
		if job.Attempt > 0 {
			job.Attempt--
		}
		if err := putJob(tx, job); err != nil {
			return err
		}
		updated = job
		return nil
	})
	return updated, err
}

func (store *Store) RollbackAssignment(ctx context.Context, jobID, assignmentID, reason string, now time.Time) (domain.Job, error) {
	return store.finishUndeliveredAssignment(ctx, jobID, assignmentID, reason, now, false)
}

func (store *Store) RejectAssignment(ctx context.Context, jobID, assignmentID, reason string, now time.Time) (domain.Job, error) {
	return store.finishUndeliveredAssignment(ctx, jobID, assignmentID, reason, now, true)
}

func (store *Store) RequestJobCancellation(ctx context.Context, jobID, reason string, grace time.Duration, now time.Time) (domain.Job, bool, error) {
	return store.requestJobCancellation(ctx, jobID, reason, grace, now, "")
}

func (store *Store) RequestInteractiveEnd(ctx context.Context, jobID string, source domain.InteractiveEndSource, now time.Time) (domain.Job, bool, error) {
	var reason string
	switch source {
	case domain.InteractiveEndOwner:
		reason = "interactive allocation ended by owner"
	case domain.InteractiveEndAdmin:
		reason = "interactive allocation canceled by administrator"
	default:
		return domain.Job{}, false, scheduler.ErrInvalidJob
	}
	return store.requestJobCancellation(ctx, jobID, reason, 0, now, source)
}

func (store *Store) requestJobCancellation(ctx context.Context, jobID, reason string, grace time.Duration, now time.Time, source domain.InteractiveEndSource) (domain.Job, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, false, err
	}
	var updated domain.Job
	dispatch := false
	err := store.database.Update(func(tx *bbolt.Tx) error {
		job, err := jobFromBucket(tx, jobID)
		if err != nil {
			return err
		}
		if source != "" {
			if job.Interactive == nil {
				return scheduler.ErrInvalidJob
			}
			if job.Status.Terminal() {
				updated = job
				return nil
			}
		}
		dispatch, err = cancelJob(&job, reason, grace, now)
		if err != nil {
			return err
		}
		if dispatch && source != "" {
			job.Interactive.EndRequestedBy = source
		}
		if err := putJob(tx, job); err != nil {
			return err
		}
		updated = job
		return nil
	})
	return updated, dispatch, err
}

// cancelJob applies the same durable cancellation transition for a single
// cancellation and for account retirement. Dispatch is replayed by the
// scheduler or the interactive controller until the node acknowledges it.
func cancelJob(job *domain.Job, reason string, grace time.Duration, now time.Time) (bool, error) {
	switch job.Status {
	case domain.JobStatusQueued:
		finished := now.UTC()
		job.Status, job.Reason, job.UpdatedAt, job.FinishedAt = domain.JobStatusCanceled, reason, finished, &finished
	case domain.JobStatusSuspended:
		if job.AssignmentID == "" {
			finished := now.UTC()
			job.Status, job.Reason, job.BlockReason, job.SuspendedPolicyGroupIDs, job.UpdatedAt, job.FinishedAt = domain.JobStatusCanceled, reason, nil, nil, finished, &finished
			break
		}
		fallthrough
	case domain.JobStatusAssigned, domain.JobStatusRunning, domain.JobStatusOrphaned:
		job.Status, job.Reason, job.CancelGracePeriod, job.UpdatedAt = domain.JobStatusCanceling, reason, grace, now.UTC()
		if job.Allocation != nil {
			job.Allocation.State, job.Allocation.UpdatedAt = domain.AllocationStateCanceling, now.UTC()
		}
		return true, nil
	case domain.JobStatusCanceling:
		return false, nil
	default:
		return false, scheduler.ErrConflict
	}
	return false, nil
}

func (store *Store) RequestJobPreemption(
	ctx context.Context,
	preemptorID, nodeID string,
	victimIDs []string,
	reason string,
	now time.Time,
) ([]domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(victimIDs) == 0 {
		return nil, scheduler.ErrConflict
	}
	requested := make([]domain.Job, 0, len(victimIDs))
	err := store.database.Update(func(tx *bbolt.Tx) error {
		if err := admitWork(tx); err != nil {
			return err
		}
		preemptor, err := jobFromBucket(tx, preemptorID)
		if err != nil {
			return err
		}
		if preemptor.Status != domain.JobStatusQueued || len(preemptor.PreemptionVictims) > 0 {
			return scheduler.ErrConflict
		}
		policy, err := queuePolicy(tx, preemptor.Queue)
		if err != nil {
			return err
		}
		if !policy.AllowPreemption {
			return scheduler.ErrConflict
		}
		if err := authorizePreemptor(tx, preemptor, policy, now); err != nil {
			return err
		}
		if err := enforceNodeReservation(tx, preemptor, nodeID, now); err != nil {
			if errors.Is(err, scheduler.ErrNoCapacity) {
				return scheduler.ErrConflict
			}
			return err
		}
		grace := time.Duration(policy.PreemptionGraceSeconds) * time.Second
		if grace == 0 {
			grace = 10 * time.Second
		}
		seen := make(map[string]struct{}, len(victimIDs))
		for _, victimID := range victimIDs {
			if _, duplicate := seen[victimID]; duplicate {
				return scheduler.ErrConflict
			}
			seen[victimID] = struct{}{}
			victim, err := jobFromBucket(tx, victimID)
			if err != nil {
				return err
			}
			victimPolicy, err := queuePolicy(tx, victim.Queue)
			if err != nil {
				return err
			}
			limit := victimPolicy.MaxPreemptionsPerJob
			if limit == 0 {
				limit = 3
			}
			if !victimPolicy.Preemptible || int64(victim.PreemptionCount) >= int64(limit) {
				return scheduler.ErrConflict
			}
			if victim.IsInteractive() || victim.NodeID != nodeID || victim.Priority >= preemptor.Priority ||
				(victim.Status != domain.JobStatusAssigned && victim.Status != domain.JobStatusRunning) ||
				victim.PreemptedByJobID != "" {
				return scheduler.ErrConflict
			}
			victim.Status, victim.Reason = domain.JobStatusCanceling, reason
			victim.CancelGracePeriod, victim.PreemptedByJobID = grace, preemptorID
			victim.PreemptionCount++
			victim.UpdatedAt = now.UTC()
			if err := putJob(tx, victim); err != nil {
				return err
			}
			if err := putAudit(tx, domain.AuditEvent{
				ID:        "preemption_" + preemptorID + "_" + victim.ID,
				ActorType: "scheduler", ActorID: "xirang-controller",
				Action: "job.preemption.requested", TargetKind: "job", TargetID: victim.ID,
				Outcome: "accepted", OccurredAt: now.UTC(),
				Details: map[string]string{
					"preemptorJobId":    preemptorID,
					"nodeId":            nodeID,
					"victimPriority":    fmt.Sprint(victim.Priority),
					"preemptorPriority": fmt.Sprint(preemptor.Priority),
				},
			}); err != nil {
				return err
			}
			requested = append(requested, victim)
		}
		preemptor.PreemptionNodeID = nodeID
		preemptor.PreemptionVictims = append([]string(nil), victimIDs...)
		preemptor.Reason = "waiting for lower-priority assignments to terminate on node " + nodeID
		preemptor.UpdatedAt = now.UTC()
		return putJob(tx, preemptor)
	})
	return requested, err
}

func (store *Store) RejectJobCancellation(ctx context.Context, assignmentID, reason string, now time.Time) (domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, err
	}
	var updated domain.Job
	err := store.database.Update(func(tx *bbolt.Tx) error {
		jobID := tx.Bucket(jobAssignmentsBucket).Get([]byte(assignmentID))
		if jobID == nil {
			return scheduler.ErrNotFound
		}
		job, err := jobFromBucket(tx, string(jobID))
		if err != nil {
			return err
		}
		if job.Status != domain.JobStatusCanceling || job.AssignmentID != assignmentID {
			if job.Allocation == nil {
				return scheduler.ErrConflict
			}
		}
		if job.Allocation != nil {
			member, ok := job.Allocation.MemberByAssignment(assignmentID)
			if !ok || job.Status != domain.JobStatusCanceling {
				return scheduler.ErrConflict
			}
			job.Status = domain.JobStatusOrphaned
			job.Reason = fmt.Sprintf("gang cancellation rejected by node %s; reservations retained: %s", member.NodeID, reason)
			job.UpdatedAt, job.Allocation.UpdatedAt = now.UTC(), now.UTC()
			if err := putJob(tx, job); err != nil {
				return err
			}
			updated = job
			return nil
		}
		if job.PreemptedByJobID != "" {
			preemptorID := job.PreemptedByJobID
			job.Status = domain.JobStatusAssigned
			if job.StartedAt != nil {
				job.Status = domain.JobStatusRunning
			}
			job.Reason, job.CancelGracePeriod, job.PreemptedByJobID = reason, 0, ""
			job.UpdatedAt = now.UTC()
			if err := removePreemptionVictim(tx, preemptorID, job.ID, now, false); err != nil {
				return err
			}
			if err := putAudit(tx, domain.AuditEvent{
				ID:        "preemption_rejected_" + preemptorID + "_" + job.ID,
				ActorType: "agent", ActorID: job.NodeID, Action: "job.preemption.rejected",
				TargetKind: "job", TargetID: job.ID, Outcome: "rejected", OccurredAt: now.UTC(),
				Details: map[string]string{"preemptorJobId": preemptorID, "reason": reason},
			}); err != nil {
				return err
			}
			if err := putJob(tx, job); err != nil {
				return err
			}
			updated = job
			return nil
		}
		if err := releaseJobResources(tx, job, now); err != nil {
			return err
		}
		finished := now.UTC()
		job.Status, job.Reason, job.UpdatedAt, job.FinishedAt = domain.JobStatusFailed, reason, finished, &finished
		if err := putJob(tx, job); err != nil {
			return err
		}
		updated = job
		return nil
	})
	return updated, err
}

func (store *Store) finishUndeliveredAssignment(ctx context.Context, jobID, assignmentID, reason string, now time.Time, rejected bool) (domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, err
	}
	var updated domain.Job
	err := store.database.Update(func(tx *bbolt.Tx) error {
		job, err := jobFromBucket(tx, jobID)
		if err != nil {
			return err
		}
		if job.Allocation != nil {
			member, ok := job.Allocation.MemberByAssignment(assignmentID)
			if !rejected || !ok {
				return scheduler.ErrConflict
			}
			failed, changed, err := applyGangAssignmentReport(tx, job, domain.AssignmentReport{
				NodeID: member.NodeID, AssignmentID: assignmentID, Attempt: job.Attempt,
				State: domain.AssignmentStateFailed, Reason: reason, OccurredAt: now.UTC(), ReceivedAt: now.UTC(),
			})
			if err != nil {
				return err
			}
			if !changed {
				return scheduler.ErrConflict
			}
			updated = failed
			return nil
		}
		canceling := job.Status == domain.JobStatusCanceling
		if (job.Status != domain.JobStatusAssigned && !(rejected && canceling)) || job.AssignmentID != assignmentID {
			return scheduler.ErrConflict
		}
		if err := releaseJobResources(tx, job, now); err != nil {
			return err
		}
		if err := tx.Bucket(jobAssignmentsBucket).Delete([]byte(assignmentID)); err != nil {
			return err
		}
		job.AssignmentID, job.NodeID = "", ""
		job.Reason, job.UpdatedAt = reason, now.UTC()
		if rejected && canceling && job.PreemptedByJobID != "" {
			preemptorID := job.PreemptedByJobID
			job.Status, job.PreemptedByJobID, job.CancelGracePeriod = domain.JobStatusQueued, "", 0
			job.Reason = "preempted before execution; safely requeued"
			if err := removePreemptionVictim(tx, preemptorID, job.ID, now, true); err != nil {
				return err
			}
		} else if rejected && canceling {
			finished := now.UTC()
			job.Status, job.FinishedAt = domain.JobStatusCanceled, &finished
		} else if rejected {
			finished := now.UTC()
			job.Status, job.FinishedAt = domain.JobStatusFailed, &finished
		} else {
			job.Status = domain.JobStatusQueued
			if job.Attempt > 0 {
				job.Attempt--
			}
		}
		if err := putJob(tx, job); err != nil {
			return err
		}
		updated = job
		return nil
	})
	return updated, err
}

func (store *Store) ApplyAssignmentReport(ctx context.Context, report domain.AssignmentReport) (domain.Job, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, false, err
	}
	var updated domain.Job
	changed := false
	err := store.database.Update(func(tx *bbolt.Tx) error {
		jobID := tx.Bucket(jobAssignmentsBucket).Get([]byte(report.AssignmentID))
		if jobID == nil {
			return nil
		}
		job, err := jobFromBucket(tx, string(jobID))
		if err != nil {
			return err
		}
		if job.IsInteractive() {
			return scheduler.ErrConflict
		}
		if job.Allocation != nil {
			member, ok := job.Allocation.MemberByAssignment(report.AssignmentID)
			if !ok || member.NodeID != report.NodeID || job.Attempt != report.Attempt || job.Status.Terminal() {
				return nil
			}
		} else if job.AssignmentID != report.AssignmentID || job.NodeID != report.NodeID || job.Attempt != report.Attempt || job.Status.Terminal() {
			return nil
		}
		reportChanged, err := upsertAssignmentReport(tx, report)
		if err != nil {
			return err
		}
		if job.Allocation != nil {
			gangJob, gangChanged, gangErr := applyGangAssignmentReport(tx, job, report)
			updated, changed = gangJob, gangChanged
			if gangErr != nil {
				return gangErr
			}
			return applyLogBudget(tx)
		}
		if !reportChanged && job.Status != domain.JobStatusOrphaned {
			return nil
		}
		canceling := job.Status == domain.JobStatusCanceling
		job.UpdatedAt, job.ExitCode = report.ReceivedAt.UTC(), report.ExitCode
		if len(report.StdoutTail) > 0 || len(report.StderrTail) > 0 || report.LogsTruncated || report.State.Terminal() {
			logsObservedAt := report.OccurredAt.UTC()
			if job.LogsObservedAt == nil || logsObservedAt.After(*job.LogsObservedAt) {
				job.StdoutTail, job.StderrTail, job.LogsTruncated = report.StdoutTail, report.StderrTail, report.LogsTruncated
				job.LogsObservedAt = &logsObservedAt
			}
		}
		if report.Reason != "" || !canceling {
			job.Reason = report.Reason
		}
		if job.PreemptedByJobID != "" &&
			(report.State == domain.AssignmentStateCanceled || report.State == domain.AssignmentStateFailed) {
			preemptorID := job.PreemptedByJobID
			if err := releaseJobResources(tx, job, report.ReceivedAt); err != nil {
				return err
			}
			if err := tx.Bucket(jobAssignmentsBucket).Delete([]byte(job.AssignmentID)); err != nil {
				return err
			}
			job.Status, job.AssignmentID, job.NodeID = domain.JobStatusQueued, "", ""
			job.CancelGracePeriod, job.PreemptedByJobID = 0, ""
			job.FinishedAt = nil
			job.Reason = "preempted; safely requeued after Agent termination confirmation"
			if err := removePreemptionVictim(tx, preemptorID, job.ID, report.ReceivedAt, true); err != nil {
				return err
			}
			if err := putAudit(tx, domain.AuditEvent{
				ID:        "preemption_confirmed_" + preemptorID + "_" + job.ID,
				ActorType: "agent", ActorID: report.NodeID, Action: "job.preemption.confirmed",
				TargetKind: "job", TargetID: job.ID, Outcome: "succeeded", OccurredAt: report.ReceivedAt.UTC(),
				Details: map[string]string{"preemptorJobId": preemptorID, "assignmentId": report.AssignmentID},
			}); err != nil {
				return err
			}
			if err := putJob(tx, job); err != nil {
				return err
			}
			updated, changed = job, true
			return nil
		}
		switch report.State {
		case domain.AssignmentStateAccepted, domain.AssignmentStatePulling:
			if !canceling {
				job.Status = domain.JobStatusAssigned
			}
		case domain.AssignmentStateRunning:
			if !canceling {
				job.Status = domain.JobStatusRunning
			}
			if job.StartedAt == nil {
				started := report.OccurredAt.UTC()
				job.StartedAt = &started
			}
		case domain.AssignmentStateSuspended:
			if !canceling {
				job.Status = domain.JobStatusSuspended
			}
			if job.StartedAt == nil {
				started := report.OccurredAt.UTC()
				job.StartedAt = &started
			}
		case domain.AssignmentStateSucceeded:
			job.Status = domain.JobStatusSucceeded
		case domain.AssignmentStateCanceled:
			job.Status = domain.JobStatusCanceled
		case domain.AssignmentStateFailed:
			if !canceling && int64(job.Attempt) < int64(job.MaxAttempts)+int64(job.PreemptionCount) {
				if err := releaseJobResources(tx, job, report.ReceivedAt); err != nil {
					return err
				}
				job.Status, job.AssignmentID, job.NodeID = domain.JobStatusQueued, "", ""
				if err := putJob(tx, job); err != nil {
					return err
				}
				updated, changed = job, true
				return nil
			}
			job.Status = domain.JobStatusFailed
		}
		if job.PreemptedByJobID != "" && job.Status.Terminal() {
			preemptorID := job.PreemptedByJobID
			job.PreemptedByJobID, job.CancelGracePeriod = "", 0
			if err := removePreemptionVictim(tx, preemptorID, job.ID, report.ReceivedAt, true); err != nil {
				return err
			}
		}
		if job.Status.Terminal() {
			if err := releaseJobResources(tx, job, report.ReceivedAt); err != nil {
				return err
			}
			finished := report.OccurredAt.UTC()
			job.FinishedAt = &finished
		}
		if err := putJob(tx, job); err != nil {
			return err
		}
		updated, changed = job, true
		return nil
	})
	return updated, changed, err
}

// Allocation members have independent clocks and streams. Prefer the
// launcher (rank zero) for each stream, then the first worker with output.
// Keep the bounded original tails on the members, never concatenate them.
// Only a snapshot accepted for its own member can change this projection.
func refreshAllocationLogs(job *domain.Job) {
	job.StdoutTail, job.StderrTail, job.LogsTruncated = "", "", false
	for i := range job.Allocation.Members {
		m := &job.Allocation.Members[i]
		if m.LogsObservedAt == nil {
			continue
		}
		if job.LogsObservedAt == nil || m.LogsObservedAt.After(*job.LogsObservedAt) {
			job.LogsObservedAt = m.LogsObservedAt
		}
		if m.StdoutTail != "" && (job.StdoutTail == "" || m.NodeRank == 0) {
			job.StdoutTail = m.StdoutTail
		}
		if m.StderrTail != "" && (job.StderrTail == "" || m.NodeRank == 0) {
			job.StderrTail = m.StderrTail
		}
		job.LogsTruncated = job.LogsTruncated || m.LogsTruncated
	}
}

func applyGangAssignmentReport(tx *bbolt.Tx, job domain.Job, report domain.AssignmentReport) (domain.Job, bool, error) {
	member, ok := job.Allocation.MemberByAssignment(report.AssignmentID)
	if !ok || member.NodeID != report.NodeID || job.Attempt != report.Attempt || job.Status.Terminal() {
		return domain.Job{}, false, nil
	}
	if member.ObservedAt != nil {
		currentProgress, incomingProgress := domain.AssignmentProgress(member.State), domain.AssignmentProgress(report.State)
		if incomingProgress < currentProgress || (member.State.Terminal() && report.State != member.State) ||
			(incomingProgress == currentProgress && !report.OccurredAt.After(*member.ObservedAt)) {
			return domain.Job{}, false, nil
		}
	}
	observedAt := report.OccurredAt.UTC()
	member.State, member.ExitCode, member.Reason, member.ObservedAt = report.State, report.ExitCode, report.Reason, &observedAt
	if len(report.StdoutTail) > 0 || len(report.StderrTail) > 0 || report.LogsTruncated || report.State.Terminal() {
		if member.LogsObservedAt == nil || observedAt.After(*member.LogsObservedAt) {
			member.StdoutTail, member.StderrTail, member.LogsTruncated = report.StdoutTail, report.StderrTail, report.LogsTruncated
			member.LogsObservedAt = &observedAt
			refreshAllocationLogs(&job)
		}
	}
	job.UpdatedAt, job.Allocation.UpdatedAt = report.ReceivedAt.UTC(), report.ReceivedAt.UTC()
	if report.State == domain.AssignmentStateFailed && job.Allocation.State != domain.AllocationStateCanceling {
		job.Allocation.State = domain.AllocationStateCanceling
		job.Status = domain.JobStatusCanceling
		job.ExitCode = report.ExitCode
		job.Reason = fmt.Sprintf("gang member %s failed: %s", member.NodeID, report.Reason)
	}
	if report.State == domain.AssignmentStateReady && allocationMembersAll(job.Allocation, func(state domain.AssignmentState) bool {
		return state == domain.AssignmentStateReady
	}) {
		job.Allocation.State = domain.AllocationStateReady
		job.Reason = "all gang members prepared; releasing start barrier"
	}
	if report.State == domain.AssignmentStateRunning {
		job.Allocation.State = domain.AllocationStateRunning
		if job.Status != domain.JobStatusCanceling {
			job.Status, job.Reason = domain.JobStatusRunning, ""
		}
		if job.StartedAt == nil {
			started := observedAt
			job.StartedAt = &started
		}
	}
	if !allocationMembersAll(job.Allocation, func(state domain.AssignmentState) bool { return state.Terminal() }) {
		if err := putJob(tx, job); err != nil {
			return domain.Job{}, false, err
		}
		return job, true, nil
	}
	failed := false
	allSucceeded := true
	for _, candidate := range job.Allocation.Members {
		failed = failed || candidate.State == domain.AssignmentStateFailed
		allSucceeded = allSucceeded && candidate.State == domain.AssignmentStateSucceeded
	}
	if err := releaseAllocationResources(tx, job, report.ReceivedAt); err != nil {
		return domain.Job{}, false, err
	}
	for _, candidate := range job.Allocation.Members {
		if err := tx.Bucket(jobAssignmentsBucket).Delete([]byte(candidate.AssignmentID)); err != nil {
			return domain.Job{}, false, err
		}
	}
	finished := observedAt
	job.FinishedAt = &finished
	switch {
	case allSucceeded:
		job.Status, job.Allocation.State, job.Reason = domain.JobStatusSucceeded, domain.AllocationStateSucceeded, ""
	case failed && int64(job.Attempt) < int64(job.MaxAttempts)+int64(job.PreemptionCount):
		job.Status, job.AssignmentID, job.NodeID, job.Allocation = domain.JobStatusQueued, "", "", nil
		job.FinishedAt = nil
		job.Reason = "gang allocation failed; safely requeued after all members terminated"
	case failed:
		job.Status, job.Allocation.State = domain.JobStatusFailed, domain.AllocationStateFailed
		if job.Reason == "" {
			job.Reason = "one or more gang members failed"
		}
	default:
		job.Status, job.Allocation.State = domain.JobStatusCanceled, domain.AllocationStateCanceled
		if job.Reason == "" {
			job.Reason = "gang allocation canceled"
		}
	}
	if err := putJob(tx, job); err != nil {
		return domain.Job{}, false, err
	}
	return job, true, nil
}

func allocationMembersAll(allocation *domain.Allocation, predicate func(domain.AssignmentState) bool) bool {
	if allocation == nil || len(allocation.Members) == 0 {
		return false
	}
	for _, member := range allocation.Members {
		if !predicate(member.State) {
			return false
		}
	}
	return true
}

func (store *Store) ApplyAssignmentLog(ctx context.Context, report domain.AssignmentLogSnapshot) (domain.Job, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, false, err
	}
	var updated domain.Job
	changed := false
	err := store.database.Update(func(tx *bbolt.Tx) error {
		jobID := tx.Bucket(jobAssignmentsBucket).Get([]byte(report.AssignmentID))
		if jobID == nil {
			return nil
		}
		job, err := jobFromBucket(tx, string(jobID))
		if err != nil {
			return err
		}
		if job.Allocation != nil {
			member, ok := job.Allocation.MemberByAssignment(report.AssignmentID)
			if !ok || member.NodeID != report.NodeID || job.Attempt != report.Attempt ||
				(member.LogsObservedAt != nil && !report.ObservedAt.After(*member.LogsObservedAt)) {
				return nil
			}
			observedAt := report.ObservedAt.UTC()
			member.StdoutTail, member.StderrTail, member.LogsTruncated = report.StdoutTail, report.StderrTail, report.LogsTruncated
			member.LogsObservedAt = &observedAt
			refreshAllocationLogs(&job)
			job.UpdatedAt, job.Allocation.UpdatedAt = report.ReceivedAt.UTC(), report.ReceivedAt.UTC()
			if err := putJob(tx, job); err != nil {
				return err
			}
			updated, changed = job, true
			return nil
		}
		if job.AssignmentID != report.AssignmentID || job.NodeID != report.NodeID || job.Attempt != report.Attempt ||
			(job.LogsObservedAt != nil && !report.ObservedAt.After(*job.LogsObservedAt)) {
			return nil
		}
		observedAt := report.ObservedAt.UTC()
		job.StdoutTail, job.StderrTail, job.LogsTruncated = report.StdoutTail, report.StderrTail, report.LogsTruncated
		job.LogsObservedAt, job.UpdatedAt = &observedAt, report.ReceivedAt.UTC()
		if err := putJob(tx, job); err != nil {
			return err
		}
		updated, changed = job, true
		return nil
	})
	return updated, changed, err
}

var errNoOrphanedJobs = errors.New("no orphaned jobs to reconcile")

func (store *Store) ReconcileOrphanedJobs(ctx context.Context, now time.Time) ([]domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	changed := make([]domain.Job, 0)
	err := store.database.Update(func(tx *bbolt.Tx) error {
		records := tx.Bucket(jobsBucket)
		if err := tx.Bucket(activeJobsBucket).ForEach(func(id, _ []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			job, ok, err := jobByIndexedID(records, id)
			if err != nil || !ok {
				return err
			}
			if job.Status != domain.JobStatusAssigned && job.Status != domain.JobStatusRunning && job.Status != domain.JobStatusSuspended {
				return nil
			}
			if job.IsUnassignedSuspension() {
				return nil
			}
			if job.Allocation != nil {
				for _, member := range job.Allocation.Members {
					node, err := nodeFromBucket(tx, member.NodeID)
					if err != nil {
						return err
					}
					if node.Status == domain.NodeStatusUnreachable || node.Status == domain.NodeStatusOffline {
						job.Status, job.Reason, job.UpdatedAt = domain.JobStatusOrphaned, "gang member unreachable; all reservations retained until Agent reconciliation", now.UTC()
						changed = append(changed, job)
						break
					}
				}
				return nil
			}
			node, err := nodeFromBucket(tx, job.NodeID)
			if err != nil {
				return err
			}
			if node.Status != domain.NodeStatusUnreachable && node.Status != domain.NodeStatusOffline {
				return nil
			}
			job.Status, job.Reason, job.UpdatedAt = domain.JobStatusOrphaned, "node unreachable; reservation retained until Agent reconciliation", now.UTC()
			changed = append(changed, job)
			return nil
		}); err != nil {
			return err
		}
		if len(changed) == 0 {
			// Roll back the read-only sweep so bbolt does not write a new meta page.
			return errNoOrphanedJobs
		}
		// putJob updates the active index, so finish scanning it before writing.
		for _, job := range changed {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := putJob(tx, job); err != nil {
				return err
			}
		}
		return nil
	})
	if err == errNoOrphanedJobs {
		return changed, nil
	}
	if err != nil {
		return nil, err
	}
	return changed, nil
}

func upsertAssignmentReport(tx *bbolt.Tx, report domain.AssignmentReport) (bool, error) {
	key := []byte(fmt.Sprintf("%s\x00%s\x00%010d", report.NodeID, report.AssignmentID, report.Attempt))
	bucket := tx.Bucket(assignmentsBucket)
	if encoded := bucket.Get(key); encoded != nil {
		var current domain.AssignmentReport
		if err := json.Unmarshal(encoded, &current); err != nil {
			return false, err
		}
		currentProgress := domain.AssignmentProgress(current.State)
		incomingProgress := domain.AssignmentProgress(report.State)
		if incomingProgress < currentProgress || (current.State.Terminal() && report.State != current.State) ||
			(incomingProgress == currentProgress && !report.OccurredAt.After(current.OccurredAt)) {
			return false, nil
		}
	}
	if report.StdoutTail != "" || report.StderrTail != "" {
		if err := filterTrimmedAssignmentCopy(tx, &report); err != nil {
			return false, err
		}
	}
	if err := trackReportTails(tx, key, &report); err != nil {
		return false, err
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		return false, err
	}
	return true, bucket.Put(key, encoded)
}

func jobFromBucket(tx *bbolt.Tx, id string) (domain.Job, error) {
	encoded := tx.Bucket(jobsBucket).Get([]byte(id))
	if encoded == nil {
		return domain.Job{}, scheduler.ErrNotFound
	}
	var job domain.Job
	if err := json.Unmarshal(encoded, &job); err != nil {
		return domain.Job{}, err
	}
	return job, nil
}

func nodeFromBucket(tx *bbolt.Tx, id string) (domain.Node, error) {
	encoded := tx.Bucket(nodesBucket).Get([]byte(id))
	if encoded == nil {
		return domain.Node{}, scheduler.ErrNotFound
	}
	var record nodeRecord
	if err := json.Unmarshal(encoded, &record); err != nil {
		return domain.Node{}, err
	}
	return record.Node, nil
}

func putJob(tx *bbolt.Tx, job domain.Job) error {
	if err := trackJobTails(tx, &job); err != nil {
		return err
	}
	encoded, err := json.Marshal(job)
	if err != nil {
		return err
	}
	records := tx.Bucket(jobsBucket)
	if job.Status == domain.JobStatusOrphaned || (job.Status == domain.JobStatusFailed && job.StartedAt == nil) {
		if err := enqueueMail(tx, domain.MailScheduling, fmt.Sprintf("%s/%d/%s", job.ID, job.Attempt, job.Status), "", "", "异常调度 / Scheduling anomaly", job.Reason, time.Now().UTC(), domain.MailEventData{Fields: map[string]string{"job": job.ID, "status": string(job.Status)}}); err != nil {
			return err
		}
	}
	// The finished index is keyed by completion time, so whatever entry the
	// stored revision of this job produced has to be located before it is
	// overwritten. A retried job loses its FinishedAt entirely, which is why
	// the previous value cannot be derived from the new one.
	previous, err := storedJobIndexFields(records.Get([]byte(job.ID)))
	if err != nil {
		return err
	}
	if err := updateListingIndexes(tx, previous, job); err != nil {
		return err
	}
	if err := indexFinishedAssignments(tx, job); err != nil {
		return err
	}
	if err := updateJobGroupIndex(tx, job.ID, previous.GroupID, job.GroupID); err != nil {
		return err
	}
	if err := records.Put([]byte(job.ID), encoded); err != nil {
		return err
	}
	if err := indexJob(tx, job, previous.FinishedAt); err != nil {
		return err
	}
	return applyLogBudget(tx)
}

type jobIndexFields struct {
	listingFields
	FinishedAt *time.Time `json:"finishedAt"`
	GroupID    string     `json:"groupId"`
}

func storedJobIndexFields(encoded []byte) (jobIndexFields, error) {
	var fields jobIndexFields
	if encoded == nil {
		return fields, nil
	}
	err := json.Unmarshal(encoded, &fields)
	return fields, err
}

// finishedIndexKey orders completions by time. The timestamp is fixed width so
// the keys sort chronologically as bytes, which is what lets a range scan start
// at an arbitrary instant.
func finishedIndexKey(at time.Time, jobID string) []byte {
	nanoseconds := at.UTC().UnixNano()
	if nanoseconds < 0 {
		nanoseconds = 0
	}
	return fmt.Appendf(nil, "%020d\x00%s", nanoseconds, jobID)
}

// indexJob keeps the owner, active and finished indexes in step with one job
// record. An owner is fixed at submission and never reassigned, so that index
// needs no previous state; the finished index is keyed by completion time and
// does, which the caller supplies.
func indexJob(tx *bbolt.Tx, job domain.Job, previousFinish *time.Time) error {
	if job.OwnerID != "" {
		owned, err := tx.Bucket(jobsByOwnerBucket).CreateBucketIfNotExists([]byte(job.OwnerID))
		if err != nil {
			return err
		}
		if err := owned.Put([]byte(job.ID), nil); err != nil {
			return err
		}
	}
	active := tx.Bucket(activeJobsBucket)
	if job.Status.Terminal() {
		if err := active.Delete([]byte(job.ID)); err != nil {
			return err
		}
	} else if err := active.Put([]byte(job.ID), nil); err != nil {
		return err
	}
	finished := tx.Bucket(jobsFinishedBucket)
	if previousFinish != nil {
		if err := finished.Delete(finishedIndexKey(*previousFinish, job.ID)); err != nil {
			return err
		}
	}
	if job.Status.Terminal() && job.FinishedAt != nil {
		return finished.Put(finishedIndexKey(*job.FinishedAt, job.ID), nil)
	}
	return nil
}

// jobIndexVersion identifies the shape of the secondary indexes. Raising it
// rebuilds them on the next open, which is how a database written before an
// index existed acquires it.
const jobIndexVersion = "3"

// backfillJobIndexes rebuilds every job index from the job records. The indexes
// are dropped first so a rebuild cannot leave entries behind from an earlier
// layout. Writing to other buckets while iterating jobsBucket is safe; only the
// iterated bucket must be left alone.
func backfillJobIndexes(tx *bbolt.Tx) error {
	metadata := tx.Bucket(schemaMetadataBucket)
	if string(metadata.Get([]byte("job_index_version"))) == jobIndexVersion {
		return nil
	}
	for _, name := range [][]byte{jobsByOwnerBucket, activeJobsBucket, jobsFinishedBucket, jobListingBucket} {
		if err := tx.DeleteBucket(name); err != nil && !errors.Is(err, bbolt.ErrBucketNotFound) {
			return err
		}
		if _, err := tx.CreateBucket(name); err != nil {
			return err
		}
	}
	if err := tx.Bucket(jobsBucket).ForEach(func(_, encoded []byte) error {
		var job domain.Job
		if err := json.Unmarshal(encoded, &job); err != nil {
			return err
		}
		if err := updateListingIndexes(tx, jobIndexFields{}, job); err != nil {
			return err
		}
		return indexJob(tx, job, nil)
	}); err != nil {
		return err
	}
	return metadata.Put([]byte("job_index_version"), []byte(jobIndexVersion))
}

func putNode(tx *bbolt.Tx, node domain.Node) error {
	encoded, err := json.Marshal(nodeRecord{Node: node})
	if err != nil {
		return err
	}
	return tx.Bucket(nodesBucket).Put([]byte(node.ID), encoded)
}

func releaseJobResources(tx *bbolt.Tx, job domain.Job, now time.Time) error {
	if job.IsInteractive() && (job.Interactive == nil || !job.Interactive.Final) {
		return scheduler.ErrConflict
	}
	if job.Allocation != nil {
		return releaseAllocationResources(tx, job, now)
	}
	node, err := nodeFromBucket(tx, job.NodeID)
	if err != nil {
		return err
	}
	remaining, err := node.Allocated.Subtract(job.Task.Resources)
	if err != nil {
		return err
	}
	node.Allocated, node.UpdatedAt = remaining, now.UTC()
	node.Revision++
	return putNode(tx, node)
}

func releaseAllocationResources(tx *bbolt.Tx, job domain.Job, now time.Time) error {
	if job.Allocation == nil {
		return scheduler.ErrConflict
	}
	seen := make(map[string]bool, len(job.Allocation.Members))
	for _, member := range job.Allocation.Members {
		if seen[member.NodeID] {
			return scheduler.ErrConflict
		}
		seen[member.NodeID] = true
		node, err := nodeFromBucket(tx, member.NodeID)
		if err != nil {
			return err
		}
		remaining, err := node.Allocated.Subtract(job.Task.Resources)
		if err != nil {
			return err
		}
		node.Allocated, node.UpdatedAt = remaining, now.UTC()
		node.Revision++
		if err := putNode(tx, node); err != nil {
			return err
		}
	}
	return nil
}

func removePreemptionVictim(tx *bbolt.Tx, preemptorID, victimID string, now time.Time, targetReady bool) error {
	preemptor, err := jobFromBucket(tx, preemptorID)
	if err != nil {
		if errors.Is(err, scheduler.ErrNotFound) {
			return nil
		}
		return err
	}
	remaining := make([]string, 0, len(preemptor.PreemptionVictims))
	for _, id := range preemptor.PreemptionVictims {
		if id != victimID {
			remaining = append(remaining, id)
		}
	}
	preemptor.PreemptionVictims = remaining
	if len(remaining) == 0 {
		if !targetReady || preemptor.Status != domain.JobStatusQueued {
			preemptor.PreemptionNodeID = ""
		}
		if preemptor.Status == domain.JobStatusQueued {
			preemptor.Reason = ""
		}
	}
	preemptor.UpdatedAt = now.UTC()
	return putJob(tx, preemptor)
}

func putAudit(tx *bbolt.Tx, event domain.AuditEvent) error {
	encoded, err := json.Marshal(event)
	if err != nil {
		return err
	}
	key := event.OccurredAt.UTC().Format("20060102T150405.000000000Z") + "_" + event.ID
	return storeAuditRow(tx, []byte(key), encoded)
}
