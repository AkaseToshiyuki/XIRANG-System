package agent

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

// Only a locally claimed Build directory may become an identity-preserving
// export. Never grant root, anonymous write access, or a wildcard client.
func syncBuildExportClients(id, root string, clients []string) error {
	if id != domain.BuildSpaceID || !safeMountPath(root) || filepath.Base(root) != "Build" {
		return errors.New("invalid Build export identity")
	}
	if err := verifyBuildSource(id, root); err != nil {
		return err
	}
	if err := CheckSharedExportTools(); err != nil {
		return err
	}
	if err := checkNFSServerThreads("/proc/fs/nfsd/threads"); err != nil {
		return err
	}
	_, mounted, err := readHostMount(root)
	if err != nil {
		return err
	}
	dir := "/etc/exports.d"
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
		return errors.New("untrusted NFS export configuration directory")
	}
	lock, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	config := filepath.Join(dir, "xirang-build.exports")
	switch info, err = os.Lstat(config); {
	case errors.Is(err, os.ErrNotExist):
		if err = verifyOwnerExport(root); !errors.Is(err, os.ErrNotExist) {
			return errors.New("shared Build path already has an unmanaged or unreadable NFS export")
		}
		hash := sha256.Sum256([]byte("xirang-build-export:" + root))
		options := fmt.Sprintf("rw,sync,secure,root_squash,subtree_check,anonuid=65534,anongid=65534,fsid=%x-%x-%x-%x-%x", hash[:4], hash[4:6], hash[6:8], hash[8:10], hash[10:16])
		if mounted {
			options += ",mountpoint"
		}
		cfg := ownerExportConfig{options: options}
		if err := writeMountConfiguration(config, cfg.render(root, id, nil)); err != nil {
			return err
		}
	case err != nil:
		return err
	case !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0:
		return errors.New("untrusted Build export configuration")
	}
	return reconcileScopedExport(config, ownerExportTable, root, id, mounted, clients, runMountCommand)
}
