package cpuplacement

import (
	"cmp"
	"maps"
	"slices"
	"strings"
)

// RankDevicePools satisfies each driver pool separately. Already selected
// devices anchor subsequent choices, including cards kept during a resize.
// A missing or ambiguous identity cannot fulfill a reservation.
func RankDevicePools(groups map[string][]DeviceCandidate, quantities map[string]int64, retained []DeviceCandidate, cpuCount int, free map[int]int, topo Locality) []DeviceCandidate {
	resourceFor := map[string]string{}
	available := map[string]int{}
	for resource := range quantities {
		for _, d := range groups[resource] {
			if d.ID == "" {
				return nil
			}
			if previous, exists := resourceFor[d.ID]; exists {
				if previous != resource {
					return nil
				}
				continue
			}
			resourceFor[d.ID] = resource
			available[resource]++
		}
		if quantities[resource] <= 0 || quantities[resource] > int64(available[resource]) {
			return nil
		}
	}
	remaining := maps.Clone(quantities)
	held := map[string]bool{}
	var keptIDs []string
	for _, d := range retained {
		resource := resourceFor[d.ID]
		if held[d.ID] || remaining[resource] <= 0 {
			return nil
		}
		remaining[resource]--
		held[d.ID] = true
		keptIDs = append(keptIDs, d.ID)
	}
	if len(quantities) > 1 {
		groups = commonDeviceBranch(groups, quantities, held, cpuCount, free, topo)
	}
	order := slices.Sorted(maps.Keys(quantities))
	slices.SortStableFunc(order, func(a, b string) int {
		return cmp.Compare(int64(available[a])-quantities[a], int64(available[b])-quantities[b])
	})
	selected := slices.Clone(retained)
	for _, resource := range order {
		if remaining[resource] == 0 {
			continue
		}
		count := len(selected) + int(remaining[resource])
		choices := append(slices.Clone(selected), groups[resource]...)
		selected = RankDevices(choices, keptIDs, count, cpuCount, free, topo)
		if len(selected) != count {
			return nil
		}
		for _, d := range selected[len(keptIDs):] {
			keptIDs = append(keptIDs, d.ID)
		}
	}
	return selected
}

// Check whether all requested types fit together before choosing the first
// card. Two equally large driver pools can overlap on only one socket.
func commonDeviceBranch(groups map[string][]DeviceCandidate, quantities map[string]int64, held map[string]bool, cpuCount int, free map[int]int, topo Locality) map[string][]DeviceCandidate {
	type branch struct {
		pools map[string][]DeviceCandidate
		kept  int
		depth int
	}
	branches := map[pciBranch]*branch{}
	for resource := range quantities {
		seen := map[string]bool{}
		for _, d := range groups[resource] {
			if seen[d.ID] || d.Node < 0 || len(free) > 0 && free[d.Node] < cpuCount {
				continue
			}
			seen[d.ID] = true
			if len(topo.AvailableCores) > 0 && d.Affinity.LocalCPUs != "" && topo.freeNearDevice(d.Affinity.LocalCPUs) < cpuCount {
				continue
			}
			// The empty path represents all cards in this NUMA domain.
			for depth, path := range append([]string{""}, pathPrefixes(d.Affinity.PCIPath)...) {
				key := pciBranch{node: d.Node, path: path}
				b := branches[key]
				if b == nil {
					b = &branch{pools: map[string][]DeviceCandidate{}, depth: depth}
					branches[key] = b
				}
				b.pools[resource] = append(b.pools[resource], d)
				if held[d.ID] {
					b.kept++
				}
			}
		}
	}
	var best *branch
	var bestKey pciBranch
	for key, b := range branches {
		if b.kept != len(held) || len(b.pools) != len(quantities) {
			continue
		}
		fits := true
		for resource, n := range quantities {
			if int64(len(b.pools[resource])) < n {
				fits = false
				break
			}
		}
		if fits && (best == nil || cmp.Or(cmp.Compare(b.depth, best.depth), cmp.Compare(bestKey.node, key.node), strings.Compare(bestKey.path, key.path)) > 0) {
			best, bestKey = b, key
		}
	}
	if best != nil {
		return best.pools
	}
	return groups
}
