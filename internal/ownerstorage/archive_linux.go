package ownerstorage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

const archiveGuard = ".xirang-state-archive"

func archiveBase(volume domain.OwnerVolume) string {
	return filepath.Join(MountPath(volume.SpaceID), archiveGuard, volume.Generation)
}

// Pin the mounted root before examining the marker. An unmount or replacement
// between verification and open must not redirect writes to the system disk.
func pinArchiveVolume(volume domain.OwnerVolume) (*os.File, error) {
	if !volume.Source || !domain.ValidInteractiveID(volume.SpaceID) || !ValidGeneration(volume.Generation) {
		return nil, errors.New("invalid local archive source")
	}
	path := MountPath(volume.SpaceID)
	fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	root := os.NewFile(uintptr(fd), path)
	err = VerifyMount(volume)
	if err == nil {
		var a, b unix.Statx_t
		err = unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID|unix.STATX_INO, &a)
		if err == nil {
			err = unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID|unix.STATX_INO, &b)
		}
		if err == nil && (a.Mask&unix.STATX_MNT_ID == 0 || b.Mask&unix.STATX_MNT_ID == 0 || a.Mnt_id != b.Mnt_id || a.Ino != b.Ino) {
			err = errors.New("archive source mount changed")
		}
	}
	if err != nil {
		root.Close()
		return nil, err
	}
	return root, nil
}

func archiveChild(parent *os.File, name string, uid int, mode uint32, create bool, pathOnly bool) (*os.File, error) {
	pfd := int(parent.Fd())
	created := false
	if create {
		err := unix.Mkdirat(pfd, name, mode)
		switch {
		case err == nil:
			created = true
		case errors.Is(err, unix.EEXIST):
		default:
			return nil, err
		}
	}
	flags := unix.O_RDONLY
	if pathOnly {
		flags = unix.O_PATH
	}
	fd, err := unix.Openat(pfd, name, flags|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	child := os.NewFile(uintptr(fd), filepath.Join(parent.Name(), name))
	if created {
		if uid != os.Geteuid() {
			err = unix.Fchown(fd, uid, -1)
		}
		if err == nil {
			err = unix.Fchmod(fd, mode)
		}
		if err == nil {
			err = unix.Fsync(fd)
		}
		if err == nil {
			// A traversal-only descriptor can still be reopened for parent fsync
			// by the provisioning process that had permission to create here.
			parentDir, e := unix.Openat(pfd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if e == nil {
				e = unix.Fsync(parentDir)
				unix.Close(parentDir)
			}
			err = e
		}
	}
	var st unix.Stat_t
	if err == nil {
		err = unix.Fstat(fd, &st)
	}
	if err == nil && (int(st.Uid) != uid || st.Mode&07777 != mode) {
		err = fmt.Errorf("unsafe owner or permissions on archive directory %s", child.Name())
	}
	if err != nil {
		child.Close()
		return nil, err
	}
	return child, nil
}

// PrepareArchiveRoot creates only the generation-specific application directory.
// The shared tree remains root-owned and unlistable to compute accounts.
func PrepareArchiveRoot(volume domain.OwnerVolume, uid int) (string, error) {
	if os.Geteuid() != 0 || uid <= 0 {
		return "", errors.New("archive provisioning requires root and an unprivileged controller owner")
	}
	root, err := pinArchiveVolume(volume)
	if err != nil {
		return "", err
	}
	defer root.Close()
	guard, err := archiveChild(root, archiveGuard, 0, 0711, true, false)
	if err != nil {
		return "", err
	}
	defer guard.Close()
	dir, err := archiveChild(guard, volume.Generation, uid, 0700, true, false)
	if err != nil {
		return "", err
	}
	return archiveBase(volume), dir.Close()
}

// ArchiveDirectory returns an open descriptor and stable path for a private
// directory on the same local native owner volume. No symlinks are followed.
func ArchiveDirectory(volume domain.OwnerVolume, relative string, create bool) (string, *os.File, error) {
	if !(domain.StateArchivePolicy{LimitBytes: domain.DefaultStateLimit, SpaceID: volume.SpaceID, Directory: relative}).Valid() {
		return "", nil, errors.New("invalid archive path")
	}
	root, err := pinArchiveVolume(volume)
	if err != nil {
		return "", nil, err
	}
	defer root.Close()
	guard, err := archiveChild(root, archiveGuard, 0, 0711, false, true)
	if err != nil {
		return "", nil, err
	}
	defer guard.Close()
	uid := os.Geteuid()
	dir, err := archiveChild(guard, volume.Generation, uid, 0700, false, false)
	if err != nil {
		return "", nil, err
	}
	if relative != "" {
		for _, part := range strings.Split(relative, "/") {
			child, e := archiveChild(dir, part, uid, 0700, create, false)
			dir.Close()
			if e != nil {
				return "", nil, e
			}
			dir = child
		}
	}
	var fs unix.Statfs_t
	err = unix.Fstatfs(int(dir.Fd()), &fs)
	if err == nil && fs.Flags&unix.ST_RDONLY != 0 {
		err = syscall.EROFS
	}
	if err != nil {
		dir.Close()
		return "", nil, err
	}
	return dir.Name(), dir, nil
}
