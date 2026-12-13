package interactive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type cgroupSample struct {
	CPUUsageMicros, MemoryBytes uint64
	OOMKills                    uint64
	Populated                   bool
}
type workloadCgroup struct {
	path      string
	quotaCPUs []uint32 // Verified non-exclusive mask for the current allocation.
}

func prepareCgroup(ctx context.Context, spec Spec, directory string) (*workloadCgroup, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil, err
	}
	var relative string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "0::/") {
			relative = strings.TrimPrefix(line, "0::")
			break
		}
	}
	if filepath.Base(relative) == "control" {
		relative = filepath.Dir(relative)
	}
	root := filepath.Join("/sys/fs/cgroup", relative)
	if root != unitCgroupPath(spec.AllocationID) {
		return nil, errors.New("supervisor must run in its independent interactive systemd unit")
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(root, &stat); err != nil {
		return nil, err
	}
	if stat.Type != unix.CGROUP2_SUPER_MAGIC {
		return nil, errors.New("interactive unit requires cgroup v2")
	}
	control := filepath.Join(root, "control")
	if err := os.Mkdir(control, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(control, "cgroup.procs"), []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), []byte("+cpu +memory +pids +cpuset"), 0644); err != nil {
		return nil, err
	}
	path := filepath.Join(root, "payload")
	if err := os.Mkdir(path, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	// Recovery may find live payloads and a partially applied resize. Freeze
	// before touching any limit; only the supervisor's durable WAL path thaws.
	group := &workloadCgroup{path: path}
	if err := group.freezeForRecovery(ctx, directory, spec.ExpiresAt); err != nil {
		return nil, err
	}
	// No user PID is born until all hard limits have been written and verified.
	for name, value := range map[string]string{
		"cpu.max":    fmt.Sprintf("%d 100000", spec.Resources.MilliCPU*100),
		"memory.max": strconv.FormatInt(spec.Resources.MemoryBytes, 10), "memory.swap.max": "0", "memory.oom.group": "1", "pids.max": "4096",
	} {
		if err := os.WriteFile(filepath.Join(path, name), []byte(value), 0644); err != nil {
			return nil, err
		}
		actual, err := os.ReadFile(filepath.Join(path, name))
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(actual)) != value {
			return nil, fmt.Errorf("interactive cgroup %s was not applied", name)
		}
	}
	if _, err := os.Stat(filepath.Join(path, "cgroup.kill")); err != nil {
		return nil, err
	}
	return &workloadCgroup{path: path}, nil
}

func parseCounterFile(data []byte, key string) (uint64, error) {
	found := false
	var value uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != key {
			continue
		}
		if found || len(fields) != 2 {
			return 0, errors.New("invalid cgroup counter record")
		}
		var err error
		value, err = strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0, err
		}
		found = true
	}
	if !found {
		return 0, fmt.Errorf("cgroup counter %s is missing", key)
	}
	return value, nil
}

func cgroupPopulated(path string) (bool, error) {
	events, err := os.ReadFile(filepath.Join(path, "cgroup.events"))
	if err != nil {
		return false, err
	}
	populated, err := parseCounterFile(events, "populated")
	if err != nil || populated > 1 {
		return false, errors.New("invalid cgroup populated state")
	}
	return populated == 1, nil
}

func (group *workloadCgroup) Sample() (cgroupSample, error) {
	stat, err := os.ReadFile(filepath.Join(group.path, "cpu.stat"))
	if err != nil {
		return cgroupSample{}, err
	}
	cpu, err := parseCounterFile(stat, "usage_usec")
	if err != nil {
		return cgroupSample{}, err
	}
	memoryData, err := os.ReadFile(filepath.Join(group.path, "memory.current"))
	if err != nil {
		return cgroupSample{}, err
	}
	memory, err := strconv.ParseUint(strings.TrimSpace(string(memoryData)), 10, 64)
	if err != nil {
		return cgroupSample{}, err
	}
	populated, err := cgroupPopulated(group.path)
	if err != nil {
		return cgroupSample{}, err
	}
	memoryEvents, err := os.ReadFile(filepath.Join(group.path, "memory.events"))
	if err != nil {
		return cgroupSample{}, err
	}
	oomKills, err := parseCounterFile(memoryEvents, "oom_kill")
	if err != nil {
		return cgroupSample{}, err
	}
	return cgroupSample{CPUUsageMicros: cpu, MemoryBytes: memory, OOMKills: oomKills, Populated: populated}, nil
}

func (group *workloadCgroup) Kill() error {
	return os.WriteFile(filepath.Join(group.path, "cgroup.kill"), []byte("1"), 0644)
}
func (group *workloadCgroup) Freeze(frozen bool) error {
	value := "0"
	if frozen {
		value = "1"
	}
	return os.WriteFile(filepath.Join(group.path, "cgroup.freeze"), []byte(value), 0644)
}

// Check both the request and the effective state: freeze/thaw is asynchronous.
func (group *workloadCgroup) Frozen() (bool, error) {
	requested, err := os.ReadFile(filepath.Join(group.path, "cgroup.freeze"))
	if err != nil {
		return false, err
	}
	request := strings.TrimSpace(string(requested))
	if request != "0" && request != "1" {
		return false, errors.New("invalid cgroup freezer request")
	}
	effective, err := group.effectiveFrozen()
	return request == "1" || effective, err
}

func (group *workloadCgroup) effectiveFrozen() (bool, error) {
	events, err := os.ReadFile(filepath.Join(group.path, "cgroup.events"))
	if err != nil {
		return false, err
	}
	frozen, err := parseCounterFile(events, "frozen")
	if err != nil || frozen > 1 {
		return false, errors.New("invalid cgroup freezer state")
	}
	return frozen == 1, nil
}

// A restarted supervisor may find an uninterruptible payload thread. Keep
// recovery alive and service stop/expiry while awaiting a true kernel barrier.
func (group *workloadCgroup) freezeForRecovery(ctx context.Context, directory string, expiresAt time.Time) error {
	return group.waitFrozen(ctx, true, func() error {
		stop, err := allocationStopRequested(directory)
		if err != nil {
			return err
		}
		if stop || !expiresAt.After(time.Now()) {
			return group.Kill()
		}
		return nil
	})
}

func (group *workloadCgroup) waitFrozen(ctx context.Context, frozen bool, whilePending func() error) error {
	if err := group.Freeze(frozen); err != nil {
		return err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		got, err := group.effectiveFrozen()
		if err != nil || got == frozen {
			return err
		}
		if whilePending != nil {
			if err := whilePending(); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
