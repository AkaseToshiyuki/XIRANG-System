package interactive

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/link"
	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

type deviceRule struct {
	major, minor uint32
	anyMinor     bool
}

const deviceProgramName = "xirang_interact"

func gpuDevicePaths(gpus []domain.InteractiveGPU) []string {
	paths := []string{}
	hasNVIDIA, hasAMD := false, false
	for _, gpu := range gpus {
		if gpu.ResourceName() == domain.AMDResource {
			hasAMD = true
		} else {
			hasNVIDIA = true
		}
	}
	if hasNVIDIA {
		paths = append(paths, "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools")
	}
	if hasAMD {
		paths = append(paths, "/dev/kfd")
	}
	for _, gpu := range gpus {
		if gpu.ResourceName() == domain.AMDResource {
			paths = append(paths, fmt.Sprintf("/dev/dri/renderD%d", gpu.Minor))
		} else {
			paths = append(paths, fmt.Sprintf("/dev/nvidia%d", gpu.Minor))
		}
	}
	return paths
}
func deviceSourcePath(path string) string {
	return filepath.Join(DefaultStateDirectory, "device-sources", filepath.Base(path))
}

func deviceRules(gpus []domain.InteractiveGPU) ([]deviceRule, error) {
	rules := []deviceRule{{1, 3, false}, {1, 5, false}, {1, 7, false}, {1, 8, false}, {1, 9, false}, {5, 0, false}, {5, 2, false}, {136, 0, true}}
	for _, path := range gpuDevicePaths(gpus) {
		var stat unix.Stat_t
		if err := unix.Stat(deviceSourcePath(path), &stat); err != nil {
			return nil, err
		}
		if stat.Mode&unix.S_IFMT != unix.S_IFCHR {
			return nil, errors.New("GPU source is not a character device")
		}
		rules = append(rules, deviceRule{unix.Major(stat.Rdev), unix.Minor(stat.Rdev), false})
	}
	return rules, nil
}
func deviceInstructions(rules []deviceRule) asm.Instructions {
	ins := asm.Instructions{asm.LoadMem(asm.R2, asm.R1, 4, asm.Word), asm.LoadMem(asm.R3, asm.R1, 8, asm.Word), asm.LoadMem(asm.R4, asm.R1, 0, asm.Word), asm.And.Imm(asm.R4, 0xffff)}
	for i, r := range rules {
		next := fmt.Sprintf("next_%d", i)
		ins = append(ins, asm.JNE.Imm(asm.R4, unix.BPF_DEVCG_DEV_CHAR, next), asm.JNE.Imm(asm.R2, int32(r.major), next))
		if r.anyMinor {
			ins = append(ins, asm.Ja.Label("allow"))
		} else {
			ins = append(ins, asm.JEq.Imm(asm.R3, int32(r.minor), "allow"))
		}
		ins = append(ins, asm.Mov.Imm(asm.R0, 0).WithSymbol(next))
	}
	return append(ins, asm.Mov.Imm(asm.R0, 0), asm.Return(), asm.Mov.Imm(asm.R0, 1).WithSymbol("allow"), asm.Return())
}

// A raw cgroup attachment is held by the kernel, not by the supervisor's FD.
// It survives SIGKILL. Atomic replacement never leaves a permissive interval.
func (group *workloadCgroup) authorizeDevices(gpus []domain.InteractiveGPU) error {
	rules, err := deviceRules(gpus)
	if err != nil {
		return err
	}
	program, err := ebpf.NewProgram(&ebpf.ProgramSpec{Name: deviceProgramName, Type: ebpf.CGroupDevice, AttachType: ebpf.AttachCGroupDevice, License: "GPL", Instructions: deviceInstructions(rules)})
	if err != nil {
		return err
	}
	defer program.Close()
	directory, err := os.Open(group.path)
	if err != nil {
		return err
	}
	defer directory.Close()
	existing, err := link.QueryPrograms(link.QueryOptions{Target: int(directory.Fd()), Attach: ebpf.AttachCGroupDevice})
	if err != nil {
		return err
	}
	options := link.RawAttachProgramOptions{Target: int(directory.Fd()), Program: program, Attach: ebpf.AttachCGroupDevice, Flags: unix.BPF_F_ALLOW_MULTI}
	for _, old := range existing.Programs {
		p, e := ebpf.NewProgramFromID(old.ID)
		if e != nil {
			return e
		}
		info, e := p.Info()
		defer p.Close()
		if e != nil {
			return e
		}
		if info.Name != deviceProgramName {
			return errors.New("unexpected payload device policy")
		}
		if options.Anchor != nil {
			return errors.New("ambiguous payload device policy")
		}
		options.Anchor = link.ReplaceProgram(p)
	}
	return link.RawAttachProgram(options)
}

