package cpuplacement

import (
	"cmp"
	"slices"

	"github.com/xirang-grid/xirang/internal/domain"
)

// A shared prefix identifies the same root bus, then successively closer
// bridges. It is a locality tie-breaker, not a measurement of peer bandwidth.
func pathPrefixes(path string) []string {
	if path == "" {
		return nil
	}
	var prefixes []string
	for i, c := range path {
		if c == '/' {
			prefixes = append(prefixes, path[:i])
		}
	}
	return append(prefixes, path)
}

type pciBranch struct {
	node int
	path string
}

// Order only within each NUMA node. Prefer growing the retained lease on
// its current branch. To start a new group, prefer a branch with enough peers.
// Cached prefix counts bound the work without enumerating GPU combinations.
func orderByPCI(rest, keep []DeviceCandidate, count int, localFree map[string]int) {
	if len(rest) < 2 || (len(localFree) == 0 && count == 1) || !slices.ContainsFunc(rest, func(d DeviceCandidate) bool { return d.Affinity != (domain.PCIAffinity{}) }) {
		return
	}
	branches := map[pciBranch]int{}
	occupied := map[pciBranch]int{}
	paths := map[string][]string{}
	groups := map[int][]int{}
	for _, gpu := range keep {
		for _, p := range pathPrefixes(gpu.Affinity.PCIPath) {
			occupied[pciBranch{gpu.Node, p}]++
		}
	}
	for i, gpu := range rest {
		groups[gpu.Node] = append(groups[gpu.Node], i)
		paths[gpu.ID] = pathPrefixes(gpu.Affinity.PCIPath)
		for _, p := range paths[gpu.ID] {
			branches[pciBranch{gpu.Node, p}]++
		}
	}
	for node, indices := range groups {
		devices := make([]DeviceCandidate, 0, len(indices))
		for _, i := range indices {
			devices = append(devices, rest[i])
		}
		// Only the first count entries from a given node can enter a plan.
		for slot := 0; slot < min(count, len(devices)); slot++ {
			best := slot
			bestHeld, bestPeers := -1, -1
			for i := slot; i < len(devices); i++ {
				id := devices[i].ID
				held, peers := 0, 0
				for _, p := range paths[id] {
					k := pciBranch{node, p}
					held += occupied[k]
					peers += min(count-1, branches[k]-1)
				}
				if cmp.Or(cmp.Compare(localFree[id], localFree[devices[best].ID]), cmp.Compare(held, bestHeld), cmp.Compare(peers, bestPeers)) > 0 {
					best, bestHeld, bestPeers = i, held, peers
				}
			}
			chosen := devices[best]
			copy(devices[slot+1:best+1], devices[slot:best])
			devices[slot] = chosen
			for _, p := range paths[chosen.ID] {
				k := pciBranch{node, p}
				occupied[k]++
				branches[k]--
			}
		}
		for j, i := range indices {
			rest[i] = devices[j]
		}
	}
}

func (t Locality) freeNearDevice(mask string) int {
	cpus, err := domain.ParseCPUSet(mask)
	if err != nil {
		return 0
	}
	cores := map[uint32]bool{}
	for _, cpu := range cpus {
		if core, ok := t.AvailableCores[cpu]; ok {
			cores[core] = true
		}
	}
	return len(cores)
}

func sharedBridges(plan []DeviceCandidate) int {
	if len(plan) < 2 {
		return 0
	}
	score := 0
	seen := map[string]int{}
	for _, d := range plan {
		for _, p := range pathPrefixes(d.Affinity.PCIPath) {
			score += seen[p]
			seen[p]++
		}
	}
	return score
}

func (t *Locality) SetAvailableCores(available []uint32, loads map[uint32]int, cores map[uint32]uint32) {
	busy := map[uint32]bool{}
	for cpu, load := range loads {
		if core, ok := cores[cpu]; ok && load > 0 {
			busy[core] = true
		}
	}
	t.AvailableCores = map[uint32]uint32{}
	for _, cpu := range available {
		if core, ok := cores[cpu]; ok && !busy[core] {
			t.AvailableCores[cpu] = core
		}
	}
}
