// Package cpuplacement chooses CPUs for XIRANG workloads from the node's
// effective Linux CPU set. Linux CPU numbers alone do not identify cores.
package cpuplacement

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
)

const SysCPU = "/sys/devices/system/cpu"

// CoreMap identifies a physical core by its first Linux SMT sibling, which is
// unique across sockets. Retain siblings outside the caller's allowed mask:
// a neighbouring workload on one of them still occupies that physical core.
func CoreMap(sysCPU string, available []uint32) (map[uint32]uint32, error) {
	online, err := readCPUSet(filepath.Join(sysCPU, "online"))
	if err != nil {
		return nil, err
	}
	onlineIDs := make(map[uint32]bool, len(online))
	for _, cpu := range online {
		onlineIDs[cpu] = true
	}
	cores := make(map[uint32]uint32, len(available))
	for _, cpu := range available {
		if _, known := cores[cpu]; known {
			continue
		}
		siblings, err := readCPUSet(filepath.Join(sysCPU, fmt.Sprintf("cpu%d", cpu), "topology", "thread_siblings_list"))
		if err != nil {
			return nil, err
		}
		siblings = slices.DeleteFunc(siblings, func(cpu uint32) bool { return !onlineIDs[cpu] })
		if len(siblings) == 0 || !slices.Contains(siblings, cpu) {
			return nil, errors.New("inconsistent CPU sibling topology")
		}
		for _, sibling := range siblings {
			if previous, exists := cores[sibling]; exists && previous != siblings[0] {
				return nil, errors.New("overlapping CPU sibling topology")
			}
			cores[sibling] = siblings[0]
		}
	}
	return cores, nil
}

func SMT(cores map[uint32]uint32) bool {
	for cpu, first := range cores {
		if cpu != first {
			return true
		}
	}
	return false
}

func readCPUSet(path string) ([]uint32, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return domain.ParseCPUSet(strings.TrimSpace(string(raw)))
}

// Extend keeps previously bound CPUs and chooses each additional CPU using
// the actual masks of other workloads. Empty cores come first. Once every
// core is occupied, spread onto idle sibling threads before reusing a CPU.
func Extend(available, retained []uint32, count int, loads map[uint32]int, cores map[uint32]uint32) []uint32 {
	return ExtendNear(available, retained, count, loads, cores, nil)
}

// ExtendNear ranks unused physical cores before any SMT sibling, then applies
// the locality preference among equally available hardware threads.
func ExtendNear(available, retained []uint32, count int, loads map[uint32]int, cores map[uint32]uint32, ranks map[uint32]int) []uint32 {
	rankOf := func(cpu uint32) int {
		if rank, ok := ranks[cpu]; ok {
			return rank
		}
		return len(ranks)
	}
	order := slices.Clone(retained)
	coreLoad := make(map[uint32]int)
	chosen := make(map[uint32]bool, count)
	coreOf := func(cpu uint32) uint32 {
		if core, ok := cores[cpu]; ok {
			return core
		}
		return cpu
	}
	for cpu, load := range loads {
		coreLoad[coreOf(cpu)] += load
	}
	for _, cpu := range retained {
		chosen[cpu] = true
		coreLoad[coreOf(cpu)]++
	}
	// When an allocation requests thousands of threads, walking all CPUs
	// once per selection would grow quadratically. Order threads within each
	// core, then sort their prospective occupancy as one flat candidate list.
	type candidate struct {
		cpu        uint32
		coreLoad   int
		threadLoad int
	}
	byCore := make(map[uint32][]uint32)
	for _, cpu := range available {
		if !chosen[cpu] {
			core := coreOf(cpu)
			byCore[core] = append(byCore[core], cpu)
		}
	}
	ranked := make([]candidate, 0, len(available))
	for core, group := range byCore {
		slices.SortFunc(group, func(a, b uint32) int {
			return cmp.Or(cmp.Compare(loads[a], loads[b]), cmp.Compare(rankOf(a), rankOf(b)), cmp.Compare(a, b))
		})
		for rank, cpu := range group {
			ranked = append(ranked, candidate{cpu, coreLoad[core] + rank, loads[cpu]})
		}
	}
	slices.SortFunc(ranked, func(a, b candidate) int {
		if (a.coreLoad == 0) != (b.coreLoad == 0) {
			return cmp.Compare(a.coreLoad, b.coreLoad)
		}
		if (a.threadLoad == 0) != (b.threadLoad == 0) {
			return cmp.Compare(a.threadLoad, b.threadLoad)
		}
		return cmp.Or(cmp.Compare(a.coreLoad, b.coreLoad), cmp.Compare(a.threadLoad, b.threadLoad), cmp.Compare(rankOf(a.cpu), rankOf(b.cpu)), cmp.Compare(a.cpu, b.cpu))
	})
	for _, candidate := range ranked {
		if len(order) >= count {
			break
		}
		order = append(order, candidate.cpu)
	}
	return order
}
