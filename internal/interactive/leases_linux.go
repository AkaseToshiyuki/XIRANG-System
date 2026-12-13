package interactive

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

// All Agent instances and supervisors serialize admission against durable local
// leases. A controller reservation alone cannot protect against command replay
// from a second process or an unfinished resource change after a crash.
func (manager *NodeManager) lockResources() (func(), error) {
	file, err := os.OpenFile(filepath.Join(manager.directory, "resources.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		file.Close()
		return nil, err
	}
	return func() { _ = unix.Flock(int(file.Fd()), unix.LOCK_UN); _ = file.Close() }, nil
}

func conflictingLeases(left, right Spec) bool {
	if left.Identity.UID == right.Identity.UID && (left.Identity != right.Identity || left.Resources.EphemeralStorageBytes != right.Resources.EphemeralStorageBytes) {
		return true
	}
	for _, cpu := range left.CPUs {
		if slices.Contains(right.CPUs, cpu) {
			return true
		}
	}
	for _, a := range left.GPUs {
		for _, b := range right.GPUs {
			if a.UUID == b.UUID || a.Minor == b.Minor {
				return true
			}
		}
	}
	return false
}

// Caller holds resources.lock. Only a durable final empty receipt releases a
// local lease; expiry, a missing unit, and a stopped supervisor do not.
func (manager *NodeManager) verifyLocalLease(wanted Spec) error {
	entries, err := os.ReadDir(filepath.Join(manager.directory, "allocations"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !domain.ValidInteractiveID(entry.Name()) || entry.Name() == wanted.AllocationID {
			continue
		}
		other, err := manager.loadSpec(entry.Name())
		if err != nil {
			return fmt.Errorf("cannot verify local allocation %s: %w", entry.Name(), err)
		}
		journal, err := openJournal(filepath.Join(manager.allocationDirectory(entry.Name()), "wal"))
		if err != nil {
			return err
		}
		last, found, err := journal.Last()
		if err != nil {
			return err
		}
		if found && last.Final && last.EmptyVerified {
			continue
		}
		if conflictingLeases(wanted, other) {
			return ErrConflict
		}
		var pending resizeIntent
		if err := readJSON(filepath.Join(manager.allocationDirectory(entry.Name()), "resize"), &pending); err == nil {
			if pending.Before.Validate() != nil || pending.Target.Validate() != nil || pending.Target.AllocationID != other.AllocationID || pending.Before.AllocationID != other.AllocationID {
				return ErrInvalid
			}
			if conflictingLeases(wanted, pending.Before) || conflictingLeases(wanted, pending.Target) {
				return ErrConflict
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