// Give the workload its own directory entries on the unit's private tmpfs.
// A legacy /dev/ptmx (5:2) needs a sibling devpts mount. Keep native device
// inodes as directory entries instead of turning ptmx into a file bind mount.
func preparePayloadDeviceTree() (result error) {
	var fs unix.Statfs_t
	if err := unix.Statfs("/dev", &fs); err != nil {
		return err
	}
	if fs.Type != unix.TMPFS_MAGIC || fs.Flags&unix.ST_NODEV != 0 {
		return errors.New("unexpected private device filesystem")
	}
	entries, err := os.ReadDir("/dev")
	if err != nil {
		return err
	}
	flags := uintptr(unix.MS_BIND | unix.MS_REMOUNT | unix.MS_NOSUID | unix.MS_NOEXEC)
	flags |= uintptr(fs.Flags) & uintptr(unix.MS_NOATIME|unix.MS_NODIRATIME|unix.MS_RELATIME)
	if err := unix.Mount("", "/dev", "", flags, ""); err != nil {
		return err
	}
	// The original mount is private to this namespace. Restore read-only on
	// every exit, including on the new bind mount after a successful switch.
	defer func() {
		result = errors.Join(result, unix.Mount("", "/dev", "", flags|unix.MS_RDONLY, ""))
	}()
	tree, err := os.MkdirTemp("/dev", ".xirang-payload-")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "kfd" || name == "dri" || strings.HasPrefix(name, "nvidia") || strings.HasPrefix(name, ".xirang-payload-") {
			continue
		}
		from, to := filepath.Join("/dev", name), filepath.Join(tree, name)
		if !entry.IsDir() {
			// link(2) preserves symlinks, modes and device numbers. A source
			// on a separate mount (e.g. a systemd bind) requires its own bind.
			if err := os.Link(from, to); err == nil {
				continue
			} else if !errors.Is(err, unix.EXDEV) {
				return err
			}
			if err := os.WriteFile(to, nil, 0600); err != nil {
				return err
			}
		} else if err := os.Mkdir(to, 0755); err != nil {
			return err
		}
		if err := unix.Mount(from, to, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			return fmt.Errorf("preserve private /dev/%s: %w", name, err)
		}
	}
	if err := os.Chmod(tree, 0755); err != nil {
		return err
	}
	return unix.Mount(tree, "/dev", "", unix.MS_BIND|unix.MS_REC, "")
}

// Read the effective policy for this unit. Old automatic CPU-only units have
// no snapshot and were created without GPU mounts.
func allocationDeviceConfig(id string) (NodeConfig, error) {
	var config NodeConfig
	if !domain.ValidInteractiveID(id) {
		return config, ErrInvalid
	}
	if err := readJSON(DefaultConfigPath, &config); err != nil {
		return config, err
	}
	return unitDevicePolicy(config, filepath.Join(DefaultStateDirectory, "allocations", id, "unit-gpus"))
}

func unitDevicePolicy(config NodeConfig, path string) (NodeConfig, error) {
	var bound []string
	if err := readJSON(path, &bound); errors.Is(err, os.ErrNotExist) {
		// Legacy explicit units used the configured list without a snapshot.
		if config.GPUUUIDs == nil {
			config.GPUUUIDs = []string{}
		}
		return config, nil
	} else if err != nil {
		return NodeConfig{}, err
	}
	if bound == nil {
		return NodeConfig{}, ErrInvalid
	}
	for _, id := range bound {
		if config.GPUUUIDs != nil && !slices.Contains(config.GPUUUIDs, id) {
			return NodeConfig{}, ErrConflict
		}
	}
	config.GPUUUIDs = bound
	return config, nil
}

