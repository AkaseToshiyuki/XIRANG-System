package interactive

import (
	"maps"
	"slices"

	"github.com/xirang-grid/xirang/internal/cpuplacement"
	"github.com/xirang-grid/xirang/internal/domain"
)

func gpuCandidates(sysRoot string, topo cpuplacement.Locality, gpus []domain.InteractiveGPU, addresses map[string]string) []cpuplacement.DeviceCandidate {
	var candidates []cpuplacement.DeviceCandidate
	for _, g := range gpus {
		candidates = append(candidates, cpuplacement.PCIDevice(sysRoot, g.UUID, addresses[g.UUID], topo))
	}
	return candidates
}

func addInventoryLocality(inv *domain.InteractiveInventory, sysRoot string, topo cpuplacement.Locality, addresses map[string]string, free map[int]int) {
	groups := map[int][]uint32{}
	for cpu, node := range topo.CPUs {
		groups[node] = append(groups[node], cpu)
	}
	for node := range topo.Distances {
		if _, found := groups[node]; !found {
			groups[node] = nil // memory- or device-only NUMA node
		}
	}
	for _, node := range slices.Sorted(maps.Keys(groups)) {
		record := domain.InteractiveNUMADomain{ID: uint32(node), CPUs: domain.FormatCPUSet(groups[node])}
		if id, ok := topo.Sockets[node]; ok {
			value := uint32(id)
			record.Socket = &value
		}
		if free != nil {
			value := uint32(free[node])
			record.FreeQuotaCores = &value
		}
		for dest, d := range topo.Distances[node] {
			if _, ok := groups[dest]; !ok {
				continue
			}
			if record.Distances == nil {
				record.Distances = map[uint32]uint32{}
			}
			record.Distances[uint32(dest)] = uint32(d)
		}
		inv.NUMADomains = append(inv.NUMADomains, record)
	}
	for _, gpu := range gpuCandidates(sysRoot, topo, inv.GPUs, addresses) {
		if a := gpu.Affinity; a != (domain.PCIAffinity{}) {
			if inv.GPUAffinity == nil {
				inv.GPUAffinity = map[string]domain.PCIAffinity{}
			}
			inv.GPUAffinity[gpu.ID] = a
		}
		if _, known := groups[gpu.Node]; known {
			if inv.GPUNUMANodes == nil {
				inv.GPUNUMANodes = map[string]uint32{}
			}
			inv.GPUNUMANodes[gpu.ID] = uint32(gpu.Node)
		}
	}
}
