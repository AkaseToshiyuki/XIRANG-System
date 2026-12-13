package interactive

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/safefile"
	"golang.org/x/sys/unix"
)

func automaticAccount(directory string, i domain.InteractiveIdentity) (Account, error) {
	if i.Validate() != nil || !i.Automatic || !i.Enabled || !strings.HasPrefix(i.Username, "XIRANG-") || len(i.Username) > 32 ||
		i.GID != domain.ComputeGID || i.UID <= i.GID || i.UID > domain.MaxComputeUID || i.Revision == 0 {
		return Account{}, ErrInvalid
	}
	account := Account{Identity: i, Shell: "/bin/bash", WorkDirectory: filepath.Join(directory, "homes", i.OwnerID)}
	var project uint32
	err := readJSON(filepath.Join(directory, "accounts", i.OwnerID+".project"), &project)
	if err == nil {
		if project != i.UID {
			return Account{}, ErrConflict
		}
		account.StorageProjectID = project
	} else if !errors.Is(err, os.ErrNotExist) {
		return Account{}, err
	}
	return account, nil
}

func ensureRootDirectory(path string, mode os.FileMode) error {
	if err := rootOwned(filepath.Dir(path), true); err != nil {
		return err
	}
	if err := os.Mkdir(path, mode); err == nil {
		return os.Chmod(path, mode)
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	return rootOwned(path, true)
}

func ensureComputeGroup(ctx context.Context) error {
	return ensureReservedGroup(ctx, domain.ComputeGroup, domain.ComputeGID)
}

func EnsureBuildWriterGroup(ctx context.Context) error {
	return ensureReservedGroup(ctx, domain.BuildWriterGroup, domain.BuildWriterGID)
}

func ensureReservedGroup(ctx context.Context, name string, gid uint32) error {
	want := strconv.FormatUint(uint64(gid), 10)
	g, err := user.LookupGroup(name)
	var missing user.UnknownGroupError
	if errors.As(err, &missing) {
		if _, err = runSystemd(ctx, "/usr/sbin/groupadd", "--gid", want, name); err != nil {
			return err
		}
		g, err = user.LookupGroup(name)
	}
	if err != nil {
		return err
	}
	if g.Gid != want {
		return errors.New("reserved compute group has a different GID")
	}
	return nil
}

func computeOwnerLock(dir, owner string) (func(), error) {
	file, err := os.OpenFile(filepath.Join(dir, "accounts", owner+".lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		file.Close()
		return nil, err
	}
	return func() { file.Close() }, nil
}

func systemAccount(name string) (*user.User, error) {
	account, err := user.Lookup(name)
	var missing user.UnknownUserError
	if errors.As(err, &missing) {
		return nil, nil
	}
	return account, err
}

func ensurePrivateWorkdir(account Account) error {
	p := account.WorkDirectory
	err := os.Mkdir(p, 0700)
	if err == nil {
		if err = os.Chown(p, int(account.Identity.UID), int(account.Identity.GID)); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(p)
	if err != nil {
		return err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || stat.Uid != account.Identity.UID || stat.Gid != account.Identity.GID || info.Mode().Perm()&0077 != 0 {
		return errors.New("compute workspace is not private to its assigned UID")
	}
	return nil
}

// PrepareComputeAccounts establishes the node's fixed paths. Operator-owned
// CPU/GPU configuration and existing manual accounts are read without edits.
func PrepareComputeAccounts(nodeID string) error {
	if !domain.ValidInteractiveID(nodeID) || os.Geteuid() != 0 {
		return ErrInvalid
	}
	for _, dir := range []string{DefaultStateDirectory, "homes", "login", "accounts"} {
		p := dir
		mode := os.FileMode(0711)
		if dir != DefaultStateDirectory {
			p = filepath.Join(DefaultStateDirectory, dir)
		}
		if dir == "accounts" {
			mode = 0700
		}
		if err := ensureRootDirectory(p, mode); err != nil {
			return err
		}
	}
	if err := rootOwned(DefaultConfigPath, false); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := rootOwned(filepath.Dir(DefaultConfigPath), true); err != nil {
			return err
		}
		return createConfigOnce(DefaultConfigPath, NodeConfig{Enabled: true, NodeID: nodeID})
	}
	var cfg NodeConfig
	if err := readJSON(DefaultConfigPath, &cfg); err != nil {
		return err
	}
	if !cfg.Enabled || cfg.NodeID != nodeID {
		return ErrUnavailable
	}
	return nil
}

func createConfigOnce(path string, cfg NodeConfig) error {
	temp, err := os.MkdirTemp(filepath.Dir(path), ".compute-config-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	tmp := filepath.Join(temp, "config")
	if err := writeJSONAtomic(tmp, cfg, 0600); err != nil {
		return err
	}
	if err := os.Link(tmp, path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func uidHasProcess(uid uint32) (bool, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "status"))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue
		}
		if err != nil {
			return false, err
		}
		for _, line := range strings.Split(string(b), "\n") {
			if ids, ok := strings.CutPrefix(line, "Uid:"); ok {
				for _, id := range strings.Fields(ids) {
					if id == strconv.FormatUint(uint64(uid), 10) {
						return true, nil
					}
				}
				break
			}
		}
	}
	return false, nil
}

// chpasswd receives the random secret only on stdin. sshd authenticates
// managed sessions using an expiring key; no recoverable password is needed.
func initializeComputePassword(ctx context.Context, username, marker string) error {
	var initialized bool
	err := readJSON(marker, &initialized)
	if err == nil && initialized {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	input := append([]byte(username), ':')
	input = base64.RawURLEncoding.AppendEncode(input, secret[:])
	input = append(input, '\n')
	clear(secret[:])
	defer clear(input)
	command := exec.CommandContext(ctx, "/usr/sbin/chpasswd")
	command.Stdin = bytes.NewReader(input)
	if err := command.Run(); err != nil {
		return fmt.Errorf("initialize compute account password: %w", err)
	}
	return writeJSONAtomic(marker, true, 0600)
}

// A root-owned intent precedes useradd so retries can recover after a crash.
// Both this record and the passwd marker must agree before removal.
func ReconcileComputeAccount(ctx context.Context, nodeID string, desired domain.ComputeAccount) error {
	i := desired.Identity
	account, err := automaticAccount(DefaultStateDirectory, i)
	if err != nil || i.NodeID != nodeID {
		return ErrInvalid
	}
	switch desired.Status {
	case domain.UserStatusActive, domain.UserStatusPending, domain.UserStatusDisabled, domain.UserStatusRejected, domain.UserStatusRetired:
	default:
		return ErrInvalid
	}
	unlock, err := computeOwnerLock(DefaultStateDirectory, i.OwnerID)
	if err != nil {
		return err
	}
	defer unlock()
	base := filepath.Join(DefaultStateDirectory, "accounts", i.OwnerID)
	login := filepath.Join(DefaultStateDirectory, "login", i.OwnerID)
	tag := "XIRANG/" + i.NodeID + "/" + i.OwnerID
	u, err := systemAccount(i.Username)
	if err != nil {
		return err
	}
	var claim domain.InteractiveIdentity
	if err := readJSON(base+".claim", &claim); err == nil {
		if claim != i {
			if claim.Revision >= i.Revision {
				return ErrConflict
			}
			claim.Revision = i.Revision
			if claim != i {
				return ErrConflict
			}
			if err := writeJSONAtomic(base+".claim", i, 0600); err != nil {
				return err
			}
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if desired.Status == domain.UserStatusRetired {
			return nil
		}
		if u != nil {
			return errors.New("compute login already exists outside its ownership record")
		}
		_, err := user.LookupId(strconv.FormatUint(uint64(i.UID), 10))
		var missing user.UnknownUserIdError
		if !errors.As(err, &missing) {
			return errors.New("reserved compute UID is unavailable")
		}
		if err := writeJSONAtomic(base+".claim", i, 0600); err != nil {
			return err
		}
	} else {
		return err
	}
	uid := strconv.FormatUint(uint64(i.UID), 10)
	if u != nil && (u.Uid != uid || u.Gid != strconv.FormatUint(uint64(i.GID), 10) || u.HomeDir != login || u.Name != tag) {
		return errors.New("local account no longer matches its XIRANG ownership record")
	}
	if desired.Status != domain.UserStatusActive {
		if err := rootOwned(filepath.Join(login, ".ssh"), true); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, p := range []string{base + ".active", filepath.Join(login, ".ssh", "authorized_keys")} {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if desired.Status == domain.UserStatusRetired {
		if !desired.CanRemove || (u == nil && !desired.PurgeRetiredData) {
			return nil
		}
		busy, err := uidHasProcess(i.UID)
		if err != nil {
			return err
		}
		if busy {
			return errors.New("retired UID still has processes")
		}
		if u != nil {
			if _, err := runSystemd(ctx, "/usr/sbin/userdel", i.Username); err != nil {
				return err
			}
		}
		if !desired.PurgeRetiredData {
			return nil
		}
		// A reused or externally provisioned local login must never lose data.
		_, err = user.LookupId(uid)
		var missing user.UnknownUserIdError
		if !errors.As(err, &missing) {
			return errors.New("retired compute UID is still assigned")
		}
		for _, d := range []struct {
			name string
			uid  uint32
		}{{"homes", i.UID}, {"login", 0}, {"shares", 0}} {
			if err := safefile.RemoveOwnedDirectory(filepath.Join(DefaultStateDirectory, d.name), i.OwnerID, d.uid); err != nil {
				return err
			}
		}
		// Keep the claim until cleanup finishes. The owner lock and the
		// controller's UID tombstone remain valid across retries.
		for _, suffix := range []string{".password-initialized", ".project", ".shell-defaults-pending", ".claim"} {
			if err := os.Remove(base + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	if err := ensureComputeGroup(ctx); err != nil {
		return err
	}
	for _, p := range []string{login, filepath.Join(login, ".ssh")} {
		if err := ensureRootDirectory(p, 0755); err != nil {
			return err
		}
	}
	passwordMarker := base + ".password-initialized"
	if u == nil {
		if err := os.Remove(passwordMarker); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := runSystemd(ctx, "/usr/sbin/useradd", "--system", "--no-log-init", "--no-create-home", "--no-user-group",
			"--uid", uid, "--gid", domain.ComputeGroup, "--home-dir", login, "--shell", DefaultLoginPath, "--comment", tag, "--password", "*", i.Username); err != nil {
			return err
		}
	}
	if err := initializeComputePassword(ctx, i.Username, passwordMarker); err != nil {
		return err
	}
	if err := ensurePrivateWorkdir(account); err != nil {
		return err
	}
	if account.StorageProjectID == 0 && desired.Status == domain.UserStatusActive {
		account.StorageProjectID = i.UID
		err := tagWorkspace(account)
		switch {
		case err == nil:
			if err := writeJSONAtomic(base+".project", i.UID, 0600); err != nil {
				return err
			}
		case errors.Is(err, errNoProjectQuota), errors.Is(err, unix.ESRCH), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOSYS):
			account.StorageProjectID = 0
		default:
			return err
		}
	}
	if err := verifyManagedUserServices(ctx, i); err != nil {
		if _, err := runSystemd(ctx, "/usr/bin/systemctl", "mask", fmt.Sprintf("user@%d.service", i.UID)); err != nil {
			return err
		}
	}
	if desired.Status != domain.UserStatusActive {
		return nil
	}
	// Creating files before assigning the project would break quota inheritance.
	missing, err := shellDefaultsMissing(account.WorkDirectory)
	if err != nil {
		return err
	}
	if missing {
		cmd := exec.CommandContext(ctx, DefaultBinaryPath, "init-home", account.WorkDirectory)
		cmd.Env = []string{"HOME=" + account.WorkDirectory, "PATH=/usr/bin:/bin"}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: i.UID, Gid: i.GID}}
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("initialize shell defaults: %w: %s", err, output)
		}
	}
	// Older versions recorded a pending marker when creating the account.
	if err := os.Remove(base + ".shell-defaults-pending"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := verifyHost(ctx, NodeConfig{Enabled: true, NodeID: nodeID, Accounts: []Account{account}}); err != nil {
		return err
	}
	var prev domain.InteractiveIdentity
	if readJSON(base+".active", &prev) == nil && prev == i {
		return nil
	}
	return writeJSONAtomic(base+".active", i, 0600)
}
