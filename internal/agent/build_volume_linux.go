package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
	"golang.org/x/sys/unix"
)

// Kept outside the exported tree. Neither a name nor a user-writable marker
// inside a share is sufficient to authorize the privileged file service.
const buildRegistry = "/var/lib/xirang-build-share"
const buildClaimAttr = "trusted.xirang.build"

func loadBuildClaim(registry string) (domain.BuildVolume, error) {
	var v domain.BuildVolume
	dir, err := openSharedDirectory("/", strings.TrimPrefix(registry, "/"))
	if err != nil {
		return v, err
	}
	defer dir.Close()
	var directoryStat unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &directoryStat); err != nil || directoryStat.Uid != 0 || directoryStat.Mode&0777 != 0700 {
		return v, errors.New("insecure Build registry")
	}
	fd, err := unix.Openat(int(dir.Fd()), "source.json", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return v, err
	}
	file := os.NewFile(uintptr(fd), "Build source registration")
	defer file.Close()
	var fileStat unix.Stat_t
	if err := unix.Fstat(fd, &fileStat); err != nil || fileStat.Uid != 0 || fileStat.Mode&unix.S_IFMT != unix.S_IFREG ||
		fileStat.Mode&0o022 != 0 || fileStat.Nlink != 1 || fileStat.Size > 4096 {
		return v, errors.New("insecure Build source registration")
	}
	body, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(body) > 4096 {
		return v, errors.New("invalid Build source registration")
	}
	err = json.Unmarshal(body, &v)
	return v, err
}

func verifyBuildSource(id, path string) error {
	v, err := loadBuildClaim(buildRegistry)
	if err != nil {
		return err
	}
	if id != domain.BuildSpaceID || id != v.SpaceID || path != v.SourcePath || !v.Source {
		return errors.New("shared Build source differs from registration")
	}
	if err := verifyBuildBacking(v); err != nil {
		return err
	}
	return ownerstorage.VerifyBuildRoot(v)
}

func verifyBuildBacking(v domain.BuildVolume) error {
	if v.LegacyOwnerID != "" {
		if err := ownerstorage.VerifyMount(domain.OwnerVolume{SpaceID: v.LegacyOwnerID, Generation: v.LegacyGeneration, Source: true}); err != nil {
			return err
		}
		from := filepath.Join(ownerstorage.MountPath(v.LegacyOwnerID), "Build")
		old, err := os.Lstat(from)
		if err != nil {
			return err
		}
		entry, err := os.Lstat(v.SourcePath)
		if err != nil || !os.SameFile(old, entry) {
			return errors.New("shared Build bind mount does not reference the original directory")
		}
		return nil
	}
	var value [128]byte
	n, err := unix.Lgetxattr(v.SourcePath, buildClaimAttr, value[:])
	if err != nil || string(value[:n]) != domain.BuildSpaceID {
		return errors.New("shared Build source identity is unavailable")
	}
	return nil
}

func prepareBuildVolume(ctx context.Context, v domain.BuildVolume, accounts []domain.ComputeAccount) error {
	return prepareBuildVolumeAt(ctx, buildRegistry, v, accounts)
}

func prepareBuildVolumeAt(ctx context.Context, registry string, v domain.BuildVolume, accounts []domain.ComputeAccount) error {
	if !v.Source || v.SpaceID != domain.BuildSpaceID || !safeMountPath(v.SourcePath) || filepath.Base(v.SourcePath) != "Build" {
		return errors.New("invalid Build volume")
	}
	if err := os.Mkdir(registry, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	reg, err := os.Lstat(registry)
	if err != nil || !reg.IsDir() || reg.Mode().Perm() != 0700 || reg.Sys().(*syscall.Stat_t).Uid != 0 {
		return errors.New("insecure Build registry")
	}
	lock, err := os.Open(registry)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	parent := filepath.Dir(v.SourcePath)
	for p := parent; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil || !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("shared Build source parent %s must be protected", p)
		}
		if p == "/" {
			break
		}
	}
	v.Ready = false
	existing, err := loadBuildClaim(registry)
	// The first successful claim selects the backing. Converting a personal
	// share to owner storage later must not redirect an existing Build tree.
	if err == nil && existing.LegacyOwnerID == "" {
		v.LegacyOwnerID, v.LegacyGeneration = "", ""
	}
	switch {
	case err == nil && existing != v:
		return errors.New("shared Build source registration conflicts with an existing volume")
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	}
	newClaim := errors.Is(err, os.ErrNotExist)
	if v.LegacyOwnerID != "" {
		owner := domain.OwnerVolume{SpaceID: v.LegacyOwnerID, Generation: v.LegacyGeneration, Source: true}
		if err := ownerstorage.VerifyMount(owner); err != nil {
			return err
		}
		old := filepath.Join(ownerstorage.MountPath(v.LegacyOwnerID), "Build")
		info, err := os.Lstat(old)
		switch {
		case newClaim && errors.Is(err, os.ErrNotExist):
			v.LegacyOwnerID, v.LegacyGeneration = "", ""
		case err != nil:
			return err
		case !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Sys().(*syscall.Stat_t).Gid != domain.BuildWriterGID:
			return errors.New("legacy Build directory has an unexpected identity")
		default:
			if err := ensureBuildBind(ctx, old, v.SourcePath); err != nil {
				return err
			}
		}
	}
	if _, err := os.Lstat(v.SourcePath); v.LegacyOwnerID == "" && errors.Is(err, os.ErrNotExist) && newClaim {
		// Publish the marked directory atomically; never adopt an existing tree.
		tmp, err := os.MkdirTemp(parent, ".xirang-build-")
		if err != nil {
			return err
		}
		defer os.Remove(tmp)
		if err := unix.Lsetxattr(tmp, buildClaimAttr, []byte(domain.BuildSpaceID), unix.XATTR_CREATE); err != nil {
			return err
		}
		if err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, v.SourcePath, unix.RENAME_NOREPLACE); err != nil {
			return err
		}
	}
	if err := verifyBuildBacking(v); err != nil {
		return err
	}
	dir, err := openSharedDirectory("/", strings.TrimPrefix(v.SourcePath, "/"))
	if err != nil {
		return err
	}
	defer dir.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
		return err
	}
	if st.Uid != 0 {
		return errors.New("unmanaged Build source owner")
	}
	if err := setCommonPermissions(int(dir.Fd()), st, accounts); err != nil {
		return err
	}
	if newClaim {
		body, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return writeMountConfiguration(filepath.Join(registry, "source.json"), body)
	}
	return nil
}

