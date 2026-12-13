package domain

import "time"

const CPUPlacementCapability = "cpu-placement-v1"

// Nodes offer this only when batch admission uses the GPU pool reported in
// their managed interactive inventory.
const BatchGPUPoolCapability = "shared-batch-gpu-pool-v1"

// CPUPlacement is a point-in-time observation of XIRANG cgroup CPU masks.
type CPUPlacement struct {
	ObservedAt  time.Time `json:"observedAt"`
	Interactive *CPUPool  `json:"interactive,omitempty"`
	Batch       *CPUPool  `json:"batch,omitempty"`
	Build       *CPUPool  `json:"build,omitempty"`
}

type CPUPool struct {
	LogicalCPUs       uint32 `json:"logicalCPUs"`
	PhysicalCores     uint32 `json:"physicalCores"`
	FreePhysicalCores uint32 `json:"freePhysicalCores"`
	SMT               bool   `json:"smt"`
}

func (pool *CPUPool) Valid() bool {
	return pool == nil || (pool.PhysicalCores > 0 && pool.PhysicalCores <= pool.LogicalCPUs &&
		pool.LogicalCPUs <= 1<<20 && pool.FreePhysicalCores <= pool.PhysicalCores && (pool.SMT || pool.LogicalCPUs == pool.PhysicalCores))
}

func (pool *CPUPool) MayShare(milliCPU int64) bool {
	return pool != nil && pool.Valid() && pool.SMT && min(milliCPU, int64(pool.LogicalCPUs)*1000) > int64(pool.FreePhysicalCores)*1000
}
