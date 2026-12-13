package interactive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

type resizeIntent struct {
	ID     string `json:"id"`
	Before Spec   `json:"before"`
	Target Spec   `json:"target"`
}
type resizeResult struct {
	BeforeRevision uint64                          `json:"beforeRevision"`
	Spec           Spec                            `json:"spec"`
	Receipt        domain.InteractiveResizeReceipt `json:"receipt"`
}

func validateResizeResult(intent resizeIntent, result resizeResult) error {
	expected := intent.Before
	if result.Receipt.Applied {
		expected = intent.Target
	}
	expected.Revision = intent.Target.Revision
	if result.BeforeRevision != intent.Before.Revision || result.Receipt.ID != intent.ID || result.Receipt.Revision != intent.Target.Revision || result.Spec.Validate() != nil || result.Spec.JobID != expected.JobID || result.Spec.AllocationID != expected.AllocationID || result.Spec.Identity != expected.Identity || result.Spec.Revision != expected.Revision || !result.Spec.ExpiresAt.Equal(expected.ExpiresAt) || !result.Spec.ResourceSet().Equal(expected.ResourceSet()) {
		return ErrConflict
	}
	return nil
}

// After kernel emptiness is proven, an already verified resize decision can
// be reported from local durable state. No live limits or namespace remain
// to reapply. An uncommitted workspace quota still has to be restored.
func (manager *NodeManager) settleStoppedResize(directory string, journal *Journal, spec Spec, last domain.InteractiveUsageRecord, sample *cgroupSample) (Spec, domain.InteractiveUsageRecord, error) {
	revision := last.Revision
	if last.ResourceChange != nil {
		revision = last.ResourceChange.Revision
	}
	var intent resizeIntent
	if err := readJSON(filepath.Join(directory, "resize"), &intent); errors.Is(err, os.ErrNotExist) {
		if revision != spec.Revision {
			return spec, last, ErrConflict
		}
		return spec, last, nil
	} else if err != nil {
		return spec, last, err
	}
	before, target := intent.Before, intent.Target
	if before.Validate() != nil || target.Validate() != nil || !domain.ValidInteractiveID(intent.ID) ||
		before.JobID != spec.JobID || before.AllocationID != spec.AllocationID || before.Identity != spec.Identity || !before.ExpiresAt.Equal(spec.ExpiresAt) ||
		target.JobID != before.JobID || target.AllocationID != before.AllocationID || target.Identity != before.Identity || !target.ExpiresAt.Equal(before.ExpiresAt) ||
		before.Revision == ^uint64(0) || target.Revision != before.Revision+1 {
		return spec, last, ErrConflict
	}
	var completed resizeResult
	err := readJSON(filepath.Join(directory, "resize-result"), &completed)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return spec, last, err
	}
	atBefore := spec.Revision == before.Revision && spec.ResourceSet().Equal(before.ResourceSet())
	if completed.Receipt.ID != intent.ID {
		if revision != before.Revision || !atBefore {
			return spec, last, ErrConflict
		}
		if before.Resources.EphemeralStorageBytes != target.Resources.EphemeralStorageBytes {
			account, err := manager.accountingAccount(spec.Identity)
			if err != nil {
				return spec, last, err
			}
			if err := applyWorkspaceQuota(account, uint64(before.Resources.EphemeralStorageBytes)); err != nil {
				return spec, last, err
			}
		}
		return spec, last, nil
	}
	if err := validateResizeResult(intent, completed); err != nil {
		return spec, last, err
	}
	atResult := spec.Revision == completed.Spec.Revision && spec.ResourceSet().Equal(completed.Spec.ResourceSet())
	if revision == completed.Spec.Revision && atResult {
		return spec, last, nil
	}
	if revision != before.Revision || !atBefore && !atResult {
		return spec, last, ErrConflict
	}
	record, err := stoppedRecoveryReceipt(before, last, sample)
	if err != nil {
		return spec, last, err
	}
	record.ResourceChange = &completed.Receipt
	if !atResult {
		if err := writeJSONAtomic(filepath.Join(directory, "spec"), completed.Spec, 0600); err != nil {
			return spec, last, err
		}
	}
	if err := journal.Append(record); err != nil {
		return spec, last, err
	}
	return completed.Spec, record, nil
}

