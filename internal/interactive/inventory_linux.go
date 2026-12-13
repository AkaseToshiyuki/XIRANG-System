package interactive

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/cpuplacement"
	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/rocm"
)

func discoverGPUs(allowed []string) ([]domain.InteractiveGPU, error) {
	return discoverGPUAddresses(allowed, nil)
}

func discoverGPUAddresses(allowed []string, addresses map[string]string) ([]domain.InteractiveGPU, error) {
	return discoverGPUAddressesAt("/proc/driver/nvidia/gpus", rocm.SysKFD, rocm.SysDRM, allowed, addresses)
}

func discoverGPUAddressesAt(nvRoot, kfdRoot, drmRoot string, allowed []string, addresses map[string]string) ([]domain.InteractiveGPU, error) {
	var nv, amd []string
	if allowed != nil {
		nv = []string{}
		amd = []string{}
	}
	for _, id := range allowed {
		if strings.HasPrefix(id, "AMD-") {
			amd = append(amd, id)
		} else {
			nv = append(nv, id)
		}
	}
	// A failed automatic probe omits that driver from the pool. An explicit
	// configuration must resolve every identity on its requested driver.
	pool, err := discoverDriverGPUs(nvRoot, nv, addresses)
	if err != nil {
		if allowed != nil {
			return nil, err
		}
		slog.Warn("GPU driver excluded from automatic discovery", "driver", "NVIDIA", "error", err)
	}
	if amd != nil && len(amd) == 0 {
		return pool, nil
	}
	cards, err := rocm.Discover(kfdRoot, drmRoot)
	if err != nil {
		if allowed != nil {
			return nil, err
		}
		slog.Warn("GPU driver excluded from automatic discovery", "driver", "AMD KFD", "error", err)
	}
	for _, card := range cards {
		if amd != nil && !slices.Contains(amd, card.GPU.UUID) {
			continue
		}
		pool = append(pool, card.GPU)
		if addresses != nil {
			addresses[card.GPU.UUID] = card.PCI
		}
	}
	if allowed != nil {
		index := map[string]domain.InteractiveGPU{}
		for _, g := range pool {
			index[g.UUID] = g
		}
		pool = nil
		for _, id := range allowed {
			g, ok := index[id]
			if !ok {
				return nil, errors.New("configured GPU missing or repeated")
			}
			delete(index, id)
			pool = append(pool, g)
		}
	}
	return pool, nil
}

