package agent

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"unsafe"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
	"github.com/xirang-grid/xirang/internal/safefile"
	"golang.org/x/sys/unix"
)

// Both trees must belong to the same quota project on the same filesystem.
// Tagging an existing scientific tree is an offline maintenance operation.
func verifyOwnerProject(volume domain.OwnerVolume, root *os.File) error {
	record, err := readSharedQuotaRecord(quotaRegistry, volume.SpaceID)
	if err != nil {
		return err
	}
	old, err := openSharedDirectory(volume.LegacySourcePath, "")
	if err != nil {
		return err
	}
	defer old.Close()
	var original, current unix.Stat_t
	if err := unix.Fstat(int(old.Fd()), &original); err != nil {
		return err
	}
	if err := unix.Fstat(int(root.Fd()), &current); err != nil {
		return err
	}
	fsID, err := quotaFilesystemID(int(old.Fd()))
	if err != nil {
		return err
	}
	if original.Dev != current.Dev || !record.Complete || !recordMatchesRoot(record, volume.LegacySourcePath, original, fsID) {
		return errors.New("owner volume differs from registered shared filesystem")
	}
	var attr projectAttributes
	if err := projectAttributesAt(int(root.Fd()), &attr, false); err != nil {
		return err
	}
	if attr.ProjectID != record.ProjectID || attr.Flags&projectInherit == 0 {
		return errors.New("owner volume does not inherit the shared-space project")
	}
	return requireOwnerQuotaState(int(root.Fd()))
}

func requireOwnerQuotaState(fd int) error {
	var state [256]byte
	if err := projectQuotaCall(fd, getQuotaState, 0, unsafe.Pointer(&state[0])); err != nil {
		return fmt.Errorf("read filesystem quota enforcement: %w", err)
	}
	const enforced = projectAccounted | projectEnforced | 1 | 2
	if binary.NativeEndian.Uint16(state[2:4])&enforced != enforced {
		return errors.New("user and project quota enforcement required")
	}
	return nil
}

func setOwnerQuota(fd int, uid uint32, limit int64) error {
	if limit < 0 || limit > 0 && limit < 1024 {
		return errors.New("insufficient per-volume storage budget")
	}
	const userGet = 0x800007 << 8
	const userSet = 0x800008 << 8
	want := uint64(limit) / 1024
	var current projectQuota
	err := projectQuotaCall(fd, userGet, uid, unsafe.Pointer(&current))
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	if current.Hard == want && current.Soft == want {
		return nil
	}
	value := projectQuota{Hard: want, Soft: want, Valid: 1}
	if err := projectQuotaCall(fd, userSet, uid, unsafe.Pointer(&value)); err != nil {
		return err
	}
	if err := projectQuotaCall(fd, userGet, uid, unsafe.Pointer(&current)); err != nil {
		return err
	}
	if current.Hard != want || current.Soft != want {
		return errors.New("owner quota did not apply")
	}
	return nil
}

func provisionOwnerDataAt(root *os.File, account domain.ComputeAccount, applyQuota func() error) error {
	i := account.Identity
	if !domain.ValidInteractiveID(i.OwnerID) || i.UID <= domain.ComputeGID || i.UID > domain.MaxComputeUID || i.GID != domain.ComputeGID {
		return errors.New("invalid owner identity")
	}
	rootFD := int(root.Fd())
	base := procDirectoryPath(rootFD) + "/."
	guard := filepath.Join(base, i.OwnerID)
	claim := i.OwnerID + " " + strconv.FormatUint(uint64(i.UID), 10) + "\n"
	purge := account.Status == domain.UserStatusRetired && account.CanRemove && account.PurgeRetiredData
	quarantine := ".purge-" + i.OwnerID + "-" + strconv.FormatUint(uint64(i.UID), 10)
	if purge {
		if err := safefile.RemoveOwnedDirectory(base, quarantine, 0); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(guard); errors.Is(err, os.ErrNotExist) {
		if account.Status != domain.UserStatusActive {
			return nil
		}
		tmp, err := os.MkdirTemp(base, ".new-owner-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if err := os.WriteFile(filepath.Join(tmp, "identity"), []byte(claim), 0600); err != nil {
			return err
		}
		data := filepath.Join(tmp, "data")
		if err := os.Mkdir(data, 0700); err != nil {
			return err
		}
		if err := os.Chown(data, int(i.UID), int(i.GID)); err != nil {
			return err
		}
		if err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, guard, unix.RENAME_NOREPLACE); err != nil && !errors.Is(err, unix.EEXIST) {
			return err
		}
	} else if err != nil {
		return err
	}
	fd, err := openSharedAt(rootFD, i.OwnerID, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), guard)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if st.Uid != 0 || st.Mode&0022 != 0 {
		return errors.New("unsafe owner guard")
	}
	raw, err := os.ReadFile(filepath.Join(guard, "identity"))
	if err != nil {
		return err
	}
	if string(raw) != claim {
		return errors.New("owner identity record differs")
	}
	if account.Status != domain.UserStatusActive || account.StorageLimitBytes < 0 {
		err := unix.Fremovexattr(int(f.Fd()), sharedAccessACL)
		if err != nil && !errors.Is(err, unix.ENODATA) {
			return err
		}
		if err := unix.Fchmod(int(f.Fd()), 0700); err != nil {
			return err
		}
		if !purge {
			return nil
		}
		if err := setOwnerQuota(rootFD, i.UID, 0); err != nil {
			return err
		}
		if err := unix.Renameat2(rootFD, i.OwnerID, rootFD, quarantine, unix.RENAME_NOREPLACE); err != nil {
			return err
		}
		return safefile.RemoveOwnedDirectory(base, quarantine, 0)
	}
	if err := applyQuota(); err != nil {
		return fmt.Errorf("owner quota: %w", err)
	}
	actual, err := readSharedACL(int(f.Fd()))
	if err != nil {
		return err
	}
	acl := ownerGuardACL(i.UID)
	if !bytes.Equal(actual, acl) {
		if err := unix.Fsetxattr(int(f.Fd()), sharedAccessACL, acl, 0); err != nil {
			return err
		}
	}
	return verifyOwnerGuard(filepath.Join(guard, "data"), i.UID)
}

