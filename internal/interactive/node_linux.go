package interactive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/domain"
)

type Account struct {
	Identity         domain.InteractiveIdentity `json:"identity"`
	WorkDirectory    string                     `json:"workDirectory"`
	Shell            string                     `json:"shell"`
	StorageProjectID uint32                     `json:"storageProjectId,omitempty"`
}

type NodeConfig struct {
	GPUUUIDs      []string  `json:"gpuUUIDs"`
	ExclusiveCPUs string    `json:"exclusiveCPUs,omitempty"`
	Enabled       bool      `json:"enabled"`
	NodeID        string    `json:"nodeId"`
	Accounts      []Account `json:"accounts"`
	WritablePaths []string  `json:"writablePaths,omitempty"`
}

type systemdRunner func(context.Context, string, ...string) ([]byte, error)

type NodeManager struct {
	config    NodeConfig
	directory string
	run       systemdRunner
	mu        sync.Mutex
	preflight func(context.Context) error
}

// ExclusiveCPUSet is the configured pool reserved for whole-core leases.
func (manager *NodeManager) ExclusiveCPUSet() string {
	if manager == nil {
		return ""
	}
	return manager.config.ExclusiveCPUs
}

type Grant struct {
	JobID        string    `json:"jobId"`
	AllocationID string    `json:"allocationId"`
	Revision     uint64    `json:"revision"`
	UID          uint32    `json:"uid"`
	TokenSHA256  string    `json:"tokenSha256"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

func OpenNodeManager(ctx context.Context, nodeID string) (*NodeManager, error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("managed interactive Agent requires root")
	}
	if err := rootOwned(DefaultConfigPath, false); err != nil {
		return nil, err
	}
	var config NodeConfig
	if err := readJSON(DefaultConfigPath, &config); err != nil {
		return nil, err
	}
	if !config.Enabled || config.NodeID != nodeID {
		return nil, ErrUnavailable
	}
	manager := &NodeManager{config: config, directory: DefaultStateDirectory, run: runSystemd}
	manager.preflight = func(ctx context.Context) error { return verifyHost(ctx, config) }
	if err := manager.preflight(ctx); err != nil {
		return nil, err
	}
	if err := rootOwned(manager.directory, true); err != nil {
		return nil, err
	}
	if err := ensureAttachDirectory(filepath.Join(manager.directory, "allocations")); err != nil {
		return nil, err
	}
	if config.GPUUUIDs == nil || len(config.GPUUUIDs) > 0 {
		path := filepath.Join(manager.directory, "device-sources")
		if err := os.MkdirAll(path, 0700); err != nil {
			return nil, err
		}
		if err := rootOwned(path, true); err != nil {
			return nil, err
		}
		if err := os.Chmod(path, 0700); err != nil {
			return nil, err
		}
	}
	if err := manager.RecoverWorkspaceMeters(ctx); err != nil {
		return nil, err
	}
	return manager, nil
}

func runSystemd(ctx context.Context, binary string, args ...string) ([]byte, error) {
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	command := exec.CommandContext(bounded, binary, args...)
	command.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "SYSTEMD_PAGER="}
	output, err := command.CombinedOutput()
	if len(output) > 8192 {
		output = output[len(output)-8192:]
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(binary), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

func safeManagedPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/" && !strings.ContainsAny(path, "\x00\r\n\t %:\\")
}

// Check every ancestor as well as the leaf: a root-owned file in a writable
// parent does not provide a trusted executable/configuration boundary.
func rootOwned(path string, directory bool) error {
	if !safeManagedPath(path) {
		return errors.New("managed path must be absolute, clean and contain no systemd specifiers")
	}
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || info.Mode().Perm()&0022 != 0 || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("untrusted managed path: %s", current)
		}
		if current == path && directory != info.IsDir() {
			return errors.New("unexpected managed path type")
		}
		if current == "/" {
			break
		}
	}
	return nil
}

func verifyHost(ctx context.Context, config NodeConfig) error {
	if err := rootOwned(DefaultBinaryPath, false); err != nil {
		return err
	}
	loginTarget, err := filepath.EvalSymlinks(DefaultLoginPath)
	if err != nil || loginTarget != DefaultBinaryPath {
		return errors.New("managed login must resolve to the installed interactive binary")
	}
	if err := rootOwned(filepath.Dir(DefaultLoginPath), true); err != nil {
		return err
	}
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		return err
	}
	if err := verifySSHConfiguration("/etc/ssh/sshd_config", map[string]bool{}); err != nil {
		return err
	}
	version, err := runSystemd(ctx, "/usr/bin/systemd-run", "--version")
	if err != nil {
		return err
	}
	var major int
	if _, err := fmt.Sscanf(string(version), "systemd %d", &major); err != nil || major < 254 {
		return errors.New("managed interactive execution requires systemd 254 or newer (DelegateSubgroup)")
	}
	projects := []uint32{}
	seen := map[uint32]bool{}
	for _, account := range config.Accounts {
		if account.StorageProjectID != 0 {
			if slices.Contains(projects, account.StorageProjectID) {
				return errors.New("storage project shared by multiple identities")
			}
			projects = append(projects, account.StorageProjectID)
		}
		i := account.Identity
		if i.Validate() != nil || i.NodeID != config.NodeID || !i.Enabled || seen[i.UID] {
			return ErrInvalid
		}
		seen[i.UID] = true
		if account.Shell != "/bin/bash" && account.Shell != "/bin/sh" {
			return errors.New("unsupported managed shell")
		}
		workRoot := filepath.Join(DefaultStateDirectory, "homes") + string(os.PathSeparator)
		if !safeManagedPath(account.WorkDirectory) || !strings.HasPrefix(account.WorkDirectory, workRoot) {
			return errors.New("work directory must be below the managed homes directory")
		}
		if err := rootOwned(filepath.Dir(account.WorkDirectory), true); err != nil {
			return err
		}
		info, err := os.Lstat(account.WorkDirectory)
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !info.IsDir() || stat.Uid != i.UID || stat.Gid != i.GID || info.Mode().Perm()&0077 != 0 {
			return errors.New("managed work directory must be private to its Unix identity")
		}
		unixUser, err := user.Lookup(i.Username)
		if err != nil {
			return err
		}
		if unixUser.Uid != strconv.FormatUint(uint64(i.UID), 10) || unixUser.Gid != strconv.FormatUint(uint64(i.GID), 10) {
			return errors.New("managed account UID/GID differs from configured mapping")
		}
		// sshd and PAM may inspect the passwd home before invoking the login
		// helper. It must be root owned and contain no user-writable rc/config.
		if err := rootOwned(unixUser.HomeDir, true); err != nil {
			return fmt.Errorf("managed SSH login home: %w", err)
		}
		if err := verifyLoginHome(unixUser.HomeDir); err != nil {
			return err
		}
		groups, err := unixUser.GroupIds()
		if err != nil {
			return err
		}
		for _, gid := range groups {
			if gid != unixUser.Gid {
				return errors.New("managed account must not have supplementary groups")
			}
		}
		passwd, err := os.ReadFile("/etc/passwd")
		if err != nil {
			return err
		}
		found := false
		for _, line := range strings.Split(string(passwd), "\n") {
			fields := strings.Split(line, ":")
			if len(fields) == 7 && fields[0] == i.Username {
				found = fields[6] == DefaultLoginPath
			}
		}
		if !found {
			return errors.New("managed account must use the fixed interactive login helper")
		}
		if err := verifySSHPolicy(ctx, i.Username, i.Automatic); err != nil {
			return err
		}
		if err := verifyManagedUserServices(ctx, i); err != nil {
			return err
		}
		if err := verifyUIDProcesses(i.UID); err != nil {
			return err
		}
	}
	for _, path := range config.WritablePaths {
		if !safeManagedPath(path) || path == "/etc" || path == "/var" || path == "/usr" || path == "/run" || path == "/tmp" ||
			strings.HasPrefix(path, "/run/") || strings.HasPrefix(path, "/etc/") || strings.HasPrefix(path, "/sys/") || strings.HasPrefix(path, "/proc/") || strings.HasPrefix(path, "/dev/") {
			return errors.New("invalid managed writable path")
		}
	}
	return nil
}

// Only account-based Match clauses are admitted. Checking one sshd -T address
// cannot prove a policy with Address/Host/LocalPort exceptions. Includes are
// inspected as well; unsupported conditional configurations fail closed.
func verifySSHConfiguration(path string, visited map[string]bool) error {
	if visited[path] {
		return nil
	}
	if len(visited) >= 128 {
		return errors.New("too many SSH configuration includes")
	}
	visited[path] = true
	if err := rootOwned(path, false); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		line, _, _ = strings.Cut(line, "#")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		key := strings.ToLower(fields[0])
		if strings.Contains(key, "=") {
			return errors.New("managed SSH preflight requires whitespace-separated directives")
		}
		switch key {
		case "include":
			for _, pattern := range fields[1:] {
				if strings.ContainsAny(pattern, "\"'\\%") {
					return errors.New("unsupported SSH include syntax")
				}
				if !filepath.IsAbs(pattern) {
					pattern = filepath.Join("/etc/ssh", pattern)
				}
				paths, err := filepath.Glob(pattern)
				if err != nil {
					return err
				}
				for _, included := range paths {
					if err := verifySSHConfiguration(included, visited); err != nil {
						return err
					}
				}
			}
		case "match":
			if len(fields) == 2 && strings.EqualFold(fields[1], "all") {
				continue
			}
			for i := 1; i < len(fields); i += 2 {
				condition := strings.ToLower(fields[i])
				if i+1 >= len(fields) || (condition != "user" && condition != "group") {
					return errors.New("managed SSH requires account-only Match conditions; address-dependent policies cannot be verified")
				}
			}
		}
	}
	return nil
}

func verifyManagedUserServices(ctx context.Context, identity domain.InteractiveIdentity) error {
	state, err := runSystemd(ctx, "/usr/bin/systemctl", "show", fmt.Sprintf("user@%d.service", identity.UID), "--property=LoadState", "--value")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(state)) != "masked" {
		return errors.New("managed UID requires its user@UID.service to be masked before SSH admission")
	}
	for _, path := range []string{filepath.Join("/var/lib/systemd/linger", identity.Username), filepath.Join("/var/spool/cron/crontabs", identity.Username), filepath.Join("/var/spool/cron", identity.Username)} {
		if _, err := os.Lstat(path); err == nil {
			return errors.New("managed account must not have lingering or a crontab")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func verifyLoginHome(path string) error {
	count := 0
	return filepath.WalkDir(path, func(current string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		count++
		if count > 1024 {
			return errors.New("managed SSH home must be a small root-owned directory")
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || info.Mode().Perm()&0022 != 0 || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("managed SSH home contains an untrusted entry")
		}
		return nil
	})
}

func sshSettings(ctx context.Context, username string) (map[string]string, error) {
	output, err := runSystemd(ctx, "/usr/sbin/sshd", "-T", "-C", "user="+username+",host=localhost,addr=127.0.0.1")
	if err != nil {
		return nil, err
	}
	settings := map[string]string{}
	for _, line := range strings.Split(string(output), "\n") {
		parts := strings.SplitN(line, " ", 2)
		if len(parts) == 2 {
			settings[parts[0]] = parts[1]
		}
	}
	return settings, nil
}
func verifySSHPolicy(ctx context.Context, username string, automatic bool) error {
	settings, err := sshSettings(ctx, username)
	if err != nil {
		return err
	}
	expected := map[string]string{"disableforwarding": "yes", "permituserrc": "no", "permituserenvironment": "no", "passwordauthentication": "yes", "forcecommand": "none"}
	if automatic {
		expected["passwordauthentication"] = "no"
		expected["kbdinteractiveauthentication"] = "no"
		expected["authenticationmethods"] = "publickey"
		expected["authorizedkeysfile"] = ".ssh/authorized_keys"
		expected["pubkeyauthentication"] = "yes"
	}
	for key, want := range expected {
		if settings[key] != want {
			return fmt.Errorf("managed account requires sshd %s %s", key, want)
		}
	}
	return nil
}

func verifyUIDProcesses(uid uint32) error {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		path := filepath.Join("/proc", entry.Name())
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != uid {
			continue
		}
		group, err := os.ReadFile(filepath.Join(path, "cgroup"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if strings.Contains(string(group), "/xirang-interactive.slice/xirang-interactive-") {
			continue
		}
		executable, err := os.Readlink(filepath.Join(path, "exe"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if executable == DefaultBinaryPath || executable == "/usr/sbin/sshd" {
			continue
		}
		return fmt.Errorf("managed UID %d has an external process %s; preserve it and reconcile before enabling admission", uid, entry.Name())
	}
	return nil
}

// Only the path to attach.sock needs search permission for the login UID.
func ensureAttachDirectory(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0022 != 0 {
		return errors.New("untrusted interactive directory")
	}
	if info.Mode().Perm() == 0711 {
		return nil
	}
	return dir.Chmod(0711)
}

func (manager *NodeManager) allocationDirectory(id string) string {
	return filepath.Join(manager.directory, "allocations", id)
}
func unitName(id string) string { return "xirang-interactive-" + id + ".service" }

func unitCgroupPath(id string) string {
	return filepath.Join("/sys/fs/cgroup", "xirang.slice", "xirang-interactive.slice", unitName(id))
}

func (manager *NodeManager) loadSpec(id string) (Spec, error) {
	if !domain.ValidInteractiveID(id) || len(id) > 48 {
		return Spec{}, ErrInvalid
	}
	var spec Spec
	err := readJSON(filepath.Join(manager.allocationDirectory(id), "spec"), &spec)
	if err != nil {
		return Spec{}, err
	}
	return spec, spec.Validate()
}

func (manager *NodeManager) Start(ctx context.Context, message *xirangv1.StartInteractive) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	unlock, err := manager.lockResources()
	if err != nil {
		return err
	}
	defer unlock()
	spec, err := SpecFromProto(message)
	if err != nil {
		return err
	}
	if spec.Identity.NodeID != manager.config.NodeID {
		return ErrInvalid
	}
	directory := manager.allocationDirectory(spec.AllocationID)
	previous, err := manager.loadSpec(spec.AllocationID)
	existing := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if existing {
		if previous.JobID != spec.JobID || previous.AllocationID != spec.AllocationID || previous.Identity != spec.Identity ||
			previous.Revision != spec.Revision || !previous.ExpiresAt.Equal(spec.ExpiresAt) ||
			!previous.ResourceSet().Equal(spec.ResourceSet()) {
			return ErrConflict
		}
	} else {
		if spec.ExpiresAt.After(time.Now().Add(MaximumDuration)) {
			return ErrInvalid
		}
		state, err := manager.unitState(ctx, spec.AllocationID)
		if err != nil {
			return err
		}
		if state != "missing" {
			return ErrConflict
		}
	}
	if err := ensureAttachDirectory(directory); err != nil {
		return err
	}
	if !existing {
		if err := writeJSONAtomic(filepath.Join(directory, "spec"), spec, 0600); err != nil {
			return err
		}
	}
	if stopped, err := allocationStopRequested(directory); err != nil {
		return err
	} else if stopped {
		return manager.settleStopped(spec)
	}
	if !existing {
		if err := manager.verifyLocalLease(spec); err != nil {
			return manager.rejectUnstarted(spec, "local resource reservation conflict or unavailable state")
		}
		if !spec.ExpiresAt.After(time.Now()) {
			return manager.rejectUnstarted(spec, "interactive reservation expired before execution")
		}
		if err := manager.preflightIdentity(ctx, spec.Identity); err != nil {
			return manager.rejectUnstarted(spec, "managed node preflight failed")
		}
		account, err := manager.account(spec.Identity)
		if err != nil {
			return manager.rejectUnstarted(spec, "managed account mapping mismatch")
		}
		if account.StorageProjectID != 0 && spec.Resources.EphemeralStorageBytes == 0 {
			return manager.rejectUnstarted(spec, "workspace storage reservation is required")
		}
		if spec.ResourceSet().Extended() {
			inv, err := manager.ResourceInventory()
			if err != nil {
				return manager.rejectUnstarted(spec, "resource inventory unavailable")
			}
			if err := spec.ResourceSet().ValidateInventory(inv, spec.Identity.OwnerID); err != nil {
				return manager.rejectUnstarted(spec, "resource identity validation failed")
			}
			if err := manager.verifyGPUAvailability(ctx, spec); err != nil {
				return manager.rejectUnstarted(spec, "GPU has external clients or could not be verified")
			}
		}
	}
	journal, err := openJournal(filepath.Join(directory, "wal"))
	if err != nil {
		return err
	}
	last, found, err := journal.Last()
	if err != nil {
		return err
	}
	if found && last.Final {
		return nil
	}
	if err := manager.verifyLocalLease(spec); err != nil {
		return err
	}
	state, err := manager.unitState(ctx, spec.AllocationID)
	if err != nil {
		return err
	}
	if state == "active" || state == "activating" || state == "reloading" {
		return nil
	}
	if state == "deactivating" {
		return ErrUnavailable
	}
	if state != "missing" {
		_, _ = manager.run(ctx, "/usr/bin/systemctl", "reset-failed", unitName(spec.AllocationID))
		_, err = manager.run(ctx, "/usr/bin/systemctl", "start", unitName(spec.AllocationID))
		return err
	}
	if err := manager.ensureWorkspaceMeter(ctx, spec); err != nil {
		return err
	}
	args, err := manager.unitArguments(spec)
	if err != nil {
		return err
	}
	_, _ = manager.run(ctx, "/usr/bin/systemctl", "reset-failed", unitName(spec.AllocationID))
	_, err = manager.run(ctx, "/usr/bin/systemd-run", args...)
	return err
}

func (manager *NodeManager) rejectUnstarted(spec Spec, reason string) error {
	return manager.finalizeUnstarted(spec, reason, 126)
}

func (manager *NodeManager) finalizeUnstarted(spec Spec, reason string, exitCode int32) error {
	// This path is reachable only before creating a service, after observing a
	// missing unit. Preserve a final negative receipt instead of treating a
	// command rejection or a timeout as evidence that resources can be released.
	path := unitCgroupPath(spec.AllocationID)
	if _, err := os.Stat(path); err == nil {
		return ErrConflict
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	journal, err := openJournal(filepath.Join(manager.allocationDirectory(spec.AllocationID), "wal"))
	if err != nil {
		return err
	}
	return recordUnstartedFinal(journal, spec, reason, exitCode)
}

func recordUnstartedFinal(journal *Journal, spec Spec, reason string, exitCode int32) error {
	last, found, err := journal.Last()
	if err != nil {
		return err
	}
	if found {
		return ErrConflict
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	epoch, err := randomID(16)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	return journal.Append(domain.InteractiveUsageRecord{JobID: spec.JobID, AllocationID: spec.AllocationID, NodeID: spec.Identity.NodeID,
		Revision: spec.Revision, BootID: strings.TrimSpace(string(boot)), Epoch: epoch, Sequence: last.Sequence + 1,
		IntervalStart: now, IntervalEnd: now, Final: true, EmptyVerified: true, ExitCode: exitCode, Reason: reason, Phase: "final"})
}

func (manager *NodeManager) unitState(ctx context.Context, id string) (string, error) {
	output, err := manager.run(ctx, "/usr/bin/systemctl", "show", unitName(id), "--property=LoadState,ActiveState", "--value")
	if err != nil {
		return "", err
	}
	values := strings.Fields(string(output))
	for _, value := range values {
		if value == "not-found" {
			return "missing", nil
		}
	}
	for _, value := range values {
		switch value {
		case "active", "activating", "reloading", "deactivating", "inactive", "failed":
			return value, nil
		}
	}
	return "", errors.New("cannot determine interactive service state")
}

func (manager *NodeManager) account(identity domain.InteractiveIdentity) (Account, error) {
	if identity.Automatic {
		account, err := automaticAccount(manager.directory, identity)
		if err != nil {
			return Account{}, err
		}
		var actual domain.InteractiveIdentity
		if err := readJSON(filepath.Join(manager.directory, "accounts", identity.OwnerID+".active"), &actual); err != nil {
			return Account{}, err
		}
		if actual != identity || identity.NodeID != manager.config.NodeID {
			return Account{}, ErrConflict
		}
		return account, nil
	}
	for _, account := range manager.config.Accounts {
		if account.Identity == identity {
			return account, nil
		}
	}
	return Account{}, errors.New("node account mapping does not match allocation")
}

// Retained storage can still be metered after access is revoked. A claim
// never authorizes a new grant, shell, allocation or resize.
func (manager *NodeManager) accountingAccount(i domain.InteractiveIdentity) (Account, error) {
	if !i.Automatic {
		return manager.account(i)
	}
	var claim domain.InteractiveIdentity
	if err := readJSON(filepath.Join(manager.directory, "accounts", i.OwnerID+".claim"), &claim); err != nil {
		return Account{}, err
	}
	if claim != i || manager.config.NodeID != i.NodeID {
		return Account{}, ErrConflict
	}
	return automaticAccount(manager.directory, i)
}

func (manager *NodeManager) supervisorAccount(spec Spec) (Account, bool, error) {
	account, err := manager.account(spec.Identity)
	if err == nil || !spec.Identity.Automatic {
		return account, false, err
	}
	var stop bool
	if readJSON(filepath.Join(manager.allocationDirectory(spec.AllocationID), "stop"), &stop) != nil || !stop {
		return Account{}, false, err
	}
	account, err = manager.accountingAccount(spec.Identity)
	return account, true, err
}

// The supervisor and resize helpers must use exactly the devices bound
// into PrivateDevices. Persist an empty list even for a configured pool
// when its driver or a configured device has disappeared.
func (manager *NodeManager) snapshotUnitGPUs(spec Spec) ([]domain.InteractiveGPU, error) {
	pool := manager.terminalGPUs(nil)
	for _, gpu := range spec.GPUs {
		if !slices.Contains(pool, gpu) {
			return nil, ErrUnavailable
		}
	}
	ids := make([]string, len(pool))
	for i, gpu := range pool {
		ids[i] = gpu.UUID
	}
	err := writeJSONAtomic(filepath.Join(manager.allocationDirectory(spec.AllocationID), "unit-gpus"), ids, 0600)
	return pool, err
}

func (manager *NodeManager) unitArguments(spec Spec) ([]string, error) {
	account, settling, err := manager.supervisorAccount(spec)
	if err != nil {
		return nil, err
	}
	writable := manager.config.WritablePaths
	var hidden, readOnly []string
	if settling {
		writable = nil
	} else if spec.Identity.Automatic {
		writable, hidden, readOnly, err = manager.computeVolumePaths(spec.Identity)
		if err != nil {
			return nil, err
		}
	}
	paths := append([]string{manager.directory, account.WorkDirectory}, writable...)
	for _, path := range paths {
		if !safeManagedPath(path) {
			return nil, ErrInvalid
		}
	}
	pool, err := manager.snapshotUnitGPUs(spec)
	if err != nil {
		return nil, err
	}
	capabilities := "CAP_SYS_ADMIN CAP_SETUID CAP_SETGID CAP_KILL CAP_CHOWN CAP_DAC_OVERRIDE CAP_FOWNER"
	if len(pool) > 0 {
		// Cross-UID /proc FD/maps inspection uses the ptrace access check.
		// Joining the payload mount namespace also requires SYS_CHROOT.
		// These belong only to the trusted supervisor/bootstrap; the shell
		// clears effective, permitted and inheritable capabilities before exec.
		capabilities += " CAP_SYS_PTRACE CAP_SYS_CHROOT"
	}
	properties := []string{
		// A system unit defaults to root; RunSupervisor independently requires
		// euid 0. Explicit User=root triggers systemd 255's seccomp credential
		// path, which drops CAP_SETUID before exec despite the bounding set.
		"Type=exec", "Slice=xirang-interactive.slice", "UMask=0077", "Delegate=cpu memory pids cpuset", "DelegateSubgroup=control",
		"Restart=on-failure", "RestartSec=3s", "KillMode=process", "TimeoutStopSec=15s",
		"NoNewPrivileges=yes", "ProtectSystem=strict", "ProtectHome=yes", "PrivateTmp=yes", "PrivateDevices=yes",
		"TemporaryFileSystem=/run:rw,nosuid,nodev,noexec", "InaccessiblePaths=-/var/spool -/var/lib/docker",
		"ProtectKernelModules=yes", "ProtectKernelLogs=yes", "ProtectClock=yes", "RestrictRealtime=yes", "RestrictSUIDSGID=yes",
		// RestrictNamespaces blocks clone3, which is required for atomic
		// CLONE_INTO_CGROUP placement. The payload installs its own namespace
		// filter after the trusted launcher has entered the isolated cgroup.
		"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6",
		"CapabilityBoundingSet=" + capabilities,
		"ReadWritePaths=" + strings.Join(paths, " "), "TasksMax=4096", "MemoryAccounting=yes", "CPUAccounting=yes", "MemorySwapMax=0",
	}
	if spec.Identity.Automatic {
		properties = append(properties, "MountFlags=private")
		if len(readOnly) > 0 {
			properties = append(properties, "ReadOnlyPaths="+strings.Join(readOnly, " "))
		}
		if len(hidden) > 0 {
			properties = append(properties, "InaccessiblePaths="+strings.Join(hidden, " "))
		}
	}
	for _, path := range gpuDevicePaths(pool) {
		properties = append(properties, "BindPaths="+path+":"+deviceSourcePath(path), "BindPaths="+path, "DeviceAllow="+path+" rw")
	}
	args := []string{"--quiet", "--unit=" + unitName(spec.AllocationID), "--description=XIRANG managed interactive allocation"}
	for _, property := range properties {
		args = append(args, "--property="+property)
	}
	return append(args, DefaultBinaryPath, "supervise", spec.AllocationID), nil
}

func (manager *NodeManager) Stop(ctx context.Context, message *xirangv1.StopInteractive) error {
	if message == nil {
		return ErrInvalid
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	unlock, err := manager.lockResources()
	if err != nil {
		return err
	}
	defer unlock()
	spec, err := manager.loadSpec(message.AllocationId)
	missing := errors.Is(err, os.ErrNotExist)
	if missing && message.UnstartedReservation != nil {
		spec, err = SpecFromProto(message.UnstartedReservation)
	}
	if err != nil {
		return err
	}
	// A cancellation includes the controller's last committed revision. A
	// local resize may have advanced it and still be waiting for delivery.
	if spec.JobID != message.JobId || spec.AllocationID != message.AllocationId || spec.Identity.NodeID != manager.config.NodeID ||
		message.Revision == 0 || message.Revision > spec.Revision || missing && message.Revision != spec.Revision {
		return ErrConflict
	}
	dir := manager.allocationDirectory(spec.AllocationID)
	if missing {
		// A lost spec in a populated allocation must never become a zero-usage receipt.
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, entry := range entries {
			if entry.Name() != "stop" {
				return ErrConflict
			}
		}
		if state, err := manager.unitState(ctx, spec.AllocationID); err != nil {
			return err
		} else if state != "missing" {
			return ErrConflict
		}
		if _, err := os.Stat(unitCgroupPath(spec.AllocationID)); err == nil {
			return ErrConflict
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := ensureAttachDirectory(dir); err != nil {
			return err
		}
	}
	if err := writeJSONAtomic(filepath.Join(dir, "stop"), true, 0600); err != nil {
		return err
	}
	if missing {
		if err := writeJSONAtomic(filepath.Join(dir, "spec"), spec, 0600); err != nil {
			return err
		}
	}
	return manager.settleStopped(spec)
}

func (manager *NodeManager) Grant(ctx context.Context, message *xirangv1.GrantInteractive) error {
	if message == nil || message.ExpiresAt == nil || message.ExpiresAt.CheckValid() != nil {
		return ErrInvalid
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	spec, err := manager.loadSpec(message.AllocationId)
	if err != nil {
		return err
	}
	if err := manager.preflightIdentity(ctx, spec.Identity); err != nil {
		return err
	}
	if _, err := manager.account(spec.Identity); err != nil {
		return err
	}
	digest, err := hex.DecodeString(message.TokenSha256)
	if err != nil || len(digest) != sha256.Size || spec.JobID != message.JobId || spec.Revision != message.Revision || spec.Identity.UID != message.Uid ||
		!message.ExpiresAt.AsTime().After(time.Now()) || message.ExpiresAt.AsTime().After(time.Now().Add(time.Minute)) || !spec.ExpiresAt.After(time.Now()) {
		return ErrInvalid
	}
	if _, err := os.Stat(filepath.Join(manager.allocationDirectory(spec.AllocationID), "stop")); err == nil {
		return ErrConflict
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	journal, err := openJournal(filepath.Join(manager.allocationDirectory(spec.AllocationID), "wal"))
	if err != nil {
		return err
	}
	last, found, err := journal.Last()
	if err != nil {
		return err
	}
	if found && last.Final {
		return ErrConflict
	}
	directory := filepath.Join(manager.allocationDirectory(spec.AllocationID), "grants")
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	grant := Grant{JobID: spec.JobID, AllocationID: spec.AllocationID, Revision: spec.Revision, UID: spec.Identity.UID, TokenSHA256: message.TokenSha256, ExpiresAt: message.ExpiresAt.AsTime()}
	if err := persistGrant(directory, grant); err != nil {
		return err
	}
	if spec.Identity.Automatic || len(message.SshPublicKey) > 0 {
		return manager.authorizeSSHKey(spec.Identity, message.SshPublicKey, grant.ExpiresAt)
	}
	return nil
}

func persistGrant(directory string, grant Grant) error {
	journal := &Journal{directory: directory}
	return journal.locked(func() error {
		if _, err := os.Stat(filepath.Join(directory, grant.TokenSHA256+".used")); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		entries, err := os.ReadDir(directory)
		if err != nil {
			return err
		}
		active := 0
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			var old Grant
			if err := readJSON(filepath.Join(directory, entry.Name()), &old); err != nil {
				return err
			}
			if old.ExpiresAt.Before(time.Now()) {
				if err := os.Remove(filepath.Join(directory, entry.Name())); err != nil {
					return err
				}
			} else if !strings.HasSuffix(entry.Name(), ".used") {
				active++
			}
		}
		if active >= 16 {
			return errors.New("too many pending terminal attachments")
		}
		return writeJSONAtomic(filepath.Join(directory, grant.TokenSHA256), grant, 0600)
	})
}

func (manager *NodeManager) PendingUsage() (records []domain.InteractiveUsageRecord, err error) {
	entries, err := os.ReadDir(filepath.Join(manager.directory, "allocations"))
	if err != nil {
		return nil, err
	}
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() || !domain.ValidInteractiveID(entry.Name()) {
			continue
		}
		journalPath := filepath.Join(manager.allocationDirectory(entry.Name()), "wal")
		if _, err := os.Stat(journalPath); errors.Is(err, os.ErrNotExist) {
			// A heartbeat can run between creation of the directory and the spec.
			// Do not create state while looking for outstanding usage.
			continue
		} else if err != nil {
			failures = append(failures, fmt.Errorf("allocation %s: %w", entry.Name(), err))
			continue
		}
		journal := &Journal{directory: journalPath}
		record, found, err := journal.nextAfterAck()
		if err != nil {
			failures = append(failures, fmt.Errorf("allocation %s: %w", entry.Name(), err))
			continue
		}
		if found {
			records = append(records, record)
		}
	}
	return records, errors.Join(failures...)
}

func (manager *NodeManager) AcknowledgeUsage(message *xirangv1.InteractiveUsageCommitted) error {
	if message == nil {
		return ErrInvalid
	}
	if _, err := manager.loadSpec(message.AllocationId); err != nil {
		return err
	}
	journal, err := openJournal(filepath.Join(manager.allocationDirectory(message.AllocationId), "wal"))
	if err != nil {
		return err
	}
	return journal.Acknowledge(message.Sequence)
}

func (manager *NodeManager) RunningCount() int {
	if manager == nil {
		return 0
	}
	entries, err := os.ReadDir(filepath.Join(manager.directory, "allocations"))
	if err != nil {
		return 1
	}
	count := 0
	for _, entry := range entries {
		if !entry.IsDir() || !domain.ValidInteractiveID(entry.Name()) {
			continue
		}
		journal, err := openJournal(filepath.Join(manager.allocationDirectory(entry.Name()), "wal"))
		if err != nil {
			count++
			continue
		}
		last, found, err := journal.Last()
		if err != nil || !found || !last.Final {
			count++
		}
	}
	return count
}

// socketPeerUID checks kernel credentials, never a UID supplied in a frame.
func socketPeerUID(connection *net.UnixConn) (uint32, error) {
	raw, err := connection.SyscallConn()
	if err != nil {
		return 0, err
	}
	var uid uint32
	var controlErr error
	err = raw.Control(func(fd uintptr) {
		credential, e := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if e != nil {
			controlErr = e
			return
		}
		uid = credential.Uid
	})
	if err != nil {
		return 0, err
	}
	return uid, controlErr
}

func (manager *NodeManager) preflightIdentity(ctx context.Context, i domain.InteractiveIdentity) error {
	if !i.Automatic {
		return manager.preflight(ctx)
	}
	account, err := manager.account(i)
	if err != nil {
		return err
	}
	cfg := manager.config
	cfg.Accounts = []Account{account}
	return verifyHost(ctx, cfg)
}