// Only selected numbered devices exist in /dev. CUDA's discovery must not see
// inaccessible peer nodes; an environment variable alone is not isolation.
func syncGPUMounts(config NodeConfig, gpus []domain.InteractiveGPU) (result error) {
	if len(config.GPUUUIDs) == 0 {
		if len(gpus) != 0 {
			return ErrInvalid
		}
		return nil
	}
	all, err := unitGPUAddresses(config.GPUUUIDs, nil)
	if err != nil {
		return err
	}
	for _, gpu := range gpus {
		if !slices.Contains(all, gpu) {
			return errors.New("GPU identity changed before mount")
		}
	}
	// systemd PrivateDevices mounts this private tmpfs read-only. Change only
	// the /dev mount in the pinned payload namespace while no user process can
	// run; keep child mounts and the backing filesystem unchanged. Recovery
	// also restores read-only if an earlier helper died during reconciliation.
	var filesystem unix.Statfs_t
	if err := unix.Statfs("/dev", &filesystem); err != nil {
		return err
	}
	if filesystem.Type != unix.TMPFS_MAGIC || filesystem.Flags&unix.ST_NODEV != 0 {
		return errors.New("payload requires a private device-enabled tmpfs at /dev")
	}
	flags := uintptr(unix.MS_BIND | unix.MS_REMOUNT | unix.MS_NOSUID | unix.MS_NOEXEC)
	flags |= uintptr(filesystem.Flags) & uintptr(unix.MS_NOATIME|unix.MS_NODIRATIME|unix.MS_RELATIME)
	if err := unix.Mount("", "/dev", "", flags, ""); err != nil {
		return fmt.Errorf("make private device directory writable: %w", err)
	}
	defer func() {
		if err := unix.Mount("", "/dev", "", flags|unix.MS_RDONLY, ""); err != nil {
			result = errors.Join(result, fmt.Errorf("restore private device directory read-only: %w", err))
		}
	}()
	want := gpuDevicePaths(gpus)
	if slices.Contains(want, "/dev/kfd") {
		if err := ensureRenderDirectory("/dev"); err != nil {
			return err
		}
	}
	for _, path := range gpuDevicePaths(all) {
		selected := slices.Contains(want, path)
		_, statErr := os.Stat(path)
		if !selected {
			if statErr == nil {
				if err := unix.Unmount(path, 0); err != nil && !errors.Is(err, unix.EINVAL) {
					return err
				}
				if err := os.Remove(path); err != nil {
					return err
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return statErr
			}
			continue
		}
		if statErr == nil {
			var actual, source unix.Stat_t
			if err := unix.Stat(path, &actual); err != nil {
				return err
			}
			if err := unix.Stat(deviceSourcePath(path), &source); err != nil {
				return err
			}
			if actual.Mode&unix.S_IFMT == unix.S_IFCHR && actual.Rdev == source.Rdev {
				continue
			}
			// A failed bind can leave its empty placeholder. Reconcile it on
			// retry; never treat an existing regular file as a mounted device.
			if actual.Mode&unix.S_IFMT != unix.S_IFREG || actual.Size != 0 {
				return errors.New("unexpected GPU mount target")
			}
			if err := os.Remove(path); err != nil {
				return err
			}
			statErr = os.ErrNotExist
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		fd, err := unix.Open(path, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
		if err != nil {
			return err
		}
		unix.Close(fd)
		if err := unix.Mount(deviceSourcePath(path), path, "", unix.MS_BIND, ""); err != nil {
			return err
		}
	}
	return nil
}

// The parent is the workload's private device tree. Refuse to chmod a
// symlink or an inherited mount. The unit umask is 0077, so mkdir alone does
// not let the unprivileged shell traverse the directory.
func ensureRenderDirectory(root string) error {
	path := filepath.Join(root, "dri")
	if err := os.Mkdir(path, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	fd, err := unix.Open(path, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var parent, child unix.Stat_t
	if err := unix.Stat(root, &parent); err != nil {
		return err
	}
	if err := unix.Fstat(fd, &child); err != nil {
		return err
	}
	if child.Dev != parent.Dev || child.Uid != parent.Uid {
		return errors.New("unexpected private render directory")
	}
	return unix.Fchmod(fd, 0755)
}

type payloadProcess struct {
	PID       int    `json:"pid"`
	StartTime string `json:"startTime"`
}

func processStartTime(pid int) (string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	_, tail, found := strings.Cut(string(raw), ") ")
	fields := strings.Fields(tail)
	if !found || len(fields) < 20 {
		return "", errors.New("invalid process stat")
	}
	return fields[19], nil
}

// RunDeviceMounts is an isolated trusted helper. It cannot take a browser PID,
// path or mount command; all inputs are root-owned allocation records.
func RunDeviceMounts(allocationID string) error {
	if os.Geteuid() != 0 || !domain.ValidInteractiveID(allocationID) {
		return ErrInvalid
	}
	config, err := allocationDeviceConfig(allocationID)
	if err != nil {
		return err
	}
	manager := &NodeManager{directory: DefaultStateDirectory, config: config}
	directory := manager.allocationDirectory(allocationID)
	var process payloadProcess
	var target Spec
	if err := readJSON(filepath.Join(directory, "payload-process"), &process); err != nil {
		return err
	}
	if err := readJSON(filepath.Join(directory, "mount-target"), &target); err != nil {
		return err
	}
	if target.Validate() != nil || target.AllocationID != allocationID {
		return ErrInvalid
	}
	if _, err := manager.account(target.Identity); err != nil {
		return err
	}
	start, err := processStartTime(process.PID)
	if err != nil || start != process.StartTime {
		return errors.New("payload process identity changed")
	}
	cgroup, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", process.PID))
	if err != nil || !strings.HasSuffix(strings.TrimSpace(string(cgroup)), "/"+unitName(allocationID)+"/payload") {
		return errors.New("payload process is outside managed group")
	}
	fd, err := unix.Open("/proc/"+strconv.Itoa(process.PID)+"/ns/mnt", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open payload mount namespace: %w", err)
	}
	defer unix.Close(fd)
	// Opening the namespace pins it. Recheck process identity afterwards so
	// PID reuse between the first check and open cannot redirect this helper.
	start, err = processStartTime(process.PID)
	if err != nil || start != process.StartTime {
		return errors.New("payload changed while opening device namespace")
	}
	runtime.LockOSThread() // caller exits after this function, never reuse thread
	// Go threads share fs_struct. setns(CLONE_NEWNS) rejects that shared
	// state even with the required capabilities. Detach only this locked
	// helper thread before entering the pinned workload namespace.
	if err := unix.Unshare(unix.CLONE_FS); err != nil {
		return fmt.Errorf("detach device helper filesystem state: %w", err)
	}
	if err := unix.Setns(fd, unix.CLONE_NEWNS); err != nil {
		return fmt.Errorf("enter payload mount namespace: %w", err)
	}
	if err := syncGPUMounts(manager.config, target.GPUs); err != nil {
		return fmt.Errorf("reconcile payload GPU mounts: %w", err)
	}
	return nil
}

func requireGPUControlCapabilities() error {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var values [2]unix.CapUserData
	if err := unix.Capget(&header, &values[0]); err != nil {
		return err
	}
	for _, required := range []struct {
		bit  uint
		name string
	}{{unix.CAP_SYS_ADMIN, "CAP_SYS_ADMIN"}, {unix.CAP_SYS_PTRACE, "CAP_SYS_PTRACE"}, {unix.CAP_SYS_CHROOT, "CAP_SYS_CHROOT"}} {
		if values[required.bit/32].Effective&(1<<(required.bit%32)) == 0 {
			return fmt.Errorf("GPU supervisor requires effective %s", required.name)
		}
	}
	return nil
}
