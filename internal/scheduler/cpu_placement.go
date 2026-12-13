package scheduler

import (
	"context"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

type CPUPlacementWarning struct {
	NodeID            string `json:"nodeId"`
	Name              string `json:"name"`
	FreePhysicalCores uint32 `json:"freePhysicalCores"`
}

// PreviewCPUSharing never reserves capacity. Report candidate-specific
// warnings so a queued, gang or array submission does not imply a binding.
func (coordinator *Coordinator) PreviewCPUSharing(ctx context.Context, task domain.TaskSpec) ([]CPUPlacementWarning, error) {
	if coordinator.nodes == nil {
		return []CPUPlacementWarning{}, nil
	}
	nodes, err := coordinator.nodes.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	return cpuSharingCandidates(nodes, task, coordinator.now()), nil
}

func cpuSharingCandidates(nodes []domain.Node, task domain.TaskSpec, now time.Time) []CPUPlacementWarning {
	warnings := []CPUPlacementWarning{}
	for _, node := range nodes {
		placement := node.CPUPlacement
		if placement == nil || placement.ObservedAt.After(now.Add(time.Minute)) || now.Sub(placement.ObservedAt) > 2*time.Minute ||
			!placement.Batch.MayShare(task.Resources.MilliCPU) || !NodeFitsJob(node, domain.Job{Task: task}) {
			continue
		}
		name := node.DisplayName
		if name == "" {
			name = node.Name
		}
		warnings = append(warnings, CPUPlacementWarning{NodeID: node.ID, Name: name, FreePhysicalCores: placement.Batch.FreePhysicalCores})
	}
	return warnings
}
