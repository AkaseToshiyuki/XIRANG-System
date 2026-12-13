package topology

import (
	"context"
	"errors"
	"net/netip"
	"sort"
	"strings"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/domain"
)

type ProbeNodeLister interface {
	ListNodes(context.Context) ([]domain.Node, error)
}

type ProbeInventoryReader interface {
	GetInventory(context.Context, string) (domain.NodeInventorySnapshot, error)
}

type ProbeTargetProvider struct {
	nodes       ProbeNodeLister
	inventories ProbeInventoryReader
}

const maxProbeTargets = 4096

func NewProbeTargetProvider(nodes ProbeNodeLister, inventories ProbeInventoryReader) *ProbeTargetProvider {
	return &ProbeTargetProvider{nodes: nodes, inventories: inventories}
}

func (provider *ProbeTargetProvider) NetworkProbeTargets(ctx context.Context, excludeNodeID string) ([]*xirangv1.NetworkProbeTarget, error) {
	targets, err := provider.collectProbeTargets(ctx, excludeNodeID)
	if err != nil {
		return nil, err
	}
	if len(targets) > maxProbeTargets {
		return nil, errors.New("network probe target set exceeds 4096 addresses")
	}
	return targets, nil
}

// NetworkProbeTargetsBatch reads the fleet once per refresh. Each recipient
// receives its own filtered slice of immutable targets. The next refresh
// reloads membership and interfaces after inventory or certificate changes.
func (provider *ProbeTargetProvider) NetworkProbeTargetsBatch(ctx context.Context, recipients []string) (map[string][]*xirangv1.NetworkProbeTarget, error) {
	all, err := provider.collectProbeTargets(ctx, "")
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int)
	for _, t := range all {
		counts[t.NodeId]++
	}
	batch := make(map[string][]*xirangv1.NetworkProbeTarget, len(recipients))
	for _, id := range recipients {
		n := len(all) - counts[id]
		if n > maxProbeTargets {
			continue
		}
		targets := make([]*xirangv1.NetworkProbeTarget, 0, n)
		for _, t := range all {
			if t.NodeId != id {
				targets = append(targets, t)
			}
		}
		batch[id] = targets
	}
	return batch, nil
}

func (provider *ProbeTargetProvider) collectProbeTargets(ctx context.Context, excludeNodeID string) ([]*xirangv1.NetworkProbeTarget, error) {
	nodes, err := provider.nodes.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	var targets []*xirangv1.NetworkProbeTarget
	for _, node := range nodes {
		if node.ID == excludeNodeID || node.RemovedAt != nil || node.CertificateRevokedAt != nil || node.Status == domain.NodeStatusRemoved || node.Status == domain.NodeStatusDiscovered || node.Status == domain.NodeStatusRejected || node.Status == domain.NodeStatusPendingApproval {
			continue
		}
		inventory, err := provider.inventories.GetInventory(ctx, node.ID)
		if err != nil {
			continue
		}
		for _, networkInterface := range inventory.NetworkInterfaces {
			for _, rawAddress := range networkInterface.Addresses {
				address := strings.Split(strings.TrimSpace(rawAddress), "/")[0]
				parsed, err := netip.ParseAddr(address)
				if err != nil {
					continue
				}
				parsed = parsed.Unmap()
				if parsed.IsLoopback() || parsed.IsLinkLocalUnicast() || parsed.IsMulticast() || parsed.IsUnspecified() {
					continue
				}
				targets = append(targets, &xirangv1.NetworkProbeTarget{
					NodeId: node.ID, InterfaceName: networkInterface.Name, Address: parsed.String(),
					SpeedBitsPerSecond: networkInterface.SpeedBitsPerSecond,
				})
				if excludeNodeID != "" && len(targets) > maxProbeTargets {
					return nil, errors.New("network probe target set exceeds 4096 addresses")
				}
			}
		}
	}
	sort.Slice(targets, func(left, right int) bool {
		return probeTargetKey(targets[left]) < probeTargetKey(targets[right])
	})
	return targets, nil
}

func probeTargetKey(target *xirangv1.NetworkProbeTarget) string {
	return strings.Join([]string{target.NodeId, target.InterfaceName, target.Address}, "\x00")
}
