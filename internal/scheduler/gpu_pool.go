package scheduler

import (
	"maps"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

// Use a fresh, negotiated observation as an upper bound on free devices of
// each requested vendor. Every lease is subtracted once, including jobs that
// have been admitted but haven't opened the device yet.
func availableForJob(node domain.Node, job domain.Job) (domain.ResourceVector, error) {
	available, err := node.Allocatable.Subtract(node.Allocated)
	requested := job.Task.Resources.Devices
	if err != nil || job.IsInteractive() || (requested[domain.NVIDIAResource] == 0 && requested[domain.AMDResource] == 0) {
		return available, err
	}
	pool := node.InteractiveResources
	if !containsText(node.Capabilities, domain.BatchGPUPoolCapability) || !containsText(node.Capabilities, domain.InteractiveResourcesCapability) {
		return available, nil
	}
	// A node that advertises live occupancy can have external GPU clients.
	// Wait for a usable sample instead of scheduling against raw hardware counts.
	if !pool.FreshAt(time.Now()) || pool.Version != 2 {
		for name := range requested {
			if domain.IsComputeGPUResource(name) {
				delete(available.Devices, name)
			}
		}
		return available, nil
	}
	var nodes map[uint32]bool
	if job.Task.Placement.NUMANodes != "" {
		var ok bool
		nodes, ok = expandLinuxIDList(job.Task.Placement.NUMANodes)
		if !ok {
			return domain.ResourceVector{}, ErrInvalidJob
		}
	}
	total, eligible := map[string]int64{}, map[string]int64{}
	for _, gpu := range pool.GPUs {
		resource := gpu.ResourceName()
		total[resource]++
		nodeID, known := pool.GPUNUMANodes[gpu.UUID]
		if len(nodes) == 0 || (known && nodes[nodeID]) {
			eligible[resource]++
		}
	}
	for name := range requested {
		if domain.IsComputeGPUResource(name) {
			free := max(0, total[name]-node.Allocated.Devices[name])
			available.Devices[name] = min(available.Devices[name], free, eligible[name])
		}
	}
	return available, nil
}

// The batch protocol does not reserve specific card identities. Its pool
// may overlap a terminal reservation that has not opened its device yet.
func accountForTerminalGPULeases(candidates []domain.Node, held map[string]map[string]bool) {
	for i := range candidates {
		n := &candidates[i]
		if len(held[n.ID]) == 0 {
			continue
		}
		devices := maps.Clone(n.Allocated.Devices)
		for resource := range held[n.ID] {
			if capacity := n.Allocatable.Devices[resource]; capacity > 0 {
				if devices == nil {
					devices = map[string]int64{}
				}
				devices[resource] = capacity
			}
		}
		n.Allocated.Devices = devices
	}
}