func ensureBuildBind(ctx context.Context, old, target string) error {
	name, err := exec.CommandContext(ctx, "/usr/bin/systemd-escape", "--path", "--suffix=mount", target).Output()
	if err != nil {
		return err
	}
	unit := strings.TrimSpace(string(name))
	anchor, err := exec.CommandContext(ctx, "/usr/bin/systemd-escape", "--path", "--suffix=mount", filepath.Dir(old)).Output()
	if err != nil {
		return err
	}
	dependency := strings.TrimSpace(string(anchor))
	contents := []byte(fmt.Sprintf("[Unit]\nDescription=XIRANG shared Build directory\nRequires=%s\nAfter=%s\n\n[Mount]\nWhat=%s\nWhere=%s\nType=none\nOptions=bind\n\n[Install]\nWantedBy=multi-user.target\n", dependency, dependency, old, target))
	config := filepath.Join("/etc/systemd/system", unit)
	existing, err := os.ReadFile(config)
	configured := err == nil
	if configured && string(existing) != string(contents) {
		return errors.New("existing Build mount unit belongs to another configuration")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	source, err := os.Stat(old)
	if err != nil {
		return err
	}
	entry, err := os.Lstat(target)
	if err == nil && !configured {
		return errors.New("shared Build mount target already exists; refusing to cover or adopt it")
	}
	if err == nil && configured && os.SameFile(source, entry) {
		// Recover an interrupted enable even if the mount is already live.
		return enableBuildBind(ctx, unit, config)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, present, err := readSystemMount(target); err != nil || present {
		return errors.New("shared Build mount target is occupied")
	}
	if !configured {
		// Avoid replacing existing operator units, including units in /run
		// and units generated from /etc/fstab.
		out, err := exec.CommandContext(ctx, "/usr/bin/systemctl", "show", "--value", "-p", "LoadState", unit).Output()
		if err != nil || strings.TrimSpace(string(out)) != "not-found" {
			return errors.New("shared Build mount unit is already configured")
		}
		tmp, err := os.CreateTemp("/etc/systemd/system", ".xirang-build-")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.Write(contents)
		if err == nil {
			err = tmp.Chmod(0644)
		}
		if err == nil {
			err = tmp.Sync()
		}
		closeErr := tmp.Close()
		if err != nil || closeErr != nil {
			return errors.Join(err, closeErr)
		}
		if err := os.Link(tmp.Name(), config); err != nil {
			return err
		}
	}
	if err := os.Mkdir(target, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	dir, err := openSharedDirectory("/", strings.TrimPrefix(target, "/"))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := requireEmptyMountDirectory(dir); err != nil {
		return err
	}
	if err := runMountCommand("systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := enableBuildBind(ctx, unit, config); err != nil {
		return err
	}
	return runMountCommand("systemctl", "start", unit)
}

func enableBuildBind(ctx context.Context, unit, config string) error {
	link := filepath.Join("/etc/systemd/system/multi-user.target.wants", unit)
	if resolved, err := filepath.EvalSymlinks(link); err == nil && resolved == config {
		return nil
	}
	out, err := exec.CommandContext(ctx, "/usr/bin/systemctl", "enable", unit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("enable Build mount: %w: %s", err, out)
	}
	return nil
}
