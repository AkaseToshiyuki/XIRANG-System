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

// The source registry is checked by the publishing Agent. Clients must observe
// an exact NFS mount for the managed fstab entry, including its selected host.
func VerifyBuildRoot(v domain.BuildVolume) error {
	path := v.LocalPath()
	if v.SpaceID != domain.BuildSpaceID || !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) != "Build" {
		return errors.New("invalid shared Build identity")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || st.Uid != 0 || st.Gid != domain.BuildWriterGID || info.Mode().Perm() != 0775 || info.Mode()&os.ModeSetgid == 0 {
		return errors.New("shared Build directory permissions are unavailable")
	}
	if v.Source {
		return nil
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return err
	}
	if fs.Type != unix.NFS_SUPER_MAGIC {
		return errors.New("shared Build NFS mount unavailable")
	}
	config, err := os.ReadFile("/etc/fstab")
	if err != nil {
		return err
	}
	var expected string
	for _, line := range strings.Split(string(config), "\n") {
		entry, mark, ok := strings.Cut(line, "#")
		f := strings.Fields(entry)
		if len(f) < 2 || f[1] != path {
			continue
		}
		if !ok || len(f) != 6 || strings.TrimSpace(mark) != "xirang:"+v.SpaceID || expected != "" || (f[2] != "nfs" && f[2] != "nfs4") || !strings.HasSuffix(f[0], ":"+v.SourcePath) {
			return errors.New("shared Build fstab identity differs")
		}
		expected = f[0]
	}
	var stat unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC, unix.STATX_MNT_ID, &stat); err != nil {
		return err
	}
	table, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(table), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		l, r := strings.Fields(left), strings.Fields(right)
		if ok && len(l) >= 6 && len(r) >= 2 && l[0] == fmt.Sprint(stat.Mnt_id) && l[4] == path && (r[0] == "nfs" || r[0] == "nfs4") && r[1] == expected && expected != "" {
			return nil
		}
	}
	return errors.New("shared Build mount source differs from registration")
}
