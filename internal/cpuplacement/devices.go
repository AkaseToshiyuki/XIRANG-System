package cpuplacement

import (
	"cmp"
	"slices"
)

// RankDevices chooses from the caller's already eligible, unleased devices.
// A valid retained identity always wins. For new assignments, try each NUMA
// node as an anchor, both packed and (if necessary) spread over free cores.
func RankDevices(candidates []DeviceCandidate, retained []string, count, cpuCount int, freeCores map[int]int, topo Locality) []DeviceCandidate {
	if count <= 0 {
		return nil
	}
	byID := make(map[string]DeviceCandidate, len(candidates))
	for _, device := range candidates {
		if device.ID != "" {
			byID[device.ID] = device
		}
	}
	count = min(count, len(byID))
	var keep []DeviceCandidate
	for _, id := range retained {
		if d, ok := byID[id]; ok {
			keep = append(keep, d)
			delete(byID, id)
		}
		if len(keep) == count {
			return keep
		}
	}
	nodes := map[int]bool{}
	var rest []DeviceCandidate
	for _, d := range candidates {
		if _, ok := byID[d.ID]; !ok {
			continue
		}
		delete(byID, d.ID)
		rest = append(rest, d)
		if d.Node >= 0 {
			nodes[d.Node] = true
		}
	}
	for _, d := range keep {
		if d.Node >= 0 {
			nodes[d.Node] = true
		}
	}
	var localFree map[string]int
	if len(topo.AvailableCores) > 0 {
		localFree = make(map[string]int, len(candidates))
		for _, gpu := range candidates {
			localFree[gpu.ID] = min(cpuCount, topo.freeNearDevice(gpu.Affinity.LocalCPUs))
		}
	}
	orderByPCI(rest, keep, count, localFree)
	if len(nodes) == 0 {
		return append(keep, rest[:count-len(keep)]...)
	}
	anchors := make([]int, 0, len(nodes))
	for id := range nodes {
		anchors = append(anchors, id)
	}
	slices.Sort(anchors)
	var best []DeviceCandidate
	var bestScore deviceScore
	for _, anchor := range anchors {
		near := slices.Clone(rest)
		slices.SortStableFunc(near, func(a, b DeviceCandidate) int {
			return cmp.Or(cmp.Compare(topo.distance(anchor, a.Node), topo.distance(anchor, b.Node)), cmp.Compare(a.Node, b.Node))
		})
		packed := append(slices.Clone(keep), near[:count-len(keep)]...)
		consider := func(plan []DeviceCandidate) deviceScore {
			score := scoreDevices(plan, anchor, cpuCount, freeCores, localFree, topo)
			if best == nil || score.compare(bestScore) < 0 {
				best, bestScore = plan, score
			}
			return score
		}
		if consider(packed).shortfall == 0 || count == 1 {
			continue
		}
		plan := slices.Clone(keep)
		if len(plan) == 0 {
			plan = append(plan, near[0])
		}
		covered, selected := map[int]bool{}, map[string]bool{}
		capacity := 0
		add := func(d DeviceCandidate) {
			selected[d.ID] = true
			if !covered[d.Node] && d.Node >= 0 {
				capacity += freeCores[d.Node]
				covered[d.Node] = true
			}
		}
		for _, d := range plan {
			add(d)
		}
		byCapacity := slices.Clone(near)
		slices.SortStableFunc(byCapacity, func(a, b DeviceCandidate) int { return cmp.Compare(freeCores[b.Node], freeCores[a.Node]) })
		for _, d := range byCapacity {
			if capacity >= cpuCount || len(plan) == count {
				break
			}
			if !covered[d.Node] && d.Node >= 0 && freeCores[d.Node] > 0 {
				plan = append(plan, d)
				add(d)
			}
		}
		for _, d := range near {
			if len(plan) == count {
				break
			}
			if !selected[d.ID] {
				plan = append(plan, d)
				add(d)
			}
		}
		consider(plan)
	}
	return best
}

type deviceScore struct{ unknown, shortfall, domains, cpuDistance, farthest, distance, localFree, sharedBridges int }

func scoreDevices(devices []DeviceCandidate, anchor, cpus int, free map[int]int, localFree map[string]int, topo Locality) deviceScore {
	score := deviceScore{shortfall: cpus, sharedBridges: sharedBridges(devices)}
	seen := map[int]bool{}
	for _, d := range devices {
		score.localFree += localFree[d.ID]
		if d.Node < 0 {
			score.unknown++
			continue
		}
		if !seen[d.Node] {
			score.shortfall = max(0, score.shortfall-free[d.Node])
			score.domains++
			seen[d.Node] = true
		}
		distance := topo.distance(anchor, d.Node)
		score.farthest = max(score.farthest, distance)
		score.distance += distance
	}
	// A constrained cpuset or a CPU-less device node can make remote CPU
	// placement unavoidable. Compare the cost of the remaining free cores.
	if score.shortfall > 0 && len(seen) > 0 {
		type reachable struct{ distance, count int }
		var others []reachable
		for node, count := range free {
			if seen[node] || count <= 0 {
				continue
			}
			distance := unknownDistance
			for deviceNode := range seen {
				distance = min(distance, topo.distance(deviceNode, node))
			}
			others = append(others, reachable{distance, count})
		}
		slices.SortFunc(others, func(a, b reachable) int { return cmp.Compare(a.distance, b.distance) })
		remaining := score.shortfall
		for _, r := range others {
			n := min(remaining, r.count)
			score.cpuDistance += n * r.distance
			remaining -= n
			if remaining == 0 {
				break
			}
		}
	}
	return score
}

func (a deviceScore) compare(b deviceScore) int {
	return cmp.Or(cmp.Compare(a.unknown, b.unknown), cmp.Compare(a.shortfall, b.shortfall), cmp.Compare(a.domains, b.domains), cmp.Compare(a.cpuDistance, b.cpuDistance), cmp.Compare(a.farthest, b.farthest), cmp.Compare(a.distance, b.distance), cmp.Compare(b.localFree, a.localFree), cmp.Compare(b.sharedBridges, a.sharedBridges))
}
