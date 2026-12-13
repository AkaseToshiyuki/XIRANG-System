package safefile

import (
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"path/filepath"
)

// RemoveOwnedDirectory removes a single tree beneath a trusted parent. The
// caller has established the identity and quiescence of its owner. Do not
// traverse links or mount boundaries, including bind mounts on the same device.
func RemoveOwnedDirectory(parent, name string, uid uint32) error {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return unix.EINVAL
	}
	fd, err := unix.Open(parent, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_RDONLY, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Uid != 0 || st.Mode&0022 != 0 {
		return fmt.Errorf("untrusted cleanup parent %s", parent)
	}
	return removeDirectoryAt(fd, name, &uid)
}

func removeDirectoryAt(parent int, name string, uid *uint32) error {
	fd, err := unix.Openat2(parent, name, &unix.OpenHow{
		Flags:   unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_RDONLY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH,
	})
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), name)
	defer dir.Close()
	if uid != nil {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Uid != *uid {
			return fmt.Errorf("unexpected directory owner %s", name)
		}
	}
	for {
		items, err := dir.ReadDir(128)
		for _, e := range items {
			if e.IsDir() {
				if err := removeDirectoryAt(fd, e.Name(), nil); err != nil {
					return err
				}
			} else if err := unix.Unlinkat(fd, e.Name(), 0); err != nil && !errors.Is(err, unix.ENOENT) {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	return unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
}
