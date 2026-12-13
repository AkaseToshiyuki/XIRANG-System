package scheduler

import (
	"slices"
	"sort"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/networkhealth"
)

// An endpoint is a search vertex. A clique of these vertices represents one
// concrete endpoint per host, with a usable link between every two hosts.
// There are no edges between two vertices of the same host. The ordinary gang
// search therefore bounds and resumes both host and interface choices.
type endpointFabric struct {
	search        placementFabric
	vertices      map[string][]string
	originalLinks topologyPairIndex
}

func buildEndpointFabric(snapshot *domain.TopologySnapshot, primary topologyPairIndex) *endpointFabric {
	if snapshot == nil || !slices.ContainsFunc(snapshot.PathSelections, func(s domain.NetworkPathSelection) bool { return len(s.FallbackEdgeIDs) > 0 }) {
		return nil
	}
	edges := make(map[string]domain.TopologyEdge, len(snapshot.Edges))
	for _, edge := range snapshot.Edges {
		edges[edge.ID] = edge
	}
	links := make([]topologyPairValue, 0, len(primary))
	for _, p := range primary {
		links = append(links, p)
	}
	for _, selection := range snapshot.PathSelections {
		for i, id := range selection.FallbackEdgeIDs {
			if i >= len(selection.FallbackReverseEdgeIDs) {
				continue
			}
			a, b := edges[id], edges[selection.FallbackReverseEdgeIDs[i]]
			if a.ID == "" || b.ID == "" || topologyPairKey(a.SourceID, a.TargetID) != topologyPairKey(selection.SourceID, selection.TargetID) {
				continue
			}
			// Use the same directional matching and conservative metrics as
			// the primary. A one-way observation cannot supply capacity.
			observation := []domain.TopologyEdge{a, b}
			selections := networkhealth.SelectParallelPaths(observation)
			if len(selections) != 1 || !selections[0].Bidirectional {
				continue
			}
			fallback := domain.TopologySnapshot{Edges: observation, PathSelections: selections}
			for _, p := range buildTopologyPairIndex(&fallback) {
				links = append(links, p)
			}
		}
	}
	graph := &endpointFabric{vertices: make(map[string][]string), originalLinks: make(topologyPairIndex)}
	graph.search.pairs = make(topologyPairIndex)
	signatures := make(map[string]map[string]bool)
	for _, p := range links {
		if !p.enforcePath || p.capacity <= 0 {
			continue
		}
		for _, id := range []string{p.sourceID, p.targetID} {
			if signatures[id] == nil {
				signatures[id] = make(map[string]bool)
			}
			signatures[id][id+"\x00"+p.pathFor(id)] = true
		}
	}
	for _, p := range links {
		if p.capacity <= 0 {
			continue
		}
		for _, id := range []string{p.sourceID, p.targetID} {
			if _, ok := graph.vertices[id]; ok {
				continue
			}
			for v := range signatures[id] {
				graph.vertices[id] = append(graph.vertices[id], v)
			}
			if len(graph.vertices[id]) == 0 {
				graph.vertices[id] = []string{id}
			}
			sort.Strings(graph.vertices[id])
		}
		left, right := graph.vertices[p.sourceID], graph.vertices[p.targetID]
		if p.enforcePath {
			left = []string{p.sourceID + "\x00" + p.pathFor(p.sourceID)}
			right = []string{p.targetID + "\x00" + p.pathFor(p.targetID)}
		}
		for _, a := range left {
			for _, b := range right {
				key := topologyPairKey(a, b)
				old, ok := graph.originalLinks[key]
				if ok && (old.capacity > p.capacity || old.capacity == p.capacity && old.latency <= p.latency) {
					continue
				}
				graph.originalLinks[key] = p
				virtual := p
				virtual.sourceID, virtual.targetID = a, b
				graph.search.pairs[key] = virtual
			}
		}
	}
	return graph
}

func (e *endpointFabric) selectGang(job domain.Job, nodes []domain.Node, count int, budget placementBudget) nodeSetSearchResult {
	var candidates []domain.Node
	hosts := make(map[string]string)
	for _, n := range nodes {
		id := n.ID
		for _, vertex := range e.vertices[id] {
			n.ID = vertex
			hosts[vertex] = id
			candidates = append(candidates, n)
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })
	result := e.search.search(job, candidates, count, budget)
	if len(result.nodes) == 0 {
		return result
	}
	result.pairs = make(topologyPairIndex)
	for i, a := range result.nodes {
		for _, b := range result.nodes[i+1:] {
			key := topologyPairKey(hosts[a.ID], hosts[b.ID])
			result.pairs[key] = e.originalLinks[topologyPairKey(a.ID, b.ID)]
		}
	}
	for i := range result.nodes {
		result.nodes[i].ID = hosts[result.nodes[i].ID]
	}
	return result
}
