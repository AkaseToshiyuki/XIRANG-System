package cpuplacement

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

const CgroupRoot = "/sys/fs/cgroup"
const InteractiveSlice = CgroupRoot + "/xirang.slice/xirang-interactive.slice"
const lockRoot = "/var/lib/xirang-build/locks"

var standardRoots = []string{
	CgroupRoot + "/system.slice/xirang-agent.service",
	CgroupRoot + "/system.slice/xirangd.service",
	CgroupRoot + "/xirang-agent",
	InteractiveSlice,
}

// Lock serializes selection through verification across privileged supervisors,
// the Agent and the control-plane build runner. Opening the installed private
// directory read-only also works in systemd's read-only mount namespaces.
func Lock() (release func(), err error) {
	for _, path := range []string{lockRoot, "/etc/xirang"} {
		fd, e := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_DIRECTORY, 0)
		if errors.Is(e, unix.ENOENT) || errors.Is(e, unix.EACCES) {
			continue
		}
		if e != nil {
			return nil, e
		}
		var st unix.Stat_t
		if e = unix.Fstat(fd, &st); e != nil || st.Uid != 0 || st.Mode&0007 != 0 {
			unix.Close(fd)
			continue
		}
		for {
			e = unix.Flock(fd, unix.LOCK_EX)
			if !errors.Is(e, unix.EINTR) {
				break
			}
		}
		if e != nil {
			unix.Close(fd)
			return nil, e
		}
		return func() { unix.Close(fd) }, nil
	}
	// Standalone executors may run without the installer or an interactive
	// service. They still serialize their own native workers.
	standalone.Lock()
	return standalone.Unlock, nil
}

var standalone sync.Mutex

type hostPools struct {
	Roots    []string `json:"roots,omitempty"`
	Reserved []uint32 `json:"reserved,omitempty"`
}

var controllerUID = sync.OnceValue(func() uint64 {
	account, err := user.Lookup("xirang")
	if err == nil {
		if uid, err := strconv.ParseUint(account.Uid, 10, 32); err == nil {
			return uid
		}
	}
	return ^uint64(0)
})

func validRoot(path string) bool {
	if !strings.HasPrefix(path, CgroupRoot+"/") || filepath.Clean(path) != path || strings.ContainsAny(path, "*?[\\") {
		return false
	}
	var stat unix.Stat_t
	var fs unix.Statfs_t
	return unix.Lstat(path, &stat) == nil && stat.Mode&unix.S_IFMT == unix.S_IFDIR && (stat.Uid == 0 || uint64(stat.Uid) == controllerUID()) && unix.Statfs(path, &fs) == nil && fs.Type == unix.CGROUP2_SUPER_MAGIC
}

func installedPools(name string) (hostPools, error) {
	var pools hostPools
	path := filepath.Join(lockRoot, name)
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EACCES) {
		return pools, nil
	}
	if err != nil {
		return pools, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return pools, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0022 != 0 || st.Nlink != 1 || st.Size > 65536 || (st.Uid != 0 && (name != "cpu-build-pool.json" || uint64(st.Uid) != controllerUID())) {
		return pools, errors.New("invalid XIRANG CPU pool descriptor")
	}
	if err := json.NewDecoder(io.LimitReader(file, 65536)).Decode(&pools); err != nil {
		return pools, err
	}
	pools.Roots = slices.DeleteFunc(pools.Roots, func(path string) bool { return !validRoot(path) })
	return pools, nil
}

// RegisterAgentPools shares only nonstandard kernel delegation paths and the
// reserved CPUs. Controller builds can honour root-only interactive settings
// without gaining access to accounts or other private configuration.
func RegisterAgentPools(reserved []uint32, roots ...string) error {
	if !slices.ContainsFunc(roots, validRoot) {
		return nil
	}
	return register("cpu-agent-pools.json", hostPools{roots, reserved})
}

func RegisterBuildRoot(root string) error {
	if !validRoot(root) {
		return nil
	}
	return register("cpu-build-pool.json", hostPools{Roots: []string{root}})
}

