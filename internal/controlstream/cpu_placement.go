package controlstream

import (
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/domain"
)

func cpuPlacementFromHeartbeat(raw *xirangv1.CPUPlacementObservation, observed, received time.Time) (*domain.CPUPlacement, bool) {
	convert := func(pool *xirangv1.CPUPlacementPool) *domain.CPUPool {
		if pool == nil {
			return nil
		}
		return &domain.CPUPool{SMT: pool.Smt, LogicalCPUs: pool.LogicalCpus, PhysicalCores: pool.PhysicalCores, FreePhysicalCores: pool.FreePhysicalCores}
	}
	observation := &domain.CPUPlacement{ObservedAt: observed.UTC(), Interactive: convert(raw.Interactive), Batch: convert(raw.Batch), Build: convert(raw.Build)}
	if observed.IsZero() || observed.After(received.Add(time.Minute)) {
		// Heartbeats keep working on a node with clock skew. Omit its time-sensitive advice.
		return &domain.CPUPlacement{ObservedAt: received.UTC()}, true
	}
	return observation, observation.Interactive.Valid() && observation.Batch.Valid() && observation.Build.Valid()
}
