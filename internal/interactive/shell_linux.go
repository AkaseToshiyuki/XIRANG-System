package interactive

import (
	"errors"
	"fmt"
	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/runtimeguard"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// RunPayloadShell is a fixed bootstrap inside the already-contained workload.
// No user-controlled executable or initialization is read before identity drops.
// Establishing TTY ownership/session precedes dropping capabilities; every
// subsequent failure identifies the exact operation and exits without a shell.
func RunPayloadShell(allocationID string) (result error) {
	runtime.LockOSThread()
	// The trusted parent waits for this pipe to close on successful exec. A
	// bootstrap failure must never be acknowledged as a running user shell.
	status := os.NewFile(3, "shell-launch-status")
	unix.CloseOnExec(3)
	defer status.Close()
	defer func() {
		if result != nil {
			_, _ = fmt.Fprint(status, result)
		}
	}()
	if os.Geteuid() != 0 || os.Getppid() != 1 || os.Getpid() == 1 {
		return errors.New("payload shell bootstrap requires the managed namespace init as parent")
	}
	membership, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	if !strings.Contains(string(membership), "/"+unitName(allocationID)+"/payload\n") {
		return errors.New("shell bootstrap is outside its allocation cgroup")
	}
	if _, err := unix.IoctlGetTermios(0, unix.TCGETS); err != nil {
		return fmt.Errorf("shell controlling terminal: %w", err)
	}
	var config NodeConfig
	if err := readJSON(DefaultConfigPath, &config); err != nil {
		return err
	}
	manager := &NodeManager{config: config, directory: DefaultStateDirectory}
	spec, err := manager.loadSpec(allocationID)
	if err != nil {
		return err
	}
	account, err := manager.account(spec.Identity)
	if err != nil {
		return err
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("shell no-new-privileges: %w", err)
	}
	// The runtime's credential syscalls synchronize all Go threads (including
	// libc-created threads in CGO builds), then exec discards the helper runtime.
	ids, err := computeSupplementaryGroups(manager.directory, spec.Identity)
	if err != nil {
		return err
	}
	ids, err = shellGPUDeviceGroups(allocationID, ids)
	if err != nil {
		return fmt.Errorf("GPU device permissions: %w", err)
	}
	groups := make([]int, len(ids))
	for i, id := range ids {
		groups[i] = int(id)
	}
	if err := syscall.Setgroups(groups); err != nil {
		return fmt.Errorf("shell supplementary groups: %w; %s", err, shellCredentialDiagnostic())
	}
	if err := syscall.Setresgid(int(spec.Identity.GID), int(spec.Identity.GID), int(spec.Identity.GID)); err != nil {
		return fmt.Errorf("shell GID: %w; %s", err, shellCredentialDiagnostic())
	}
	beforeUID := shellCredentialDiagnostic()
	if err := syscall.Setresuid(int(spec.Identity.UID), int(spec.Identity.UID), int(spec.Identity.UID)); err != nil {
		return fmt.Errorf("shell UID: %w; before: %s; after: %s", err, beforeUID, shellCredentialDiagnostic())
	}
	if os.Getuid() != int(spec.Identity.UID) || os.Geteuid() != int(spec.Identity.UID) || os.Getgid() != int(spec.Identity.GID) || os.Getegid() != int(spec.Identity.GID) {
		return errors.New("shell identity was not applied")
	}
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var capabilities [2]unix.CapUserData
	// Drop any inherited capability mask as well. Only this locked thread
	// execs the shell; exec discards the bootstrap's remaining Go threads.
	if err := unix.Capset(&header, &capabilities[0]); err != nil {
		return fmt.Errorf("clear shell capabilities: %w", err)
	}
	if err := unix.Capget(&header, &capabilities[0]); err != nil {
		return err
	}
	for _, value := range capabilities {
		if value.Effective != 0 || value.Permitted != 0 || value.Inheritable != 0 {
			return errors.New("shell retained privileged capabilities")
		}
	}
	if err := os.Chdir(account.WorkDirectory); err != nil {
		return fmt.Errorf("shell home: %w", err)
	}
	environment := []string{"HOME=" + account.WorkDirectory, "USER=" + spec.Identity.Username, "LOGNAME=" + spec.Identity.Username,
		"SHELL=" + account.Shell, "SCREENDIR=" + filepath.Join(account.WorkDirectory, ".screen"),
		"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "TERM=xterm-256color", "COLORTERM=truecolor"}
	// Fresh CUDA clients discover the current device mounts. A UUID list in the
	// persistent shell environment would pin every future child to the first lease.
	if account.Identity.Automatic || account.StorageProjectID != 0 {
		if err := runtimeguard.ProtectQuotaMetadata(); err != nil {
			return err
		}
	}
	return syscall.Exec(account.Shell, []string{filepath.Base(account.Shell), "-l"}, environment)
}

// Only credential/sandbox fields are included; no environment, token, or
// command input is copied into launch diagnostics.
func shellCredentialDiagnostic() string {
	data, err := os.ReadFile("/proc/thread-self/status")
	if err != nil {
		return fmt.Sprintf("credential status unavailable: %v", err)
	}
	var fields []string
	for _, line := range strings.Split(string(data), "\n") {
		key, _, _ := strings.Cut(line, ":")
		switch key {
		case "Uid", "Gid", "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb", "NoNewPrivs", "Seccomp", "Seccomp_filters":
			fields = append(fields, strings.Join(strings.Fields(line), " "))
		}
	}
	bits, _, errno := unix.RawSyscall6(unix.SYS_PRCTL, unix.PR_GET_SECUREBITS, 0, 0, 0, 0, 0)
	fields = append(fields, fmt.Sprintf("SecureBits=%d(errno=%d)", bits, errno))
	return strings.Join(fields, "; ")
}

func computeSupplementaryGroups(directory string, identity domain.InteractiveIdentity) ([]uint32, error) {
	groups := []uint32{identity.GID}
	if identity.Automatic {
		var policy computeStoragePolicy
		if err := readJSON(filepath.Join(directory, "accounts", "storage-policy.json"), &policy); err != nil {
			return nil, err
		}
		if policy.Build != nil && policy.Build.Ready && policy.Admins[identity.OwnerID] == identity.UID {
			return append(groups, domain.BuildWriterGID), nil
		}
		for _, volume := range policy.Volumes {
			if volume.Build && policy.Admins[identity.OwnerID] == identity.UID {
				groups = append(groups, domain.BuildWriterGID)
				break
			}
		}
	}
	return groups, nil
}
