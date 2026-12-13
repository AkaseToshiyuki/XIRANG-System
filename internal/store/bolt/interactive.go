package bolt

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/scheduler"
	"go.etcd.io/bbolt"
)

func interactiveIdentityKey(ownerID, nodeID string) []byte { return []byte(ownerID + "\x00" + nodeID) }

// PutInteractiveIdentity uses a revision compare-and-swap and refuses rebinding
// an active workload. The node still verifies this against its own account map.
func (store *Store) PutInteractiveIdentity(ctx context.Context, binding domain.InteractiveIdentity, previous uint64, audit domain.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if binding.Validate() != nil || previous == math.MaxUint64 || binding.Revision != previous+1 {
		return identity.ErrInvalid
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		if _, err := nodeFromBucket(tx, binding.NodeID); err != nil {
			return err
		}
		rawUser := tx.Bucket(usersBucket).Get([]byte(binding.OwnerID))
		if rawUser == nil {
			return identity.ErrNotFound
		}
		if binding.Automatic {
			var record storedUser
			if err := json.Unmarshal(rawUser, &record); err != nil {
				return err
			}
			expected := record.User.ComputeIdentity(binding.NodeID)
			expected.Revision = binding.Revision
			if record.User.Status != domain.UserStatusActive || binding != expected {
				return identity.ErrConflict
			}
		}
		bucket := tx.Bucket(interactiveIdentitiesBucket)
		key := interactiveIdentityKey(binding.OwnerID, binding.NodeID)
		var current domain.InteractiveIdentity
		if encoded := bucket.Get(key); encoded != nil {
			if err := json.Unmarshal(encoded, &current); err != nil {
				return err
			}
		}
		if binding.Automatic && previous != 0 {
			if current.Automatic || !current.Enabled {
				return identity.ErrConflict
			}
			native := false
			err := tx.Bucket(sharedSpacesBucket).ForEach(func(_, raw []byte) error {
				var s domain.SharedSpace
				if err := json.Unmarshal(raw, &s); err != nil {
					return err
				}
				if s.OwnerGeneration == "" {
					return nil
				}
				for _, r := range s.Results {
					if r.NodeID == binding.NodeID && r.OwnerGeneration == s.OwnerGeneration && (r.Status == "mounted" || r.Status == "available") {
						native = true
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			if !native {
				return identity.ErrConflict
			}
		}
		if current.Revision != previous {
			return identity.ErrConflict
		}
		if err := bucket.ForEach(func(_, encoded []byte) error {
			var other domain.InteractiveIdentity
			if err := json.Unmarshal(encoded, &other); err != nil {
				return err
			}
			if other.NodeID == binding.NodeID && other.OwnerID != binding.OwnerID &&
				(other.UID == binding.UID || other.Username == binding.Username) {
				return identity.ErrConflict
			}
			return nil
		}); err != nil {
			return err
		}
		if err := eachActiveJob(tx, func(job domain.Job) error {
			if job.IsInteractive() && job.OwnerID == binding.OwnerID && job.NodeID == binding.NodeID {
				return identity.ErrConflict
			}
			return nil
		}); err != nil {
			return err
		}
		if err := tx.Bucket(interactiveWorkspacesBucket).ForEach(func(_, data []byte) error {
			var workspace domain.InteractiveWorkspace
			if err := json.Unmarshal(data, &workspace); err != nil {
				return err
			}
			if workspace.Identity.OwnerID == binding.OwnerID && workspace.Identity.NodeID == binding.NodeID && workspace.LimitBytes > 0 {
				return identity.ErrConflict
			}
			return nil
		}); err != nil {
			return err
		}
		encoded, err := json.Marshal(binding)
		if err != nil {
			return err
		}
		if err := bucket.Put(key, encoded); err != nil {
			return err
		}
		return putAudit(tx, audit)
	})
}

func (store *Store) ListInteractiveIdentities(ctx context.Context, ownerID string) ([]domain.InteractiveIdentity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := []domain.InteractiveIdentity{}
	err := store.database.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(interactiveIdentitiesBucket).ForEach(func(_, encoded []byte) error {
			var value domain.InteractiveIdentity
			if err := json.Unmarshal(encoded, &value); err != nil {
				return err
			}
			if ownerID == "" || value.OwnerID == ownerID {
				result = append(result, value)
			}
			return nil
		})
	})
	return result, err
}

// ReserveInteractive creates the job and node reservation in the same write
// transaction used by batch admission. No start command may precede its commit.
func (store *Store) ReserveInteractive(ctx context.Context, job domain.Job, now time.Time) (domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, err
	}
	if !domain.ValidInteractiveID(job.ID) || !domain.ValidInteractiveID(job.AssignmentID) ||
		job.Kind != domain.JobKindInteractive || job.Interactive == nil || job.Allocation != nil ||
		job.Task.Resources.Validate() != nil || job.Task.Resources.MilliCPU <= 0 || job.Task.Resources.MemoryBytes <= 0 ||
		job.Task.Timeout <= 0 || job.Task.Timeout > time.Duration(domain.MaxSupportedJobTimeoutSeconds)*time.Second || job.Task.Parallel.Effective().Nodes != 1 ||
		job.Task.Placement.CPUSet != "" || job.Task.Placement.NUMANodes != "" {
		return domain.Job{}, scheduler.ErrInvalidJob
	}
	err := store.database.Update(func(tx *bbolt.Tx) error {
		if err := admitWork(tx); err != nil {
			return err
		}
		if tx.Bucket(jobsBucket).Get([]byte(job.ID)) != nil || tx.Bucket(jobAssignmentsBucket).Get([]byte(job.AssignmentID)) != nil {
			return scheduler.ErrConflict
		}
		var binding domain.InteractiveIdentity
		encoded := tx.Bucket(interactiveIdentitiesBucket).Get(interactiveIdentityKey(job.OwnerID, job.NodeID))
		if encoded == nil {
			return identity.ErrNotFound
		}
		if err := json.Unmarshal(encoded, &binding); err != nil {
			return err
		}
		if !binding.Enabled || binding != job.Interactive.Identity {
			return identity.ErrForbidden
		}
		var account storedUser
		if encoded := tx.Bucket(usersBucket).Get([]byte(job.OwnerID)); encoded == nil {
			return identity.ErrNotFound
		} else if err := json.Unmarshal(encoded, &account); err != nil {
			return err
		}
		if account.User.Status != domain.UserStatusActive {
			return identity.ErrForbidden
		}
		node, err := nodeFromBucket(tx, job.NodeID)
		if err != nil {
			return err
		}
		lease, err := selectInteractiveResources(tx, job, node, job.Task.Resources, job.Interactive.ExclusiveCores, now)
		if err != nil {
			return err
		}
		job.Task.Resources = lease.Resources
		job.Interactive.Lease = &lease
		job.OwnerName, job.PolicyGroupIDs = account.User.Username, slices.Clone(account.User.GroupIDs)
		job.GroupID = ""
		if len(job.PolicyGroupIDs) > 0 {
			job.GroupID = job.PolicyGroupIDs[0]
		}
		if err := reserveWorkspace(tx, &job, &node, now); err != nil {
			return err
		}
		if err := enforceOwnerAdmission(tx, job); err != nil {
			return err
		}
		if err := enforceQueueAdmission(tx, job, now); err != nil {
			return err
		}
		if err := enforceNodeReservation(tx, job, job.NodeID, now); err != nil {
			return err
		}
		if !slices.Contains(node.Capabilities, domain.InteractiveCapability) || now.Sub(node.LastSeenAt) > 2*time.Minute ||
			!scheduler.NodeFitsJob(node, job) {
			return scheduler.ErrNoCapacity
		}
		job.Status, job.Attempt, job.MaxAttempts = domain.JobStatusAssigned, 1, 1
		job.CreatedAt, job.UpdatedAt = now.UTC(), now.UTC()
		job.Interactive = &domain.InteractiveAllocation{Identity: binding, Revision: 1, ExpiresAt: now.UTC().Add(job.Task.Timeout), Lease: &lease, ExclusiveCores: job.Interactive.ExclusiveCores}
		job.Usage, job.UsageCheckpoint = domain.JobUsage{}, domain.JobUsage{}
		job.StartedAt, job.FinishedAt, job.BlockReason = nil, nil, nil
		node.Allocated = node.Allocated.Add(job.Task.Resources)
		node.Revision++
		node.UpdatedAt = now.UTC()
		if err := putNode(tx, node); err != nil {
			return err
		}
		if err := putJob(tx, job); err != nil {
			return err
		}
		// Older controllers do not understand the durable lifecycle and must
		// refuse this database instead of replaying interactive work as a batch.
		if err := requireInteractiveSchema(tx); err != nil {
			return err
		}
		return tx.Bucket(jobAssignmentsBucket).Put([]byte(job.AssignmentID), []byte(job.ID))
	})
	return job, err
}

