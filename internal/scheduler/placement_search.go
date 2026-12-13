package scheduler

import (
	"context"
	"github.com/xirang-grid/xirang/internal/networkhealth"
	"math"
	"net/netip"
	"sort"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

// The topology is immutable for one scheduling pass. Single-node jobs only
// need capacities. Gang selection and allocation share the same ranked links.
type placementFabric struct {
	snapshot                *domain.TopologySnapshot
	endpoints               *endpointFabric
	capacities              map[string]int64
	pairs                   topologyPairIndex
	forward                 map[string][]string
	maxCapacity, minLatency int64
}

func (f *placementFabric) indexLinks() {
	if f.forward != nil {
		return
	}
	if f.pairs == nil {
		f.pairs = buildTopologyPairIndex(f.snapshot)
	}
	f.endpoints = buildEndpointFabric(f.snapshot, f.pairs)
	f.forward = make(map[string][]string)
	f.minLatency = math.MaxInt64
	for pair, link := range f.pairs {
		f.forward[pair[0]] = append(f.forward[pair[0]], pair[1])
		f.maxCapacity = max(f.maxCapacity, link.capacity)
		f.minLatency = min(f.minLatency, link.latency)
	}
	for _, peers := range f.forward {
		sort.Strings(peers)
	}
}

func (f *placementFabric) capacity() map[string]int64 {
	if f.capacities == nil && f.snapshot != nil {
		f.capacities = topologyCapacities(f.snapshot)
	}
	return f.capacities
}

type placementBudget struct {
	ctx    context.Context
	until  time.Time
	states int
	resume []string
}

func (b placementBudget) exhausted(visited int) bool {
	if visited >= b.states {
		return true
	}
	return visited > 0 && visited%128 == 0 && !b.until.IsZero() && !time.Now().Before(b.until)
}

func selectNodeSetWithTopologyDetailed(job domain.Job, nodes []domain.Node, count int, snapshot *domain.TopologySnapshot, limit int) nodeSetSearchResult {
	fabric := placementFabric{snapshot: snapshot}
	return fabric.selectGang(job, nodes, count, placementBudget{states: limit})
}

func (f *placementFabric) selectGang(job domain.Job, nodes []domain.Node, count int, budget placementBudget) nodeSetSearchResult {
	if count == 1 {
		n, ok := selectNodeWithCapacities(job, nodes, f.capacity())
		if !ok {
			return nodeSetSearchResult{}
		}
		return nodeSetSearchResult{nodes: []domain.Node{n}, visited: len(nodes)}
	}
	if count < 2 || len(nodes) < count {
		return nodeSetSearchResult{}
	}
	var caps map[string]int64
	minimum := job.Task.Placement.MinimumNetworkBits
	if minimum > 0 {
		f.indexLinks()
		caps = f.capacity()
	}
	candidates := make([]domain.Node, 0, len(nodes))
	for _, n := range nodes {
		if (caps[n.ID] >= minimum || f.endpoints != nil) && NodeFitsJob(n, job) {
			candidates = append(candidates, n)
		}
	}
	if len(candidates) < count {
		return nodeSetSearchResult{}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })
	if minimum > 0 && f.endpoints != nil {
		return f.endpoints.selectGang(job, candidates, count, budget)
	}
	result := f.search(job, candidates, count, budget)
	result.pairs = f.pairs
	return result
}