func (manager *NodeManager) Resize(ctx context.Context, message *xirangv1.ResizeInteractive) error {
	if message == nil || !domain.ValidInteractiveID(message.Id) || message.PreviousRevision == 0 {
		return ErrInvalid
	}
	target, err := SpecFromProto(message.Target)
	if err != nil {
		return err
	}
	if message.PreviousRevision == ^uint64(0) || target.Revision != message.PreviousRevision+1 {
		return ErrInvalid
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	unlock, err := manager.lockResources()
	if err != nil {
		return err
	}
	defer unlock()
	return (&Journal{directory: manager.allocationDirectory(target.AllocationID)}).locked(func() error {
		current, err := manager.loadSpec(target.AllocationID)
		if err != nil {
			return err
		}
		if current.JobID != target.JobID || current.Identity != target.Identity || !current.ExpiresAt.Equal(target.ExpiresAt) {
			return ErrConflict
		}
		directory := manager.allocationDirectory(target.AllocationID)
		var result resizeResult
		if err := readJSON(filepath.Join(directory, "resize-result"), &result); err == nil && result.Receipt.ID == message.Id && result.Spec.Revision == target.Revision {
			return nil
		}
		if current.Revision != message.PreviousRevision {
			return ErrConflict
		}
		if _, err := os.Stat(filepath.Join(directory, "stop")); err == nil {
			return ErrConflict
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if !current.ExpiresAt.After(time.Now()) {
			return ErrConflict
		}
		if err := manager.verifyLocalLease(target); err != nil {
			return err
		}
		intent := resizeIntent{ID: message.Id, Before: current, Target: target}
		var existing resizeIntent
		if err := readJSON(filepath.Join(directory, "resize"), &existing); err == nil {
			if existing.ID != intent.ID || !existing.Target.ResourceSet().Equal(target.ResourceSet()) || existing.Target.Revision != target.Revision {
				return ErrConflict
			}
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return writeJSONAtomic(filepath.Join(directory, "resize"), intent, 0600)
	})
}

func (worker *supervisor) applyPendingResize(ctx context.Context, manager *NodeManager, last domain.InteractiveUsageRecord) (domain.InteractiveUsageRecord, error) {
	var intent resizeIntent
	if err := readJSON(filepath.Join(worker.directory, "resize"), &intent); errors.Is(err, os.ErrNotExist) {
		return last, nil
	} else if err != nil {
		return last, err
	}
	return worker.finishResize(ctx, manager, last, intent)
}
func (worker *supervisor) finishResize(ctx context.Context, manager *NodeManager, last domain.InteractiveUsageRecord, intent resizeIntent) (domain.InteractiveUsageRecord, error) {
	if intent.Target.Validate() != nil || intent.Before.Validate() != nil || intent.Before.AllocationID != worker.spec.AllocationID || intent.Target.AllocationID != worker.spec.AllocationID || intent.Before.Identity != intent.Target.Identity || intent.Before.JobID != intent.Target.JobID || !intent.Before.ExpiresAt.Equal(intent.Target.ExpiresAt) || intent.Target.Revision != intent.Before.Revision+1 {
		return last, ErrInvalid
	}
	// A task waiting in kernel I/O can delay the cgroup freezer indefinitely.
	// Keep the old lease, its metering loop and the PTY alive while it settles.
	if !worker.resizeFreezePending {
		if err := worker.group.Freeze(true); err != nil {
			return last, err
		}
		worker.resizeFreezePending = true
	}
	frozen, err := worker.group.effectiveFrozen()
	if err != nil || !frozen {
		return last, err
	}
	unlock, err := manager.lockResources()
	if err != nil {
		return last, err
	}
	defer unlock()
	var completed resizeResult
	found := false
	if err := readJSON(filepath.Join(worker.directory, "resize-result"), &completed); err == nil {
		found = completed.Receipt.ID == intent.ID && completed.Spec.Revision == intent.Target.Revision
	} else if !errors.Is(err, os.ErrNotExist) {
		return last, err
	}
	// Stop and resize share the node lease lock. A stop during the freeze
	// wait supersedes an unapplied change. A committed decision still needs
	// its ordered receipt on recovery before final settlement.
	if err := worker.enforceStop(time.Now()); err != nil {
		return last, err
	}
	if !found && worker.stopping {
		return last, nil
	}
	if err := manager.verifyLocalLease(intent.Target); err != nil {
		return last, err
	}
	if !found {
		if worker.spec.Revision != intent.Before.Revision {
			return last, ErrConflict
		}
		applyErr := worker.applyResourceSet(ctx, manager, intent.Target, true)
		resultSpec := intent.Target
		if applyErr != nil {
			if rollbackErr := worker.applyResourceSet(ctx, manager, intent.Before, false); rollbackErr != nil {
				return last, fmt.Errorf("resource change failed and rollback is unverified: %w", errors.Join(applyErr, rollbackErr))
			}
			resultSpec = intent.Before
			resultSpec.Revision = intent.Target.Revision
		}
		receipt := domain.InteractiveResizeReceipt{ID: intent.ID, Revision: intent.Target.Revision, Applied: applyErr == nil}
		if applyErr != nil {
			receipt.Reason = applyErr.Error()
			if len(receipt.Reason) > 2048 {
				receipt.Reason = receipt.Reason[:2048]
			}
		}
		completed = resizeResult{BeforeRevision: intent.Before.Revision, Spec: resultSpec, Receipt: receipt}
		if err := writeJSONAtomic(filepath.Join(worker.directory, "resize-result"), completed, 0600); err != nil {
			return last, err
		}
	} else {
		// The prior process may have died after recording its decision. Reapply
		// every component, including mounts, before acknowledging recovery.
		if err := validateResizeResult(intent, completed); err != nil {
			return last, err
		}
		if err := worker.applyResourceSet(ctx, manager, completed.Spec, false); err != nil {
			return last, err
		}
	}
	// Spec and decision precede the WAL acknowledgement. On a crash recovery
	// reconstructs the same marker before any workload may run with new limits.
	if err := writeJSONAtomic(filepath.Join(worker.directory, "spec"), completed.Spec, 0600); err != nil {
		return last, err
	}
	if last.Revision == completed.BeforeRevision && (last.ResourceChange == nil || last.ResourceChange.ID != completed.Receipt.ID) {
		marker := last
		marker.Sequence++
		marker.IntervalStart = last.IntervalEnd
		boundary := time.Now()
		elapsed := boundary.UTC().Sub(last.IntervalEnd)
		if elapsed < 0 {
			return last, errors.New("clock regressed during resource change")
		}
		marker.IntervalEnd = boundary.UTC()
		var err error
		marker.Counters.GPUDeviceSeconds, err = marker.Counters.GPUDeviceSeconds.Integrate(uint64(len(intent.Before.GPUs)), elapsed)
		if err != nil {
			return last, err
		}
		sample, err := worker.group.Sample()
		if err != nil {
			return last, err
		}
		if sample.CPUUsageMicros < last.KernelCPUUsageMicros || ^uint64(0)-marker.Counters.CPUUsageMicros < sample.CPUUsageMicros-last.KernelCPUUsageMicros || ^uint64(0)-marker.Counters.WallTimeNanos < uint64(elapsed) {
			return last, errors.New("resize counters overflow or regressed")
		}
		marker.Counters.CPUUsageMicros += sample.CPUUsageMicros - last.KernelCPUUsageMicros
		marker.KernelCPUUsageMicros = sample.CPUUsageMicros
		marker.Counters.WallTimeNanos += uint64(elapsed)
		if elapsed <= 3*time.Second {
			marker.Counters.MemoryByteSeconds, err = marker.Counters.MemoryByteSeconds.Integrate(sample.MemoryBytes, elapsed)
			if err != nil {
				return last, err
			}
		}
		worker.resourceBoundary = boundary
		marker.Revision = completed.BeforeRevision
		marker.ResourceChange = &completed.Receipt
		marker.Gap = elapsed > 3*time.Second
		if err := worker.journal.Append(marker); err != nil {
			return last, err
		}
		last = marker
	}
	worker.spec = completed.Spec
	if err := os.Remove(filepath.Join(worker.directory, "resize")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return last, err
	}
	if err := syncDirectory(worker.directory); err != nil {
		return last, err
	}
	worker.resizeFreezePending = false
	return last, nil // caller unfreezes only after it has adopted this receipt
}

func (worker *supervisor) applyResourceSet(ctx context.Context, manager *NodeManager, target Spec, validate bool) error {
	if validate {
		inventory, err := manager.ResourceInventory()
		if err != nil {
			return err
		}
		if err := target.ResourceSet().ValidateInventory(inventory, target.Identity.OwnerID); err != nil {
			return err
		}
		if err := manager.verifyGPUAvailability(ctx, target); err != nil {
			return err
		}
		if len(worker.spec.GPUs) > 0 && !slices.Equal(worker.spec.GPUs, target.GPUs) {
			removed := false
			for _, g := range worker.spec.GPUs {
				removed = removed || !slices.Contains(target.GPUs, g)
			}
			if removed {
				if err := worker.group.verifyNoGPUHandles(); err != nil {
					return err
				}
				if err := manager.verifyReleasedGPUContexts(ctx, worker.spec.GPUs, target.GPUs); err != nil {
					return err
				}
			}
		}
		sample, err := worker.group.Sample()
		if err != nil {
			return err
		}
		if uint64(target.Resources.MemoryBytes) < sample.MemoryBytes {
			return errors.New("memory currently in use exceeds requested limit")
		}
	}
	account, err := manager.account(target.Identity)
	if err != nil {
		return err
	}
	if worker.spec.Resources.EphemeralStorageBytes > 0 && target.Resources.EphemeralStorageBytes == 0 {
		return errors.New("a retained workspace quota cannot be removed by resizing compute")
	}
	if target.Resources.EphemeralStorageBytes > 0 {
		if err := applyWorkspaceQuota(account, uint64(target.Resources.EphemeralStorageBytes)); err != nil {
			return err
		}
	}
	if err := worker.group.applyCPUSet(target, manager.config.ExclusiveCPUs); err != nil {
		return err
	}
	for name, value := range map[string]string{"cpu.max": fmt.Sprintf("%d 100000", target.Resources.MilliCPU*100), "memory.max": strconv.FormatInt(target.Resources.MemoryBytes, 10)} {
		if err := writeControl(worker.group.path, name, value); err != nil {
			return err
		}
		actual, err := os.ReadFile(filepath.Join(worker.group.path, name))
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(actual)) != value {
			return errors.New("resource hard limit differs from request")
		}
	}
	if len(manager.config.GPUUUIDs) > 0 {
		if err := worker.group.authorizeDevices(target.GPUs); err != nil {
			return err
		}
	}
	sample, err := worker.group.Sample()
	if err != nil {
		return err
	}
	// Reconcile even when the desired spec equals the old spec: an earlier
	// attempt may have changed only part of the namespace before failing.
	if sample.Populated && len(manager.config.GPUUUIDs) > 0 {
		if err := writeJSONAtomic(filepath.Join(worker.directory, "mount-target"), target, 0600); err != nil {
			return err
		}
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		command := exec.CommandContext(bounded, DefaultBinaryPath, "device-mounts", target.AllocationID)
		command.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
		if output, err := command.CombinedOutput(); err != nil {
			return fmt.Errorf("update GPU device namespace: %w: %.2048s", err, output)
		}
	}
	return nil
}

func (group *workloadCgroup) verifyNoGPUHandles() error {
	var kfd unix.Stat_t
	if err := unix.Stat(deviceSourcePath("/dev/kfd"), &kfd); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(group.path, "cgroup.procs"))
	if err != nil {
		return err
	}
	for _, text := range strings.Fields(string(raw)) {
		pid, err := strconv.ParseUint(text, 10, 32)
		if err != nil {
			return err
		}
		entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			path, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, entry.Name()))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if strings.Contains(path, "/nvidia") || path == "/dev/kfd" || strings.HasPrefix(path, "/dev/dri/renderD") {
				return errors.New("GPU handles remain open; release GPU contexts before shrinking")
			}
			// Check rdev too: a renamed device mount or /proc path must not hide a FD.
			var stat unix.Stat_t
			if err := unix.Stat(fmt.Sprintf("/proc/%d/fd/%s", pid, entry.Name()), &stat); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			if stat.Mode&unix.S_IFMT == unix.S_IFCHR && (unix.Major(stat.Rdev) == 195 || unix.Major(stat.Rdev) == 226 || stat.Rdev == kfd.Rdev) {
				return errors.New("GPU device handle remains open")
			}
		}
		maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if strings.Contains(string(maps), "/dev/nvidia") || strings.Contains(string(maps), "/dev/kfd") || strings.Contains(string(maps), "/dev/dri/renderD") {
			return errors.New("GPU mappings remain active; unmap them before shrinking")
		}
	}
	return nil
}