func register(name string, pools hostPools) error {
	pools.Roots = slices.DeleteFunc(slices.Clone(pools.Roots), func(s string) bool { return slices.Contains(standardRoots, s) || !validRoot(s) })
	if len(pools.Roots) == 0 && len(pools.Reserved) == 0 {
		err := os.Remove(filepath.Join(lockRoot, name))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return nil
		}
		return err
	}
	raw, err := json.Marshal(pools)
	if err != nil {
		return err
	}
	path := filepath.Join(lockRoot, name)
	if prev, err := installedPools(name); err == nil {
		data, _ := json.Marshal(prev)
		if bytes.Equal(raw, data) {
			return nil
		}
	}
	file, err := os.CreateTemp(lockRoot, ".cpu-pools-")
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return nil
	}
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(raw)
	if err == nil {
		err = file.Chmod(0644)
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// Loads counts configured logical CPU masks. An inherited, unrestricted
// legacy cgroup has no reservation. It must not consume the entire host.
// skip may name the current group when resizing.
func Loads(skip string, roots ...string) (map[uint32]int, error) {
	agent, err := installedPools("cpu-agent-pools.json")
	if err != nil {
		return nil, err
	}
	controller, err := installedPools("cpu-build-pool.json")
	if err != nil {
		return nil, err
	}
	all := slices.Clone(standardRoots)
	all = append(all, agent.Roots...)
	all = append(all, controller.Roots...)
	return LoadsIn(skip, append(all, roots...)...)
}

// LoadsIn reads only the specified delegates. Nodes without valid SMT
// topology preserve their original interactive-only neighbour selection.
func LoadsIn(skip string, roots ...string) (map[uint32]int, error) {
	loads := map[uint32]int{}
	seen := map[string]bool{}
	for _, root := range roots {
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		dirs, err := os.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, d := range dirs {
			if !d.IsDir() {
				continue
			}
			name := d.Name()
			path := filepath.Join(root, name)
			if strings.HasPrefix(name, "xirang-interactive-") && strings.HasSuffix(name, ".service") {
				path = filepath.Join(path, "payload")
			} else if !strings.HasPrefix(name, "job-") && !strings.HasPrefix(name, "build_") {
				continue
			}
			if path == skip {
				continue
			}
			cpus, err := readCPUSet(filepath.Join(path, "cpuset.cpus"))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, cpu := range cpus {
				loads[cpu]++
			}
		}
	}
	return loads, nil
}

// BindQuota applies an SMT-aware mask to a new batch job or build. Its CPU
// bandwidth remains independently controlled by cpu.max. Older nodes without
// topology or a delegated cpuset controller keep their existing bandwidth mode.
func BindQuota(group string, milliCPU int64, reserved []uint32) error {
	return bindQuota(group, milliCPU, reserved, SysCPU, Loads)
}

func bindQuota(group string, milliCPU int64, reserved []uint32, sysCPU string, loadMasks func(string, ...string) (map[uint32]int, error)) error {
	if milliCPU <= 0 {
		return errors.New("positive CPU quota required")
	}
	pool, err := quotaDelegate(group, sysCPU)
	if err != nil || !SMT(pool.Cores) {
		return err
	}
	release, err := Lock()
	if err != nil {
		return err
	}
	defer release()
	err = pool.observeReservations(group, reserved, loadMasks)
	if err != nil {
		return err
	}
	return pool.Bind(group, milliCPU, nil)
}

// QuotaPool is a snapshot of the CPUs offered by a batch delegation and the
// masks of neighbouring allocations. Hold Lock from observation to mask write.
type QuotaPool struct {
	Available []uint32
	Cores     map[uint32]uint32
	Loads     map[uint32]int
}

// ReadQuotaPool includes non-SMT systems for device-aware NUMA placement.
func ReadQuotaPool(group string, reserved []uint32, sysCPU string) (QuotaPool, error) {
	pool, err := quotaDelegate(group, sysCPU)
	if err != nil || len(pool.Available) == 0 {
		return pool, err
	}
	err = pool.observeReservations(group, reserved, Loads)
	return pool, err
}

func quotaDelegate(group, sysCPU string) (QuotaPool, error) {
	var pool QuotaPool
	available, err := readCPUSet(filepath.Join(filepath.Dir(group), "cpuset.cpus.effective"))
	if errors.Is(err, os.ErrNotExist) {
		return pool, nil
	}
	if err != nil {
		return pool, err
	}
	if _, err := os.Stat(filepath.Join(group, "cpuset.cpus")); errors.Is(err, os.ErrNotExist) {
		return pool, nil
	} else if err != nil {
		return pool, err
	}
	// When SMT data is missing, a known PCI→NUMA mapping can still guide
	// placement. Do not count unverified sibling relationships as free cores.
	pool.Available = available
	pool.Cores, _ = CoreMap(sysCPU, available)
	return pool, nil
}

func (pool *QuotaPool) observeReservations(group string, reserved []uint32, loadMasks func(string, ...string) (map[uint32]int, error)) error {
	host, err := installedPools("cpu-agent-pools.json")
	if err != nil {
		return err
	}
	pool.Available = slices.DeleteFunc(pool.Available, func(cpu uint32) bool { return slices.Contains(reserved, cpu) || slices.Contains(host.Reserved, cpu) })
	if len(pool.Available) == 0 {
		return errors.New("no schedulable CPUs for requested quota")
	}
	pool.Loads, err = loadMasks(group, filepath.Dir(group))
	return err
}

func (pool QuotaPool) Bind(group string, milliCPU int64, ranks map[uint32]int) error {
	if milliCPU <= 0 {
		return errors.New("positive CPU quota required")
	}
	if len(pool.Available) == 0 || (!SMT(pool.Cores) && len(ranks) == 0) {
		return nil
	}
	// Preserve the delegation's effective limit even when it is narrower
	// than the CPU bandwidth requested for this job.
	count := min(int((milliCPU-1)/1000+1), len(pool.Available))
	mask := domain.FormatCPUSet(ExtendNear(pool.Available, nil, count, pool.Loads, pool.Cores, ranks))
	if err := os.WriteFile(filepath.Join(group, "cpuset.cpus"), []byte(mask), 0644); err != nil {
		return err
	}
	effectiveMask, err := readCPUSet(filepath.Join(group, "cpuset.cpus.effective"))
	if err != nil {
		return err
	}
	if domain.FormatCPUSet(effectiveMask) != mask {
		return errors.New("effective CPU mask differs from the placement")
	}
	return nil
}
