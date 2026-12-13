package interactive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

type workspaceSpec struct {
	Identity domain.InteractiveIdentity `json:"identity"`
}

func workspaceUnit(id string) string { return "xirang-interactive-storage-" + id + ".service" }
func (manager *NodeManager) workspaceDirectory(id string) string {
	return filepath.Join(manager.directory, "workspaces", id)
}

// Transient units disappear on reboot. Retained workspace records must restart
// their independent meters even when no compute allocation is active.
func (manager *NodeManager) RecoverWorkspaceMeters(ctx context.Context) error {
	entries, err := os.ReadDir(filepath.Join(manager.directory, "workspaces"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() || !domain.ValidInteractiveID(entry.Name()) {
			continue
		}
		var spec workspaceSpec
		if err := readJSON(filepath.Join(manager.workspaceDirectory(entry.Name()), "spec"), &spec); err != nil {
			failures = append(failures, err)
			continue
		}
		if entry.Name() != domain.InteractiveWorkspaceID(spec.Identity) {
			failures = append(failures, ErrInvalid)
			continue
		}
		if err := manager.ensureWorkspaceMeter(ctx, Spec{Identity: spec.Identity, Resources: domain.ResourceVector{EphemeralStorageBytes: 1}}); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (manager *NodeManager) ensureWorkspaceMeter(ctx context.Context, spec Spec) error {
	if spec.Resources.EphemeralStorageBytes == 0 {
		return nil
	}
	account, err := manager.accountingAccount(spec.Identity)
	if err != nil {
		return err
	}
	if _, err := inspectWorkspaceQuota(account); err != nil {
		return err
	}
	id := domain.InteractiveWorkspaceID(spec.Identity)
	directory := manager.workspaceDirectory(id)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	path := filepath.Join(directory, "spec")
	var previous workspaceSpec
	if err := readJSON(path, &previous); err == nil {
		if previous.Identity != spec.Identity {
			return ErrConflict
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if err := writeJSONAtomic(path, workspaceSpec{Identity: spec.Identity}, 0600); err != nil {
		return err
	}
	output, err := manager.run(ctx, "/usr/bin/systemctl", "show", workspaceUnit(id), "--property=LoadState,ActiveState", "--value")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(output), "\n") {
		if line == "active" || line == "activating" || line == "reloading" {
			return nil
		}
	}
	if !strings.Contains(string(output), "not-found") {
		_, err = manager.run(ctx, "/usr/bin/systemctl", "start", workspaceUnit(id))
		return err
	}
	args := []string{"--quiet", "--unit=" + workspaceUnit(id), "--property=Type=exec", "--property=Restart=on-failure", "--property=RestartSec=3s", "--property=NoNewPrivileges=yes", "--property=ProtectSystem=strict", "--property=ProtectHome=yes", "--property=PrivateTmp=yes", "--property=ReadWritePaths=" + manager.directory + " /sys/fs/cgroup", "--property=CapabilityBoundingSet=CAP_SYS_ADMIN CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH", "--property=MemoryMax=128M", "--property=CPUQuota=10%", DefaultBinaryPath, "workspace-meter", id}
	_, err = manager.run(ctx, "/usr/bin/systemd-run", args...)
	return err
}

// RunWorkspaceMeter outlives compute units and the Agent. Quota usage includes
// sparse allocation, hard links, and unlinked open files in the same project;
// it is not a directory walk or an I/O byte counter.
func RunWorkspaceMeter(ctx context.Context, id string) error {
	if os.Geteuid() != 0 || !domain.ValidInteractiveID(id) || !strings.HasPrefix(id, "iw_") {
		return ErrInvalid
	}
	if err := rootOwned(DefaultConfigPath, false); err != nil {
		return err
	}
	manager := &NodeManager{directory: DefaultStateDirectory}
	if err := readJSON(DefaultConfigPath, &manager.config); err != nil {
		return err
	}
	directory := manager.workspaceDirectory(id)
	if err := rootOwned(directory, true); err != nil {
		return err
	}
	var spec workspaceSpec
	if err := readJSON(filepath.Join(directory, "spec"), &spec); err != nil {
		return err
	}
	if domain.InteractiveWorkspaceID(spec.Identity) != id {
		return ErrInvalid
	}
	account, err := manager.accountingAccount(spec.Identity)
	if err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(directory, "meter.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	journal, err := openJournal(filepath.Join(directory, "wal"))
	if err != nil {
		return err
	}
	previous, found, err := journal.Last()
	if err != nil {
		return err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	epoch, err := randomID(16)
	if err != nil {
		return err
	}
	now := time.Now()
	initial := domain.InteractiveUsageRecord{JobID: id, AllocationID: id, NodeID: spec.Identity.NodeID, Revision: 1, BootID: strings.TrimSpace(string(boot)), Epoch: epoch, Sequence: previous.Sequence + 1, IntervalStart: now.UTC(), IntervalEnd: now.UTC(), Phase: "storage"}
	if found {
		initial.IntervalStart = previous.IntervalEnd
		initial.Gap = true
		if initial.IntervalEnd.Before(initial.IntervalStart) {
			return errors.New("workspace clock regressed")
		}
	}
	quota, sampleErr := inspectWorkspaceQuota(account)
	if sampleErr != nil {
		fmt.Fprintf(os.Stderr, "workspace quota sample failed: %v\n", sampleErr)
		initial.Gap = true
		initial.WorkspaceBytes = previous.WorkspaceBytes
	} else {
		initial.WorkspaceBytes = quota.Used
	}
	if err := journal.Append(initial); err != nil {
		_ = manager.blockWorkspace(spec.Identity, true)
		return err
	}
	previous = initial
	lastTime := now
	valid := sampleErr == nil
	if err := manager.blockWorkspace(spec.Identity, !valid); err != nil {
		return err
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		now = time.Now()
		quota, sampleErr = inspectWorkspaceQuota(account)
		if sampleErr != nil && valid {
			fmt.Fprintf(os.Stderr, "workspace quota sample failed: %v\n", sampleErr)
		}
		elapsed := now.Sub(lastTime)
		record := previous
		record.Sequence++
		record.IntervalStart = previous.IntervalEnd
		record.IntervalEnd = now.UTC()
		record.Gap = sampleErr != nil || !valid || elapsed > 3*time.Second
		if !record.Gap {
			record.Counters.WorkspaceByteSeconds, err = record.Counters.WorkspaceByteSeconds.Integrate(previous.WorkspaceBytes, elapsed)
			if err != nil {
				return err
			}
		}
		if sampleErr == nil {
			record.WorkspaceBytes = quota.Used
		}
		if err := journal.Append(record); err != nil {
			_ = manager.blockWorkspace(spec.Identity, true)
			valid = false
			continue
		}
		previous, lastTime, valid = record, now, sampleErr == nil
		if err := manager.blockWorkspace(spec.Identity, !valid); err != nil {
			return err
		}
	}
}

func (manager *NodeManager) blockWorkspace(identity domain.InteractiveIdentity, blocked bool) error {
	entries, err := os.ReadDir(filepath.Join(manager.directory, "allocations"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		spec, err := manager.loadSpec(entry.Name())
		if err != nil {
			return err
		}
		if spec.Identity != identity {
			continue
		}
		path := filepath.Join(manager.allocationDirectory(spec.AllocationID), "storage-blocked")
		if blocked {
			if err := writeJSONAtomic(path, true, 0600); err != nil {
				return err
			}
			group := &workloadCgroup{path: filepath.Join("/sys/fs/cgroup/xirang.slice/xirang-interactive.slice", unitName(spec.AllocationID), "payload")}
			if err := group.Freeze(true); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		} else {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (manager *NodeManager) PendingWorkspaceUsage() ([]*xirangv1.WorkspaceUsage, error) {
	entries, err := os.ReadDir(filepath.Join(manager.directory, "workspaces"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	records := []*xirangv1.WorkspaceUsage{}
	failures := []error{}
	for _, entry := range entries {
		if !entry.IsDir() || !domain.ValidInteractiveID(entry.Name()) {
			continue
		}
		directory := manager.workspaceDirectory(entry.Name())
		var spec workspaceSpec
		if err := readJSON(filepath.Join(directory, "spec"), &spec); err != nil {
			failures = append(failures, err)
			continue
		}
		journal, err := openJournal(filepath.Join(directory, "wal"))
		if err != nil {
			failures = append(failures, err)
			continue
		}
		record, found, err := journal.nextAfterAck()
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if !found {
			continue
		}
		identity := spec.Identity
		records = append(records, &xirangv1.WorkspaceUsage{Identity: &xirangv1.ManagedUnixIdentity{Automatic: identity.Automatic, OwnerId: identity.OwnerID, NodeId: identity.NodeID, Username: identity.Username, Uid: identity.UID, Gid: identity.GID, Revision: identity.Revision}, Usage: UsageProto(record)})
	}
	return records, errors.Join(failures...)
}
func (manager *NodeManager) AcknowledgeWorkspaceUsage(message *xirangv1.InteractiveUsageCommitted) error {
	if message == nil || !domain.ValidInteractiveID(message.AllocationId) || !strings.HasPrefix(message.AllocationId, "iw_") {
		return ErrInvalid
	}
	journal, err := openJournal(filepath.Join(manager.workspaceDirectory(message.AllocationId), "wal"))
	if err != nil {
		return err
	}
	if err := journal.Acknowledge(message.Sequence); err != nil {
		return fmt.Errorf("workspace acknowledgement: %w", err)
	}
	return nil
}
