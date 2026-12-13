package interactive

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

// A supervisor owns this lock from before it prepares the cgroup until
// after it closes all attachments. An Agent never waits for that owner
// while holding the resource lease lock.
func lockSupervisor(directory string) (func(), error) {
	lock, err := os.OpenFile(filepath.Join(directory, "supervisor.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return func() { _ = lock.Close() }, nil
}

func (manager *NodeManager) settleStopped(spec Spec) error {
	var filesystem unix.Statfs_t
	if err := unix.Statfs("/sys/fs/cgroup", &filesystem); err != nil {
		return err
	}
	if filesystem.Type != unix.CGROUP2_SUPER_MAGIC {
		return errors.New("interactive settlement requires cgroup v2")
	}
	return manager.settleStoppedAt(spec, unitCgroupPath(spec.AllocationID))
}

// The caller has persisted the stop tombstone and holds the resource lock.
// A live supervisor handles cancellation itself. An absent supervisor can
// leave an empty cgroup, an orphaned payload, or no cgroup after a reboot.
func (manager *NodeManager) settleStoppedAt(spec Spec, unitPath string) error {
	directory := manager.allocationDirectory(spec.AllocationID)
	unlock, err := lockSupervisor(directory)
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	journal, err := openJournal(filepath.Join(directory, "wal"))
	if err != nil {
		return err
	}
	last, found, err := journal.Last()
	if err != nil {
		return err
	}
	if found && (last.JobID != spec.JobID || last.AllocationID != spec.AllocationID || last.NodeID != spec.Identity.NodeID) {
		return ErrConflict
	}
	if found && last.Final {
		if !last.EmptyVerified {
			return ErrConflict
		}
		return nil
	}
	sample, empty, err := settlePayload(unitPath)
	if err != nil || !empty {
		return err
	}
	if !found {
		var started bool
		if err := readJSON(filepath.Join(directory, "started"), &started); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if started {
			return errors.New("launched interactive allocation has no accounting receipts")
		}
		return recordUnstartedFinal(journal, spec, "interactive allocation ended before launch", 0)
	}
	spec, last, err = manager.settleStoppedResize(directory, journal, spec, last, sample)
	if err != nil {
		return err
	}
	final, err := stoppedRecoveryReceipt(spec, last, sample)
	if err != nil {
		return err
	}
	final.Phase, final.Final, final.EmptyVerified = "final", true, true
	return journal.Append(final)
}

// cgroup.events includes descendant processes. Sending cgroup.kill is
// asynchronous, so a subsequent observation must prove the unit is empty.
// A missing cgroup on the verified cgroup2 filesystem has no surviving PIDs.
func settlePayload(unitPath string) (*cgroupSample, bool, error) {
	unitPopulated, unitExists, err := stoppedGroupPopulated(unitPath)
	if err != nil {
		return nil, false, err
	}
	if !unitExists {
		return nil, true, nil
	}
	group := &workloadCgroup{path: filepath.Join(unitPath, "payload")}
	payloadPopulated, payloadExists, err := stoppedGroupPopulated(group.path)
	if err != nil {
		return nil, false, err
	}
	if !payloadExists {
		return nil, !unitPopulated, nil
	}
	if payloadPopulated {
		return nil, false, group.Kill()
	}
	if unitPopulated {
		return nil, false, nil
	}
	sample, err := group.Sample()
	return &sample, err == nil && !sample.Populated, err
}

func stoppedGroupPopulated(path string) (populated, exists bool, err error) {
	populated, err = cgroupPopulated(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
			return false, false, nil
		}
	}
	return populated, err == nil, err
}

func stoppedRecoveryReceipt(spec Spec, last domain.InteractiveUsageRecord, sample *cgroupSample) (domain.InteractiveUsageRecord, error) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return domain.InteractiveUsageRecord{}, err
	}
	bootID := strings.TrimSpace(string(boot))
	epoch, err := randomID(16)
	if err != nil {
		return domain.InteractiveUsageRecord{}, err
	}
	now := time.Now().UTC()
	if now.Before(last.IntervalEnd) {
		return domain.InteractiveUsageRecord{}, errors.New("node clock regressed during interactive recovery; reservation remains held")
	}
	var counters domain.InteractiveCounters
	counters.GPUDeviceSeconds, err = counters.GPUDeviceSeconds.Integrate(uint64(len(spec.GPUs)), now.Sub(last.IntervalEnd))
	if err != nil {
		return domain.InteractiveUsageRecord{}, err
	}
	reason, exitCode := "interactive allocation ended", last.ExitCode
	if !spec.ExpiresAt.After(now) {
		reason, exitCode = "interactive allocation time limit reached", 124
	}
	var kernelCPU uint64
	if sample != nil {
		kernelCPU = sample.CPUUsageMicros
		if bootID == last.BootID && kernelCPU >= last.KernelCPUUsageMicros {
			counters.CPUUsageMicros = kernelCPU - last.KernelCPUUsageMicros
		}
		if sample.OOMKills > 0 {
			reason, exitCode = "interactive memory limit exceeded", 137
		}
	}
	return domain.InteractiveUsageRecord{JobID: spec.JobID, AllocationID: spec.AllocationID, NodeID: spec.Identity.NodeID,
		Revision: spec.Revision, BootID: bootID, Epoch: epoch, Sequence: last.Sequence + 1, IntervalStart: last.IntervalEnd,
		IntervalEnd: now, Counters: counters, KernelCPUUsageMicros: kernelCPU,
		Gap: true, ExitCode: exitCode, Reason: reason, Phase: "stopping"}, nil
}
