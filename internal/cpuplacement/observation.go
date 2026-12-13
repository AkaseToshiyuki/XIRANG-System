package cpuplacement

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

// A systemd slice may not exist before its first workload. Its effective CPU
// mask is inherited from the nearest instantiated ancestor.
func inheritedCPUSet(root string) ([]uint32, error) {
	for root == CgroupRoot || strings.HasPrefix(root, CgroupRoot+"/") {
		raw, err := os.ReadFile(filepath.Join(root, "cpuset.cpus.effective"))
		if err == nil {
			return domain.ParseCPUSet(strings.TrimSpace(string(raw)))
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		root = filepath.Dir(root)
	}
	return nil, os.ErrNotExist
}

func observePool(available []uint32, reserved []uint32, coreIDs map[uint32]uint32, loads map[uint32]int) *domain.CPUPool {
	blocked := make(map[uint32]bool, len(reserved))
	for _, cpu := range reserved {
		blocked[cpu] = true
	}
	threadsPerCore := map[uint32]int{}
	busy := map[uint32]bool{}
	for cpu, core := range coreIDs {
		threadsPerCore[core]++
		if loads[cpu] > 0 {
			busy[core] = true
		}
	}
	result := &domain.CPUPool{}
	physical := map[uint32]bool{}
	for _, cpu := range available {
		if blocked[cpu] {
			continue
		}
		core, ok := coreIDs[cpu]
		if !ok {
			return nil
		}
		result.LogicalCPUs++
		if !physical[core] {
			physical[core] = true
			result.PhysicalCores++
			if !busy[core] {
				result.FreePhysicalCores++
			}
			if threadsPerCore[core] > 1 {
				result.SMT = true
			}
		}
	}
	if result.LogicalCPUs == 0 {
		return nil
	}
	return result
}

// ObservePools samples the effective masks of the configured workload roots.
func ObservePools(batchRoot, terminalRoot, buildRoot string, reserved []uint32) *domain.CPUPlacement {
	result := &domain.CPUPlacement{ObservedAt: time.Now().UTC()}
	if batchRoot == "" && terminalRoot == "" && buildRoot == "" {
		return result
	}
	raw, err := os.ReadFile(filepath.Join(SysCPU, "online"))
	if err != nil {
		return result
	}
	online, err := domain.ParseCPUSet(strings.TrimSpace(string(raw)))
	if err != nil {
		return result
	}
	coreIDs, err := CoreMap(SysCPU, online)
	if err != nil {
		return result
	}
	// Offline siblings do not make a single-threaded core an active SMT core.
	for cpu := range coreIDs {
		if _, ok := slices.BinarySearch(online, cpu); !ok {
			delete(coreIDs, cpu)
		}
	}
	loads, err := Loads("", batchRoot, buildRoot, terminalRoot)
	if err != nil {
		return result
	}
	host, err := installedPools("cpu-agent-pools.json")
	if err != nil {
		return result
	}
	reserved = append(slices.Clone(reserved), host.Reserved...)
	readPool := func(root string) *domain.CPUPool {
		var available []uint32
		var err error
		if root == "" {
			return nil
		}
		if root == terminalRoot {
			available, err = inheritedCPUSet(root)
		} else {
			available, err = readCPUSet(filepath.Join(root, "cpuset.cpus.effective"))
		}
		if err != nil {
			return nil
		}
		return observePool(available, reserved, coreIDs, loads)
	}
	result.Batch = readPool(batchRoot)
	result.Interactive = readPool(terminalRoot)
	result.Build = readPool(buildRoot)
	return result
}