func discoverDriverGPUs(directory string, allowed []string, pciByUUID map[string]string) ([]domain.InteractiveGPU, error) {
	if allowed != nil && len(allowed) == 0 {
		return []domain.InteractiveGPU{}, nil
	}
	paths, err := filepath.Glob(filepath.Join(directory, "*", "information"))
	if err != nil {
		return nil, err
	}
	inventory := map[string]domain.InteractiveGPU{}
	minors := map[uint32]bool{}
	addresses := map[string]string{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		fields := map[string]string{}
		for _, line := range strings.Split(string(data), "\n") {
			k, v, ok := strings.Cut(line, ":")
			if ok {
				fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		uuid := fields["GPU UUID"]
		if allowed != nil && !slices.Contains(allowed, uuid) {
			continue
		}
		minor, err := strconv.ParseUint(fields["Device Minor"], 10, 32)
		if err != nil || !strings.HasPrefix(uuid, "GPU-") || !domain.ValidGPUUUID(uuid) {
			return nil, errors.New("NVIDIA GPU identity unavailable")
		}
		if _, duplicate := inventory[uuid]; duplicate || minors[uint32(minor)] {
			return nil, errors.New("duplicate NVIDIA GPU identity")
		}
		if pciByUUID != nil {
			// Publish addresses only once every identity for the driver has
			// passed validation, including duplicate detection.
			addresses[uuid] = filepath.Base(filepath.Dir(path))
		}
		minors[uint32(minor)] = true
		inventory[uuid] = domain.InteractiveGPU{UUID: uuid, Minor: uint32(minor)}
	}
	out := []domain.InteractiveGPU{}
	if allowed == nil {
		for _, gpu := range inventory {
			out = append(out, gpu)
		}
		slices.SortFunc(out, func(a, b domain.InteractiveGPU) int { return cmp.Compare(a.Minor, b.Minor) })
	} else {
		for _, uuid := range allowed {
			gpu, ok := inventory[uuid]
			if !ok || slices.Contains(out, gpu) {
				return nil, errors.New("configured GPU missing or repeated")
			}
			out = append(out, gpu)
		}
	}
	for _, gpu := range out {
		if pciByUUID != nil {
			pciByUUID[gpu.UUID] = addresses[gpu.UUID]
		}
	}
	return out, nil
}

func discoverCores(configured string) ([][]uint32, error) {
	cpus, err := domain.ParseCPUSet(configured)
	if err != nil {
		return nil, err
	}
	onlineText, err := os.ReadFile("/sys/devices/system/cpu/online")
	if err != nil {
		return nil, err
	}
	online, err := domain.ParseCPUSet(strings.TrimSpace(string(onlineText)))
	if err != nil {
		return nil, err
	}
	seen := map[uint32]bool{}
	cores := [][]uint32{}
	for _, cpu := range cpus {
		if seen[cpu] {
			continue
		}
		if !slices.Contains(online, cpu) {
			return nil, errors.New("configured exclusive CPU is offline")
		}
		data, err := os.ReadFile(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/topology/thread_siblings_list", cpu))
		if err != nil {
			return nil, err
		}
		siblings, err := domain.ParseCPUSet(strings.TrimSpace(string(data)))
		if err != nil {
			return nil, err
		}
		for _, sibling := range siblings {
			if !slices.Contains(cpus, sibling) || !slices.Contains(online, sibling) {
				return nil, errors.New("exclusive pool must include every online SMT sibling")
			}
			seen[sibling] = true
		}
		cores = append(cores, siblings)
	}
	if len(cpus) > 0 && len(cpus) == len(online) {
		return nil, errors.New("exclusive pool must leave CPUs for host services")
	}
	return cores, nil
}

// A stale explicit device list must not prevent CPU-only terminals from
// starting. Never widen the allowlist or substitute a different GPU.
func (manager *NodeManager) terminalGPUs(addresses map[string]string) []domain.InteractiveGPU {
	pool, err := hostGPUAddresses(manager.config.GPUUUIDs, addresses)
	if err != nil {
		slog.Warn("interactive GPU pool unavailable; advertising CPU only", "error", err)
		clear(addresses)
		return nil
	}
	return pool
}

func (manager *NodeManager) ResourceInventory() (domain.InteractiveInventory, error) {
	inventory := domain.InteractiveInventory{Version: 2, ObservedAt: time.Now().UTC()}
	var err error
	pciByUUID := map[string]string{}
	inventory.GPUs = manager.terminalGPUs(pciByUUID)
	inventory.Cores, err = discoverCores(manager.config.ExclusiveCPUs)
	if err != nil {
		return inventory, err
	}
	if len(inventory.Cores) > 0 {
		if _, err := os.Stat("/sys/fs/cgroup/xirang-interactive.slice/cpuset.cpus.exclusive"); err != nil {
			// A not-yet-created slice is normal, but the kernel must expose the v2
			// exclusive-partition interface on an existing non-root cgroup.
			if _, err := os.Stat("/sys/fs/cgroup/system.slice/cpuset.cpus.exclusive"); err != nil {
				return inventory, errors.New("kernel exclusive CPU partitions unavailable")
			}
		}
	}
	for _, account := range manager.config.Accounts {
		if account.StorageProjectID != 0 {
			if _, err := inspectWorkspaceQuota(account); err != nil {
				return inventory, err
			}
			inventory.StorageOwners = append(inventory.StorageOwners, account.Identity.OwnerID)
		}
	}
	entries, err := os.ReadDir(filepath.Join(manager.directory, "accounts"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return inventory, err
	}
	for _, e := range entries {
		owner, ok := strings.CutSuffix(e.Name(), ".project")
		if !ok {
			continue
		}
		if !domain.ValidInteractiveID(owner) {
			return inventory, ErrInvalid
		}
		var i domain.InteractiveIdentity
		err := readJSON(filepath.Join(manager.directory, "accounts", owner+".active"), &i)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return inventory, err
		}
		a, err := manager.account(i)
		if err != nil {
			return inventory, err
		}
		if _, err := inspectWorkspaceQuota(a); err != nil {
			return inventory, err
		}
		if !slices.Contains(inventory.StorageOwners, owner) {
			inventory.StorageOwners = append(inventory.StorageOwners, owner)
		}
	}
	topo := cpuplacement.HostLocality("/sys")
	var free map[int]int
	if len(topo.CPUs) > 0 {
		var reserved []uint32
		for _, core := range inventory.Cores {
			reserved = append(reserved, core...)
		}
		free = cpuplacement.InteractiveFreeCores(reserved, topo)
	}
	addInventoryLocality(&inventory, "/sys", topo, pciByUUID, free)
	return inventory, inventory.Validate()
}

// Advertise only whole GPUs available to XIRANG. Existing managed clients are
// accounted for by the controller's leases; external clients have no lease.
func (manager *NodeManager) SchedulableGPUs(ctx context.Context, pool []domain.InteractiveGPU, managedBatch func(string, string) bool) ([]domain.InteractiveGPU, error) {
	return availableGPUs(ctx, pool, func(cgroup, uuid string) bool {
		return isInteractiveGPUClient(cgroup, "") || (managedBatch != nil && managedBatch(cgroup, uuid))
	})
}

// IdleBatchGPUs restricts native jobs to the configured node pool and excludes
// every existing compute client, including other XIRANG workers. A standalone
// batch executor without terminal configuration uses all detected whole GPUs.
func (manager *NodeManager) IdleBatchGPUs(ctx context.Context, pool []domain.InteractiveGPU) ([]domain.InteractiveGPU, error) {
	if manager != nil && manager.config.GPUUUIDs != nil {
		pool = slices.DeleteFunc(slices.Clone(pool), func(g domain.InteractiveGPU) bool { return !slices.Contains(manager.config.GPUUUIDs, g.UUID) })
	}
	return availableGPUs(ctx, pool, nil)
}

func availableGPUs(ctx context.Context, pool []domain.InteractiveGPU, allowManaged func(string, string) bool) ([]domain.InteractiveGPU, error) {
	var nv, amd []domain.InteractiveGPU
	for _, g := range pool {
		if g.ResourceName() == domain.AMDResource {
			amd = append(amd, g)
		} else {
			nv = append(nv, g)
		}
	}
	nv, nvErr := availableNVIDIA(ctx, nv, allowManaged)
	if len(amd) == 0 {
		return nv, nvErr
	}
	cards, err := rocm.Discover(rocm.SysKFD, rocm.SysDRM)
	if err != nil {
		return nv, errors.Join(nvErr, err)
	}
	free, err := availableAMD(ctx, amd, cards, rocm.SysKFD, "/proc", allowManaged)
	return append(nv, free...), errors.Join(nvErr, err)
}

func availableAMD(ctx context.Context, pool []domain.InteractiveGPU, cards []rocm.Device, kfd, proc string, allowManaged func(string, string) bool) ([]domain.InteractiveGPU, error) {
	busy, err := rocm.Busy(ctx, kfd, proc, cards, allowManaged)
	if err != nil {
		return nil, err
	}
	known := map[domain.InteractiveGPU]bool{}
	for _, d := range cards {
		known[d.GPU] = true
	}
	var free []domain.InteractiveGPU
	for _, d := range pool {
		if known[d] && !busy[d.UUID] {
			free = append(free, d)
		}
	}
	return free, nil
}

func availableNVIDIA(ctx context.Context, pool []domain.InteractiveGPU, allowManaged func(string, string) bool) ([]domain.InteractiveGPU, error) {
	if len(pool) == 0 {
		return nil, nil
	}
	modes, err := runSystemd(ctx, "/usr/bin/nvidia-smi", "--query-gpu=uuid,mig.mode.current", "--format=csv,noheader,nounits")
	if err != nil {
		return nil, err
	}
	apps, err := runSystemd(ctx, "/usr/bin/nvidia-smi", "--query-compute-apps=gpu_uuid,pid", "--format=csv,noheader,nounits")
	if err != nil {
		return nil, err
	}
	if len(modes) >= 8192 || len(apps) >= 8192 {
		return nil, errors.New("GPU process or mode inventory exceeded bounded output")
	}
	return filterWholeGPUs(pool, string(modes), string(apps), allowManaged, os.ReadFile)
}

func filterWholeGPUs(pool []domain.InteractiveGPU, modes, apps string, allowManaged func(string, string) bool, readFile func(string) ([]byte, error)) ([]domain.InteractiveGPU, error) {
	available := map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimSpace(modes), "\n") {
		uuid, mode, ok := strings.Cut(line, ",")
		if !ok {
			return nil, errors.New("GPU mode inventory malformed")
		}
		mode = strings.TrimSpace(mode)
		available[strings.TrimSpace(uuid)] = mode == "Disabled" || mode == "[N/A]" || mode == "N/A"
	}
	for line := range strings.SplitSeq(strings.TrimSpace(apps), "\n") {
		if line == "" {
			continue
		}
		uuid, pidText, ok := strings.Cut(line, ",")
		if !ok {
			return nil, errors.New("GPU process inventory malformed")
		}
		uuid = strings.TrimSpace(uuid)
		if !available[uuid] {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(pidText))
		if err != nil || pid <= 0 {
			return nil, errors.New("invalid GPU process ID")
		}
		if allowManaged == nil {
			available[uuid] = false
			continue
		}
		cgroup, err := readFile(fmt.Sprintf("/proc/%d/cgroup", pid))
		if errors.Is(err, os.ErrNotExist) {
			// Includes a process hidden from this namespace. Recheck on next report.
			available[uuid] = false
			continue
		}
		if err != nil {
			return nil, err
		}
		if !allowManaged(strings.TrimSpace(string(cgroup)), uuid) {
			available[uuid] = false
		}
	}
	result := make([]domain.InteractiveGPU, 0, len(pool))
	for _, gpu := range pool {
		if available[gpu.UUID] {
			result = append(result, gpu)
		}
	}
	return result, nil
}

func isInteractiveGPUClient(cgroup, allocation string) bool {
	path, managed := strings.CutPrefix(cgroup, "0::/xirang.slice/xirang-interactive.slice/xirang-interactive-")
	id, payload := strings.CutSuffix(path, ".service/payload")
	return managed && payload && domain.ValidInteractiveID(id) && (allocation == "" || allocation == id)
}

// Recheck occupancy on admission, even when the controller has fresh inventory.
func (manager *NodeManager) verifyGPUAvailability(ctx context.Context, spec Spec) error {
	free, err := availableGPUs(ctx, spec.GPUs, func(cgroup, _ string) bool { return isInteractiveGPUClient(cgroup, spec.AllocationID) })
	if err != nil {
		return err
	}
	if len(free) != len(spec.GPUs) {
		return errors.New("requested GPU unavailable for whole-device allocation")
	}
	return nil
}

func (manager *NodeManager) verifyReleasedGPUContexts(ctx context.Context, before, after []domain.InteractiveGPU) error {
	removed := []string{}
	var removedAMD []domain.InteractiveGPU
	for _, gpu := range before {
		if !slices.Contains(after, gpu) {
			if gpu.ResourceName() == domain.AMDResource {
				removedAMD = append(removedAMD, gpu)
			} else {
				removed = append(removed, gpu.UUID)
			}
		}
	}
	if len(removedAMD) > 0 {
		free, err := availableGPUs(ctx, removedAMD, nil)
		if err != nil {
			return err
		}
		if len(free) != len(removedAMD) {
			return errors.New("AMD GPU context remains active or device unavailable")
		}
	}
	if len(removed) == 0 {
		return nil
	}
	output, err := runSystemd(ctx, "/usr/bin/nvidia-smi", "--id="+strings.Join(removed, ","), "--query-compute-apps=gpu_uuid,pid", "--format=csv,noheader,nounits")
	if err != nil {
		return err
	}
	if len(output) >= 8192 {
		return errors.New("GPU process inventory exceeded bounded output")
	}
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if line == "" {
			continue
		}
		uuid, pid, ok := strings.Cut(line, ",")
		if !ok {
			return errors.New("GPU context inventory malformed")
		}
		if _, err := strconv.ParseUint(strings.TrimSpace(pid), 10, 32); err != nil {
			return err
		}
		if slices.Contains(removed, strings.TrimSpace(uuid)) {
			return errors.New("GPU compute context remains active; release it before shrinking")
		}
	}
	return nil
}