func eachActiveJob(tx *bbolt.Tx, visit func(domain.Job) error) error {
	return tx.Bucket(activeJobsBucket).ForEach(func(key, _ []byte) error {
		job, err := jobFromBucket(tx, string(key))
		if err != nil {
			return err
		}
		return visit(job)
	})
}

// enforceOwnerAdmission closes the concurrent batch/interactive submission race.
// Legacy service principals without a user record retain their existing policy.
func enforceOwnerAdmission(tx *bbolt.Tx, job domain.Job) error {
	return enforceOwnerAdmissionBatch(tx, job, nil)
}
func enforceOwnerAdmissionBatch(tx *bbolt.Tx, job domain.Job, rest []domain.Job) error {
	encoded := tx.Bucket(usersBucket).Get([]byte(job.OwnerID))
	if encoded == nil {
		return nil
	}
	var account storedUser
	if err := json.Unmarshal(encoded, &account); err != nil {
		return err
	}
	if account.User.Status != domain.UserStatusActive {
		return identity.ErrForbidden
	}
	if account.User.Role == "admin" && !job.IsInteractive() {
		return nil
	}
	used, err := jobResourcesChecked(job)
	if err != nil {
		return err
	}
	count := int64(1)
	for _, child := range rest {
		resources, err := jobResourcesChecked(child)
		if err != nil {
			return err
		}
		used, err = addResourcesChecked(used, resources)
		if err != nil {
			return err
		}
		count++
	}
	if err := eachActiveJob(tx, func(other domain.Job) error {
		if other.OwnerID != job.OwnerID || other.ID == job.ID {
			return nil
		}
		resources, err := jobResourcesChecked(other)
		if err != nil {
			return err
		}
		used, err = addResourcesChecked(used, resources)
		count++
		return err
	}); err != nil {
		return err
	}
	if err := tx.Bucket(interactiveWorkspacesBucket).ForEach(func(_, data []byte) error {
		var workspace domain.InteractiveWorkspace
		if err := json.Unmarshal(data, &workspace); err != nil {
			return err
		}
		if job.Interactive != nil && job.Task.Resources.EphemeralStorageBytes > 0 && workspace.Identity == job.Interactive.Identity {
			return nil
		}
		if workspace.Identity.OwnerID == job.OwnerID {
			var err error
			used, err = addResourcesChecked(used, domain.ResourceVector{EphemeralStorageBytes: workspace.LimitBytes})
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	var policy identity.EffectiveGroupPolicy
	for _, id := range account.User.GroupIDs {
		var group domain.UserGroup
		encoded := tx.Bucket(userGroupsBucket).Get([]byte(id))
		if encoded == nil {
			return identity.ErrNotFound
		}
		if err := json.Unmarshal(encoded, &group); err != nil {
			return err
		}
		policy.IncludeGroup(group)
	}
	if policy.Disabled {
		return identity.ErrForbidden
	}
	if len(account.User.GroupIDs) == 0 {
		if !job.IsInteractive() {
			return nil
		}
		policy.MaxJobTimeoutSeconds = domain.DefaultMaxJobTimeoutSeconds
	}
	limits := policy.ResourceQuota
	if job.IsInteractive() && policy.StorageQuotaBytes > 0 && (limits.EphemeralStorageBytes == 0 || policy.StorageQuotaBytes < limits.EphemeralStorageBytes) {
		limits.EphemeralStorageBytes = policy.StorageQuotaBytes
	}
	for _, check := range []struct {
		field        string
		limit, total int64
	}{
		{"cpu", limits.MilliCPU, used.MilliCPU}, {"memory", limits.MemoryBytes, used.MemoryBytes},
		{"storage", limits.EphemeralStorageBytes, used.EphemeralStorageBytes},
		{"concurrency", int64(policy.MaxConcurrentJobs), count}, {"duration", policy.MaxJobTimeoutSeconds, int64(job.Task.Timeout / time.Second)},
	} {
		if check.limit > 0 && check.total > check.limit {
			return &scheduler.GroupQuotaError{Field: check.field, Limit: check.limit, Total: check.total}
		}
	}
	if job.Task.Timeout <= 0 {
		return scheduler.ErrQuotaExceeded
	}
	if device, total, exceeded := used.ExceededDeviceQuota(limits.Devices); exceeded {
		return &scheduler.GroupQuotaError{Field: device, Limit: limits.Devices[device], Total: total}
	}
	return nil
}

func jobResourcesChecked(job domain.Job) (domain.ResourceVector, error) {
	resources := job.Task.Resources
	nodes := int64(job.Task.Parallel.Effective().Nodes)
	if nodes <= 0 || resources.Validate() != nil || resources.MilliCPU > math.MaxInt64/nodes ||
		resources.MemoryBytes > math.MaxInt64/nodes || resources.EphemeralStorageBytes > math.MaxInt64/nodes {
		return domain.ResourceVector{}, scheduler.ErrQuotaExceeded
	}
	devices := make(map[string]int64, len(resources.Devices))
	for name, quantity := range resources.Devices {
		if quantity > math.MaxInt64/nodes {
			return domain.ResourceVector{}, scheduler.ErrQuotaExceeded
		}
		devices[name] = quantity * nodes
	}
	return domain.ResourceVector{MilliCPU: resources.MilliCPU * nodes, MemoryBytes: resources.MemoryBytes * nodes,
		EphemeralStorageBytes: resources.EphemeralStorageBytes * nodes, Devices: devices}, nil
}

func addResourcesChecked(a, b domain.ResourceVector) (domain.ResourceVector, error) {
	if a.Validate() != nil || b.Validate() != nil || math.MaxInt64-a.MilliCPU < b.MilliCPU ||
		math.MaxInt64-a.MemoryBytes < b.MemoryBytes || math.MaxInt64-a.EphemeralStorageBytes < b.EphemeralStorageBytes {
		return domain.ResourceVector{}, scheduler.ErrQuotaExceeded
	}
	for name, quantity := range b.Devices {
		if math.MaxInt64-a.Devices[name] < quantity {
			return domain.ResourceVector{}, scheduler.ErrQuotaExceeded
		}
	}
	return a.Add(b), nil
}

func enforceQueueAdmission(tx *bbolt.Tx, job domain.Job, _ time.Time) error {
	if job.BatchConcurrency > 0 {
		var busy int32
		if err := eachActiveJob(tx, func(other domain.Job) error {
			if other.ID != job.ID && other.ArrayID == job.ArrayID && other.AssignmentID != "" {
				busy++
			}
			return nil
		}); err != nil {
			return err
		}
		if busy >= job.BatchConcurrency {
			return scheduler.ErrNoCapacity
		}
	}
	var policy domain.QueuePolicy
	encoded := tx.Bucket(queuePoliciesBucket).Get([]byte(job.Queue))
	if encoded == nil {
		return nil
	}
	if err := json.Unmarshal(encoded, &policy); err != nil {
		return err
	}
	used, err := jobResourcesChecked(job)
	if err != nil {
		return err
	}
	projectUsed := used
	count, projectCount := int64(1), int64(1)
	if err := eachActiveJob(tx, func(other domain.Job) error {
		if other.ID == job.ID || other.Queue != job.Queue || other.AssignmentID == "" {
			return nil
		}
		resources, err := jobResourcesChecked(other)
		if err != nil {
			return err
		}
		used, err = addResourcesChecked(used, resources)
		if err != nil {
			return err
		}
		count++
		if other.ProjectID == job.ProjectID {
			projectUsed, err = addResourcesChecked(projectUsed, resources)
			projectCount++
		}
		return err
	}); err != nil {
		return err
	}
	if err := tx.Bucket(interactiveWorkspacesBucket).ForEach(func(_, data []byte) error {
		var workspace domain.InteractiveWorkspace
		if err := json.Unmarshal(data, &workspace); err != nil {
			return err
		}
		if workspace.Queue != job.Queue {
			return nil
		}
		resources := domain.ResourceVector{EphemeralStorageBytes: workspace.LimitBytes}
		var err error
		used, err = addResourcesChecked(used, resources)
		if err != nil {
			return err
		}
		if workspace.ProjectID == job.ProjectID {
			projectUsed, err = addResourcesChecked(projectUsed, resources)
		}
		return err
	}); err != nil {
		return err
	}
	if policy.MaxConcurrent > 0 && count > int64(policy.MaxConcurrent) || policy.MaxConcurrentPerProject > 0 && projectCount > int64(policy.MaxConcurrentPerProject) ||
		!used.WithinQuota(policy.ResourceQuota) || !projectUsed.WithinQuota(policy.ProjectResourceQuota) {
		return scheduler.ErrQuotaExceeded
	}
	return nil
}

func enforceNodeReservation(tx *bbolt.Tx, job domain.Job, nodeID string, now time.Time) error {
	policies := map[string]domain.QueuePolicy{}
	if err := tx.Bucket(queuePoliciesBucket).ForEach(func(_, encoded []byte) error {
		var policy domain.QueuePolicy
		if err := json.Unmarshal(encoded, &policy); err != nil {
			return err
		}
		policies[policy.Name] = policy
		return nil
	}); err != nil {
		return err
	}
	if !scheduler.NodeReservationAllowsJob(job, nodeID, policies, now) {
		return scheduler.ErrNoCapacity
	}
	return nil
}

// ApplyInteractiveUsage acknowledges a strictly ordered durable WAL record. A
// final receipt, accounting update and release of capacity are one transaction.
func (store *Store) ApplyInteractiveUsage(ctx context.Context, record domain.InteractiveUsageRecord, receivedAt time.Time) (domain.Job, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, false, err
	}
	if !domain.ValidInteractiveID(record.BootID) || !domain.ValidInteractiveID(record.Epoch) || record.Sequence == 0 ||
		record.IntervalStart.IsZero() || record.IntervalEnd.Before(record.IntervalStart) ||
		record.IntervalEnd.After(receivedAt.Add(time.Minute)) || record.Phase == "storage" || record.Counters.WorkspaceByteSeconds != (domain.FractionalCounter{}) || len(record.Reason) > 2048 || (record.Final && !record.EmptyVerified) {
		return domain.Job{}, false, scheduler.ErrInvalidJob
	}
	var result domain.Job
	changed := false
	key := []byte(fmt.Sprintf("%s\x00%020d", record.JobID, record.Sequence))
	err := store.updateReceipt(ctx, key, func(tx *bbolt.Tx, readPrevious func(*domain.InteractiveUsageInterval) error) error {
		job, err := jobFromBucket(tx, record.JobID)
		if err != nil {
			return err
		}
		current := job.Interactive
		if current == nil || job.AssignmentID != record.AllocationID || job.NodeID != record.NodeID {
			return scheduler.ErrConflict
		}
		result = job
		if record.Sequence <= current.Sequence {
			var old domain.InteractiveUsageInterval
			if err := readPrevious(&old); err != nil {
				return err
			}
			a, _ := json.Marshal(old.InteractiveUsageRecord)
			b, _ := json.Marshal(record)
			if string(a) != string(b) {
				return scheduler.ErrConflict
			}
			return nil
		}
		if current.Revision != record.Revision || current.Final || job.Status.Terminal() || record.Sequence != current.Sequence+1 {
			return scheduler.ErrConflict
		}
		previous := current.Counters
		var gapStart *time.Time
		if record.Gap {
			at := current.LastIntervalEnd
			if at.IsZero() {
				at = job.CreatedAt
			}
			gapStart = &at
		}
		if current.Sequence > 0 {
			if record.IntervalStart.Before(current.LastIntervalEnd) || (!record.Gap && !record.IntervalStart.Equal(current.LastIntervalEnd)) {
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
		if record.IntervalEnd.Equal(record.IntervalStart) && (delta != (domain.InteractiveCounters{})) {
			return scheduler.ErrInvalidJob
		}
		if math.MaxUint64-current.Total.CPUUsageMicros < delta.CPUUsageMicros || math.MaxUint64-current.Total.WallTimeNanos < delta.WallTimeNanos {
			return errors.New("interactive total overflow")
		}
		current.Total.CPUUsageMicros += delta.CPUUsageMicros
		current.Total.WallTimeNanos += delta.WallTimeNanos
		current.Total.MemoryByteSeconds, err = current.Total.MemoryByteSeconds.Add(delta.MemoryByteSeconds)
		if err != nil {
			return err
		}
		current.Total.GPUDeviceSeconds, err = current.Total.GPUDeviceSeconds.Add(delta.GPUDeviceSeconds)
		if err != nil {
			return err
		}
		if record.ResourceChange != nil {
			if err := commitInteractiveResize(tx, &job, record.ResourceChange, receivedAt); err != nil {
				return err
			}
		}
		current.BootID, current.Epoch, current.Sequence = record.BootID, record.Epoch, record.Sequence
		current.Counters, current.LastIntervalEnd = record.Counters, record.IntervalEnd.UTC()
		current.AccountingGap = current.AccountingGap || record.Gap
		current.Final = record.Final
		if job.StartedAt == nil && record.Phase != "prepared" {
			started := record.IntervalStart.UTC()
			job.StartedAt = &started
		}
		if job.Status != domain.JobStatusCanceling {
			job.Status = domain.JobStatusRunning
			if record.Phase == "prepared" {
				job.Status = domain.JobStatusAssigned
			}
			if current.Resize == nil && (record.Phase == "prepared" || record.Phase == "running") {
				// A fresh supervisor receipt supersedes a transient start failure.
				job.Reason = ""
			}
		}
		job.UpdatedAt = receivedAt.UTC()
		observed := record.IntervalEnd.UTC()
		job.Usage = domain.JobUsage{CPUUsageMicros: current.Total.CPUUsageMicros, MemoryByteSeconds: current.Total.MemoryByteSeconds.Whole,
			GPUDeviceSeconds: current.Total.GPUDeviceSeconds.Whole, WallTimeMillis: current.Total.WallTimeNanos / uint64(time.Millisecond), ObservedAt: &observed}
		if record.Final {
			if err := releaseJobResources(tx, job, receivedAt); err != nil {
				return err
			}
			if err := retainWorkspace(tx, job, current.AppliedResources(job.Task.Resources).Resources.EphemeralStorageBytes, receivedAt); err != nil {
				return err
			}
			current.Resize = nil
			if job.Status == domain.JobStatusCanceling {
				job.Status = domain.JobStatusCanceled
			} else if record.ExitCode != 0 {
				job.Status = domain.JobStatusFailed
			} else {
				job.Status = domain.JobStatusSucceeded
			}
			job.ExitCode, job.Reason, job.FinishedAt = record.ExitCode, record.Reason, &observed
			if err := tx.Bucket(jobAssignmentsBucket).Delete([]byte(job.AssignmentID)); err != nil {
				return err
			}
		}
		interval := domain.InteractiveUsageInterval{InteractiveUsageRecord: record, OwnerID: job.OwnerID, OwnerName: job.OwnerName, Delta: delta, GapStart: gapStart}
		if err := putUsageInterval(tx, key, interval); err != nil {
			return err
		}
		if err := putJob(tx, job); err != nil {
			return err
		}
		result, changed = job, true
		return nil
	})
	return result, changed, err
}

func (store *Store) ListInteractiveUsage(ctx context.Context, from, to time.Time, ownerID string) ([]domain.InteractiveUsageInterval, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := []domain.InteractiveUsageInterval{}
	err := store.database.View(func(tx *bbolt.Tx) error {
		visit := func(_, encoded []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var interval domain.InteractiveUsageInterval
			if err := json.Unmarshal(encoded, &interval); err != nil {
				return err
			}
			start := interval.IntervalStart
			if interval.GapStart != nil && interval.GapStart.Before(start) {
				start = *interval.GapStart
			}
			if (ownerID == "" || interval.OwnerID == ownerID) && interval.IntervalEnd.After(from) && start.Before(to) {
				result = append(result, interval)
			}
			return nil
		}
		if err := scanArchive(tx, archivedUsage, func(s archiveSegment) error {
			if (ownerID != "" && ownerID != s.Owner) || !s.To.After(from) || !s.From.Before(to) {
				return nil
			}
			rows, err := readArchive(ctx, s)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if err := visit(row.Key, row.Value); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		return tx.Bucket(interactiveUsageBucket).ForEach(visit)
	})
	if err == nil {
		slices.SortStableFunc(result, func(a, b domain.InteractiveUsageInterval) int {
			if cmp := strings.Compare(a.JobID, b.JobID); cmp != 0 {
				return cmp
			}
			return cmp.Compare(a.Sequence, b.Sequence)
		})
	}
	return result, err
}

func (store *Store) NoteInteractiveFailure(ctx context.Context, jobID, nodeID, reason string, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		job, err := jobFromBucket(tx, jobID)
		if err != nil {
			return err
		}
		if job.Interactive == nil || job.NodeID != nodeID {
			return scheduler.ErrConflict
		}
		if job.Status.Terminal() {
			return nil
		}
		if job.Status != domain.JobStatusCanceling {
			job.Status = domain.JobStatusOrphaned
		}
		job.Reason, job.UpdatedAt = reason, now.UTC()
		return putJob(tx, job)
	})
}
