package clusterops

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

func decodeSharedCapacity(output []byte, at time.Time) (capacityObservation, error) {
	var wire struct {
		UsedBytes                               *uint64
		AvailableBytes, TotalBytes              uint64
		DirectoryUsageMeasured                  bool
		BackingFilesystem                       *domain.SharedBackingFilesystem
		QuotaStatus                             string
		QuotaEnforcedBytes, QuotaAllocatedBytes uint64
		QuotaError                              string
		QuotaSharedWith                         string
	}
	if err := json.Unmarshal(output, &wire); err != nil || wire.TotalBytes == 0 {
		return capacityObservation{}, fmt.Errorf("invalid shared capacity response")
	}
	switch wire.QuotaStatus {
	case "": // older source Agents have no quota observation
		wire.QuotaStatus = "unknown"
	case "available", "unlimited", "enforced", "unsupported", "unknown":
	case "shared":
		if wire.QuotaSharedWith == "" || wire.QuotaSharedWith == domain.BuildSpaceID {
			return capacityObservation{}, fmt.Errorf("missing or invalid shared quota parent")
		}
	default:
		return capacityObservation{}, fmt.Errorf("invalid shared quota observation")
	}
	if wire.QuotaStatus != "shared" && wire.QuotaSharedWith != "" {
		return capacityObservation{}, fmt.Errorf("unexpected shared quota parent")
	}
	if wire.QuotaStatus == "enforced" && wire.QuotaEnforcedBytes == 0 {
		return capacityObservation{}, fmt.Errorf("missing enforced capacity limit")
	}
	var used uint64
	if wire.UsedBytes != nil {
		used = *wire.UsedBytes
	}
	if fs := wire.BackingFilesystem; fs != nil && (fs.ID == "" || fs.TotalBytes == 0 || fs.AvailableBytes > fs.TotalBytes) {
		wire.BackingFilesystem = nil
	}
	return capacityObservation{usedBytes: used, availableBytes: wire.AvailableBytes, totalBytes: wire.TotalBytes,
		directoryUsageMeasured: wire.DirectoryUsageMeasured && wire.UsedBytes != nil, backingFilesystem: wire.BackingFilesystem,
		observedAt: at, quotaStatus: wire.QuotaStatus, quotaEnforcedBytes: wire.QuotaEnforcedBytes,
		quotaAllocatedBytes: wire.QuotaAllocatedBytes, quotaError: wire.QuotaError, quotaSharedWith: wire.QuotaSharedWith}, nil
}

// SummarizeSharedStorage counts the measured source directory for each space.
// Filesystem capacity represents the backing stores and is counted once for
// multiple directories or sparse loop images on the same source filesystem.
func SummarizeSharedStorage(spaces []domain.SharedSpace) domain.SharedStorageSummary {
	var summary domain.SharedStorageSummary
	var used, free, total uint64
	type filesystemKey struct{ nodeID, id string }
	filesystems := make(map[filesystemKey]domain.SharedSpace)
	seen := make(map[string]bool)
	for _, space := range spaces {
		if seen[space.ID] {
			continue
		}
		seen[space.ID] = true
		observed := space.CapacityObservedAt != nil && space.CapacityError == ""
		if space.DirectoryUsageObservedAt == nil || math.MaxUint64-used < space.UsedBytes {
			summary.MissingUsageSpaceIDs = append(summary.MissingUsageSpaceIDs, space.ID)
		} else {
			used += space.UsedBytes
		}
		if !observed || space.BackingFilesystem == nil {
			summary.MissingBackingSpaceIDs = append(summary.MissingBackingSpaceIDs, space.ID)
			continue
		}
		key := filesystemKey{space.SourceNodeID, space.BackingFilesystem.ID}
		if previous, exists := filesystems[key]; !exists || space.CapacityObservedAt.After(*previous.CapacityObservedAt) {
			filesystems[key] = space
		}
	}
	if len(summary.MissingUsageSpaceIDs) == 0 {
		summary.UsedBytes = &used
	}
	if len(summary.MissingBackingSpaceIDs) == 0 {
		for _, space := range filesystems {
			fs := space.BackingFilesystem
			if math.MaxUint64-total < fs.TotalBytes || math.MaxUint64-free < fs.AvailableBytes {
				return summary
			}
			total += fs.TotalBytes
			free += fs.AvailableBytes
		}
		summary.TotalBytes, summary.AvailableBytes = &total, &free
	}
	return summary
}