// Build is shared by every compute UID. Setgid and the default ACL give new
// files the writer group and normal read access even in a shell with umask 077.
func provisionBuildDirectory(volume domain.OwnerVolume, accounts []domain.ComputeAccount) error {
	return provisionCommonDirectory(volume, accounts, "Build")
}

func provisionCommonDirectory(volume domain.OwnerVolume, accounts []domain.ComputeAccount, name string) error {
	if err := ownerstorage.VerifyMount(volume); err != nil {
		return err
	}
	base := ownerstorage.MountPath(volume.SpaceID)
	root, err := openSharedDirectory(base, "")
	if err != nil {
		return err
	}
	defer root.Close()
	if err := unix.Mkdirat(int(root.Fd()), name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	dir, err := openSharedDirectory(base, name)
	if err != nil {
		return err
	}
	defer dir.Close()
	fd := int(dir.Fd())
	var st, parent unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if err := unix.Fstat(int(root.Fd()), &parent); err != nil {
		return err
	}
	if st.Uid != 0 || st.Dev != parent.Dev {
		return errors.New("shared Build has a different owner or filesystem")
	}
	return setCommonPermissions(fd, st, accounts)
}

func setCommonPermissions(fd int, st unix.Stat_t, accounts []domain.ComputeAccount) error {
	if st.Gid != domain.BuildWriterGID {
		if err := unix.Fchown(fd, -1, int(domain.BuildWriterGID)); err != nil {
			return err
		}
	}
	if st.Mode&07777 != 02775 || st.Gid != domain.BuildWriterGID {
		if err := unix.Fchmod(fd, 02775); err != nil {
			return err
		}
	}
	// Some NFS servers resolve supplementary groups locally. Include the
	// authoritative cluster UIDs as well, including on storage-only sources.
	admins := make([]uint32, 0)
	for _, a := range accounts {
		if a.BuildAdmin && a.Status == domain.UserStatusActive {
			if !a.Identity.Automatic || a.Identity.UID <= domain.ComputeGID || a.Identity.UID > domain.MaxComputeUID {
				return errors.New("invalid Build writer")
			}
			admins = append(admins, a.Identity.UID)
		}
	}
	slices.Sort(admins)
	entries := []sharedACLEntry{{aclUserObject, 7, aclNoID}}
	for _, uid := range slices.Compact(admins) {
		entries = append(entries, sharedACLEntry{aclUser, 7, uid})
	}
	entries = append(entries, sharedACLEntry{aclGroupObject, 7, aclNoID}, sharedACLEntry{aclMask, 7, aclNoID}, sharedACLEntry{aclOther, 5, aclNoID})
	acl := encodeSharedACL(entries)
	for _, key := range []string{sharedAccessACL, "system.posix_acl_default"} {
		current := make([]byte, 65536)
		n, err := unix.Fgetxattr(fd, key, current)
		if err != nil && !errors.Is(err, unix.ENODATA) {
			return err
		}
		if err == nil && bytes.Equal(current[:n], acl) {
			continue
		}
		if err := unix.Fsetxattr(fd, key, acl, 0); err != nil {
			return err
		}
	}
	return nil
}