// Enumerate ascending node IDs. For a constrained gang only the first
// member's verified neighbors can extend its prefix. Each candidate is
// charged before scoring, including the search for the first feasible gang.
func (f *placementFabric) search(job domain.Job, candidates []domain.Node, count int, budget placementBudget) nodeSetSearchResult {
	f.indexLinks()
	positions := make(map[string]int, len(candidates))
	all := make([]int, len(candidates))
	maxPriority, minPressure, maxWeight := int64(math.MinInt64), math.Inf(1), math.Inf(-1)
	for i, n := range candidates {
		positions[n.ID], all[i] = i, i
		maxPriority = max(maxPriority, int64(n.ComputePriority))
		minPressure = min(minPressure, nodePressure(n))
		maxWeight = max(maxWeight, taskComputeWeight(n, job.Task))
	}
	// An attainable upper bound proves optimality on homogeneous fabrics.
	upper := nodeSetScore{bottleneck: f.maxCapacity, worstLatency: f.minLatency, healthyPaths: count * (count - 1) / 2}
	for range count {
		upper.priority += maxPriority
		upper.pressure += minPressure
		upper.weight += maxWeight
	}
	selected := make([]domain.Node, 0, count)
	var result nodeSetSearchResult
	var best nodeSetScore
	proven := false
	minimum := job.Task.Placement.MinimumNetworkBits
	var visit func([]int, int, nodeSetScore, []string)
	visit = func(options []int, start int, prefix nodeSetScore, resume []string) {
		if len(resume) > 0 {
			start += sort.Search(len(options)-start, func(i int) bool { return candidates[options[start+i]].ID >= resume[0] })
		}
		for i := start; i <= len(options)-(count-len(selected)); i++ {
			node := candidates[options[i]]
			replaying := len(resume) > 1 && node.ID == resume[0]
			if (!replaying && budget.exhausted(result.visited)) || (budget.ctx != nil && budget.ctx.Err() != nil) {
				result.budgetExhausted = true
				for _, n := range selected {
					result.resume = append(result.resume, n.ID)
				}
				result.resume = append(result.resume, node.ID)
				return
			}
			if !replaying {
				result.visited++
			}
			selected = append(selected, node)
			var score nodeSetScore
			ok := true
			if minimum > 0 {
				score, ok = scoreNodeSetIndexed(job, selected, f.pairs)
			} else {
				score = extendUnconstrainedScore(prefix, selected, job.Task, f.pairs)
			}
			// Bottleneck can only decrease as more ranks are added.
			if ok && (len(selected) < 2 || len(result.nodes) == 0 || score.bottleneck >= best.bottleneck) {
				if len(selected) == count {
					if len(result.nodes) == 0 || betterNodeSetScore(score, best) {
						result.nodes = append(result.nodes[:0], selected...)
						best = score
						proven = score == upper
					}
				} else {
					var next []string
					if len(resume) > 0 && node.ID == resume[0] {
						next = resume[1:]
					}
					if len(selected) == 1 && minimum > 0 {
						peers := f.forward[node.ID]
						optionsForSeed := make([]int, 0, len(peers))
						for _, peer := range peers {
							if j, eligible := positions[peer]; eligible && f.pairs[topologyPairKey(node.ID, peer)].capacity >= minimum {
								optionsForSeed = append(optionsForSeed, j)
							}
						}
						visit(optionsForSeed, 0, score, next)
					} else {
						visit(options, i+1, score, next)
					}
				}
			}
			selected = selected[:len(selected)-1]
			if proven || result.budgetExhausted {
				return
			}
		}
	}
	visit(all, 0, nodeSetScore{}, budget.resume)
	if len(budget.resume) > 0 && len(result.nodes) > 0 && !proven {
		result.budgetExhausted = true
	}
	return result
}

// The bundled ORTE manager uses IPv4. Rank only reciprocal usable probes in
// that address family, preserving the usual capacity, latency and fallback
// rules. Site-managed adapters retain their own supported transports.
func (f *placementFabric) selectMPI(cache **placementFabric, job domain.Job, nodes []domain.Node, budget placementBudget) nodeSetSearchResult {
	p := job.Task.Parallel.Effective()
	var managed, site []domain.Node
	for _, n := range nodes {
		if containsText(n.Capabilities, "mpi-orte-v1/"+p.Launcher) {
			managed = append(managed, n)
		} else {
			site = append(site, n)
		}
	}
	if len(managed) >= int(p.Nodes) && f.snapshot != nil {
		if *cache == nil {
			snap := &domain.TopologySnapshot{}
			for _, e := range f.snapshot.Edges {
				a, _ := netip.ParseAddr(e.SourceAddress)
				b, _ := netip.ParseAddr(e.TargetAddress)
				if e.Type == "probe" && a.Is4() && b.Is4() && e.SourceInterface != "" && e.TargetInterface != "" && e.Health == "healthy" {
					snap.Edges = append(snap.Edges, e)
				}
			}
			for _, s := range networkhealth.SelectParallelPaths(snap.Edges) {
				if s.Bidirectional {
					snap.PathSelections = append(snap.PathSelections, s)
				}
			}
			pairs := buildTopologyPairIndex(snap)
			for key, link := range pairs {
				if !link.enforcePath {
					delete(pairs, key)
				}
			}
			*cache = &placementFabric{snapshot: snap, pairs: pairs}
		}
		job.Task.Placement.MinimumNetworkBits = max(1, job.Task.Placement.MinimumNetworkBits)
		result := (*cache).selectGang(job, managed, int(p.Nodes), budget)
		if len(result.nodes) > 0 || result.budgetExhausted {
			return result
		}
	}
	return f.selectGang(job, site, int(p.Nodes), budget)
}