// UpdateQuota is an explicit administrative action. Reconciliation never turns
// a persisted desired limit into an unverified enforcement claim or silently
// changes filesystem-wide quota settings. The host validates current free space
// and reads the kernel limit back before acknowledging the operation.
func (service *Service) UpdateQuota(ctx context.Context, id string, limit uint64) (domain.SharedSpace, error) {
	release := service.volumes.acquire(id, true)
	defer release()
	service.mu.Lock()
	defer service.mu.Unlock()
	if limit > 1<<60 || limit%1024 != 0 {
		return domain.SharedSpace{}, fmt.Errorf("%w: capacity limit must be zero or a whole number of KiB", ErrInvalid)
	}
	space, err := service.repository.GetSharedSpace(ctx, id)
	if err != nil {
		return domain.SharedSpace{}, err
	}
	if id == domain.BuildSpaceID {
		parent, err := service.repository.GetSharedSpace(ctx, space.BuildParentID)
		if err != nil || space.ID != id || parent.ID == "" || parent.ID != space.BuildParentID || parent.ID == space.ID ||
			space.Purpose != domain.SharedSpacePurposeBuild || space.OwnerGeneration != "" ||
			space.SourceNodeID != parent.SourceNodeID || space.SourcePath != filepath.Join(filepath.Dir(parent.SourcePath), "Build") ||
			space.MountPath != space.SourcePath {
			return domain.SharedSpace{}, fmt.Errorf("%w: managed Build source does not match its registered parent", ErrInvalid)
		}
	}
	source, err := service.nodes.GetNode(ctx, space.SourceNodeID)
	if err != nil || nodeUnavailable(source) || nodeNotOnline(source) {
		return domain.SharedSpace{}, fmt.Errorf("%w: shared source node is unavailable", ErrInvalid)
	}
	// Do not rely on a 30-second cached or client-supplied capacity value.
	// quota-set checks the underlying filesystem immediately before applying.
	args := []string{"quota-set", space.ID, space.SourcePath, strconv.FormatUint(limit, 10)}
	if space.OwnerGeneration != "" {
		args = append(args, "owner-local", space.OwnerGeneration)
	}
	_, err = service.runner.Run(ctx, source, args...)
	service.invalidateCapacity(id)
	if err != nil {
		return domain.SharedSpace{}, fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	space.QuotaBytes, space.UpdatedAt = limit, service.now().UTC()
	if err := service.repository.PutSharedSpace(ctx, space); err != nil {
		return domain.SharedSpace{}, fmt.Errorf("kernel quota updated, but saving its configuration failed: %w", err)
	}
	output, err := service.runner.Run(ctx, source, spaceStatsArgs(space)...)
	if err != nil {
		return domain.SharedSpace{}, fmt.Errorf("kernel quota updated, but its capacity observation is unavailable: %w", err)
	}
	observation, err := decodeSharedCapacity(output, service.now().UTC())
	confirmed := observation.quotaEnforcedBytes == limit && (limit == 0 || observation.quotaStatus == "enforced")
	if id == domain.BuildSpaceID && limit == 0 {
		confirmed = confirmed && (observation.quotaStatus == "unlimited" || observation.quotaStatus == "available")
	}
	if err != nil || !confirmed {
		return domain.SharedSpace{}, fmt.Errorf("%w: quota update was acknowledged but its independent observation did not confirm enforcement; refresh the shared space", ErrInvalid)
	}
	service.storeCapacity(space, observation)
	applyCapacity(&space, observation)
	service.describeSpace(ctx, &space)
	return space, nil
}

func spaceStatsArgs(space domain.SharedSpace) []string {
	args := []string{"stats", space.ID, space.SourcePath}
	if space.OwnerGeneration != "" {
		args = append(args, "owner-local", space.OwnerGeneration)
	}
	return args
}
