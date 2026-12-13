package safefile

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// RenameNewAt moves one entry between already-open parents without claiming a
// pre-existing destination. Both names must be single path components.
func RenameNewAt(src int, old string, dst int, name string) error {
	for _, leaf := range []string{old, name} {
		if leaf == "" || leaf == "." || leaf == ".." || filepath.Base(leaf) != leaf || leaf == "/" {
			return unix.EINVAL
		}
	}
	err := unix.Renameat2(src, old, dst, name, unix.RENAME_NOREPLACE)
	if !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EOPNOTSUPP) {
		return err
	}
	// The Linux NFS client rejects the flag even when the target is absent.
	// EINVAL on a local filesystem can indicate an invalid directory move.
	var mount unix.Statfs_t
	if statErr := unix.Fstatfs(src, &mount); statErr != nil || mount.Type != unix.NFS_SUPER_MAGIC {
		return err
	}
	return renameNewNFS(src, old, dst, name)
}

func statEntry(parent int, name string) (unix.Stat_t, error) {
	var info unix.Stat_t
	err := unix.Fstatat(parent, name, &info, unix.AT_SYMLINK_NOFOLLOW)
	return info, err
}

func sameEntry(parent int, name string, expected unix.Stat_t) bool {
	info, err := statEntry(parent, name)
	return err == nil && info.Dev == expected.Dev && info.Ino == expected.Ino
}

func renameNewNFS(src int, old string, dst int, name string) error {
	info, err := statEntry(src, old)
	if err != nil {
		return err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFDIR {
		// LINK at the server publishes complete content and rejects any name
		// collision. A disconnected client may leave both links to one inode.
		if err := unix.Linkat(src, old, dst, name, 0); err != nil {
			return err
		}
		if !sameEntry(src, old, info) || !sameEntry(dst, name, info) {
			return unix.ESTALE
		}
		if err := unix.Unlinkat(src, old, 0); err != nil {
			return fmt.Errorf("destination linked but source removal failed: %w", err)
		}
		return nil
	}

	// Directories cannot be hard-linked. MKDIR exclusively reserves the name.
	// Ordinary RENAME can replace that empty reservation without merging trees.
	if err := unix.Mkdirat(dst, name, 0); err != nil {
		return err
	}
	reservation, err := statEntry(dst, name)
	if err != nil {
		return err
	}
	if reservation.Mode&unix.S_IFMT != unix.S_IFDIR || reservation.Mode&0777 != 0 {
		return unix.ESTALE
	}
	if err := unix.Renameat(src, old, dst, name); err != nil {
		// Never recursively clean a target. On ambiguous NFS errors it may
		// already contain the completed move.
		if sameEntry(dst, name, reservation) {
			return errors.Join(err, unix.Unlinkat(dst, name, unix.AT_REMOVEDIR))
		}
		return err
	}
	return nil
}
