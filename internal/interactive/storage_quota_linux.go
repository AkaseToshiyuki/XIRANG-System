package interactive

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Linux UAPI: linux/fs.h, linux/quota.h and linux/dqblk_xfs.h. These structures
// and ioctl encodings are shared by the supported Linux amd64/arm64 targets.
const (
	fsGetXAttr       = 0x801c581f
	fsSetXAttr       = 0x401c5820
	projectInherit   = 0x00000200
	getProjectQuota  = (0x800007 << 8) | 2
	setProjectQuota  = (0x800008 << 8) | 2
	getQuotaState    = (((int('X') << 8) + 5) << 8) | 2
	projectAccounted = 1 << 4
	projectEnforced  = 1 << 5
	loopBlockMajor   = 7 // linux/major.h, LOOP_MAJOR
)

type projectAttributes struct {
	Flags, ExtentSize, Extents, ProjectID, CowExtentSize uint32
	Padding                                              [8]byte
}

type projectQuota struct {
	Hard, Soft, Used, InodeHard, InodeSoft, Inodes, BlockTime, InodeTime uint64
	Valid                                                                uint32
	Padding                                                              [4]byte
}

func projectAttributesAt(fd int, value *projectAttributes, set bool) error {
	command := uintptr(fsGetXAttr)
	if set {
		command = fsSetXAttr
	}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), command, uintptr(unsafe.Pointer(value)))
	runtime.KeepAlive(value)
	if errno != 0 {
		return errno
	}
	return nil
}

func projectQuotaCall(fd, command int, project uint32, value unsafe.Pointer) error {
	_, _, errno := unix.Syscall6(unix.SYS_QUOTACTL_FD, uintptr(fd), uintptr(command), uintptr(project), uintptr(value), 0, 0)
	runtime.KeepAlive(value)
	if errno != 0 {
		return errno
	}
	return nil
}

func readProjectQuota(fd int, project uint32) (projectQuota, error) {
	var value projectQuota
	err := projectQuotaCall(fd, getProjectQuota, project, unsafe.Pointer(&value))
	// XFS returns ENOENT for a project which has never been allocated.
	if errors.Is(err, unix.ENOENT) {
		err = nil
	}
	return value, err
}

var errNoProjectQuota = errors.New("project quota enforcement is unavailable on this filesystem")

func projectQuotaAvailable(fd int) error {
	var filesystem unix.Statfs_t
	if err := unix.Fstatfs(fd, &filesystem); err != nil {
		return err
	}
	if filesystem.Type != unix.EXT4_SUPER_MAGIC && filesystem.Type != unix.XFS_SUPER_MAGIC {
		return errNoProjectQuota
	}
	// Q_XGETQSTAT uses the generic quotactl get_state adapter on both filesystems.
	// qs_flags is a native uint16 at offset 2. Reserve more than the UAPI struct
	// size; only the accounting/enforcement bits are consumed here.
	var state [256]byte
	if err := projectQuotaCall(fd, getQuotaState, 0, unsafe.Pointer(&state[0])); err != nil {
		return fmt.Errorf("cannot inspect project quota enforcement: %w", err)
	}
	flags := binary.NativeEndian.Uint16(state[2:4])
	if flags&(projectAccounted|projectEnforced) != projectAccounted|projectEnforced {
		return errNoProjectQuota
	}
	return nil
}

func openWorkspaceQuota(account Account) (*os.File, error) {
	if account.StorageProjectID == 0 {
		return nil, errors.New("account has no managed storage project")
	}
	fd, err := unix.Open(account.WorkDirectory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "workspace quota")
	fail := func(err error) (*os.File, error) { file.Close(); return nil, err }
	if err := projectQuotaAvailable(fd); err != nil {
		return fail(err)
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return fail(err)
	}
	if stat.Uid != account.Identity.UID || stat.Mode&0077 != 0 {
		return fail(errors.New("workspace ownership changed"))
	}
	var attr projectAttributes
	if err := projectAttributesAt(fd, &attr, false); err != nil {
		return fail(err)
	}
	if attr.ProjectID != account.StorageProjectID || attr.Flags&projectInherit == 0 {
		return fail(errors.New("workspace project quota identity changed"))
	}
	return file, nil
}
func inspectWorkspaceQuota(account Account) (projectQuota, error) {
	directory, err := openWorkspaceQuota(account)
	if err != nil {
		return projectQuota{}, err
	}
	defer directory.Close()
	return readProjectQuota(int(directory.Fd()), account.StorageProjectID)
}
func applyWorkspaceQuota(account Account, limit uint64) error {
	if limit == 0 || limit%1024 != 0 {
		return errors.New("storage limit must be a positive multiple of 1024 bytes")
	}
	directory, err := openWorkspaceQuota(account)
	if err != nil {
		return err
	}
	defer directory.Close()
	current, err := readProjectQuota(int(directory.Fd()), account.StorageProjectID)
	if err != nil {
		return err
	}
	if current.Used > limit {
		return errors.New("workspace allocation exceeds requested lower quota")
	}
	value := projectQuota{Hard: limit / 1024, Soft: limit / 1024, Valid: 1}
	if err := projectQuotaCall(int(directory.Fd()), setProjectQuota, account.StorageProjectID, unsafe.Pointer(&value)); err != nil {
		return err
	}
	current, err = readProjectQuota(int(directory.Fd()), account.StorageProjectID)
	if err != nil {
		return err
	}
	if current.Hard != limit/1024 || current.Soft != limit/1024 {
		return errors.New("workspace quota did not apply")
	}
	return nil
}

// ProvisionWorkspace only tags an empty, administrator-selected dedicated
// home. It never recursively changes an existing scientific directory.
func ProvisionWorkspace(username string, limit uint64) error {
	if os.Geteuid() != 0 {
		return errors.New("workspace provisioning requires root")
	}
	if err := rootOwned(DefaultConfigPath, false); err != nil {
		return err
	}
	var config NodeConfig
	if err := readJSON(DefaultConfigPath, &config); err != nil {
		return err
	}
	var account Account
	for _, a := range config.Accounts {
		if a.Identity.Username == username {
			account = a
		}
	}
	if account.Identity.Validate() != nil || account.StorageProjectID == 0 {
		return ErrInvalid
	}
	if err := tagWorkspace(account); err != nil {
		return err
	}
	return applyWorkspaceQuota(account, limit)
}

func tagWorkspace(account Account) error {
	if err := rootOwned(filepath.Dir(account.WorkDirectory), true); err != nil {
		return err
	}
	fd, err := unix.Open(account.WorkDirectory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := projectQuotaAvailable(fd); err != nil {
		return err
	}
	var attr projectAttributes
	if err := projectAttributesAt(fd, &attr, false); err != nil {
		return err
	}
	if attr.ProjectID == account.StorageProjectID && attr.Flags&projectInherit != 0 {
		return nil
	}
	if attr.ProjectID != 0 {
		return errors.New("workspace already belongs to another project")
	}
	quota, err := readProjectQuota(fd, account.StorageProjectID)
	if err != nil {
		return err
	}
	if quota.Used != 0 || quota.Inodes != 0 || quota.Hard != 0 {
		return errors.New("storage project ID is already used")
	}
	entries, err := os.ReadDir(account.WorkDirectory)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("only empty dedicated workspaces may be provisioned")
	}
	attr.ProjectID = account.StorageProjectID
	attr.Flags |= projectInherit
	return projectAttributesAt(fd, &attr, true)
}
