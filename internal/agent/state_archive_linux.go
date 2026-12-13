package agent

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
)

// Restrict the daemon's writable sandbox exception to this generation's
// dedicated directory. Existing exceptions stay valid for cold reads.
func PrepareStateArchive(spaceID, generation string) error {
	account, err := user.Lookup("xirang")
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		return err
	}
	path, err := ownerstorage.PrepareArchiveRoot(domain.OwnerVolume{SpaceID: spaceID, Generation: generation, Source: true}, uid)
	if err != nil {
		return err
	}
	if _, err = os.Stat("/run/systemd/system"); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	dir := "/etc/systemd/system/xirangd.service.d"
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
		return errors.New("unsafe controller systemd drop-in directory")
	}
	target := filepath.Join(dir, "70-state-archive-"+spaceID+"-"+generation+".conf")
	body := []byte("[Service]\nReadWritePaths=-" + path + "\n")
	if info, err := os.Lstat(target); err == nil {
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
			return errors.New("unsafe archive write-path override")
		}
		previous, err := os.ReadFile(target)
		if err != nil {
			return err
		}
		if !bytes.Equal(previous, body) {
			return errors.New("conflicting archive write-path override")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.CreateTemp(dir, ".xirang-archive-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(body); err == nil {
		err = f.Chmod(0644)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Link(f.Name(), target); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("reload archive write-path override: %w: %s", err, out)
	}
	return nil
}
