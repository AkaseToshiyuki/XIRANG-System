package agent

import (
	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/cpuplacement"
	"github.com/xirang-grid/xirang/internal/domain"
)

func observeCPUPlacement(config ControlLoopConfig, executor *NativeExecutor) *xirangv1.CPUPlacementObservation {
	var batchRoot string
	if executor != nil && executor.SupportsCPUSet() {
		batchRoot = executor.cgroups.root
	}
	var terminalRoot string
	if config.interactiveManager != nil {
		terminalRoot = cpuplacement.InteractiveSlice
	}
	buildRoot := config.NativeBuild.CgroupRoot
	if !config.NativeBuild.Enabled {
		buildRoot = ""
	}
	reserved, err := domain.ParseCPUSet(config.interactiveManager.ExclusiveCPUSet())
	if err != nil {
		return &xirangv1.CPUPlacementObservation{}
	}
	sample := cpuplacement.ObservePools(batchRoot, terminalRoot, buildRoot, reserved)
	convert := func(pool *domain.CPUPool) *xirangv1.CPUPlacementPool {
		if pool == nil {
			return nil
		}
		return &xirangv1.CPUPlacementPool{Smt: pool.SMT, LogicalCpus: pool.LogicalCPUs, PhysicalCores: pool.PhysicalCores, FreePhysicalCores: pool.FreePhysicalCores}
	}
	return &xirangv1.CPUPlacementObservation{Interactive: convert(sample.Interactive), Batch: convert(sample.Batch), Build: convert(sample.Build)}
}
