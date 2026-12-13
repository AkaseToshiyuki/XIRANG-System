// NUMA identifiers are Linux node IDs. They need not be contiguous or
// correspond one-to-one with physical CPU packages.
package cpuplacement

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
)

type Locality struct {
	AvailableCores map[uint32]uint32 // eligible logical CPU -> idle physical core, if known

	CPUs      map[uint32]int // logical CPU -> NUMA node
	Sockets   map[int]int    // NUMA node -> physical package, when reported
	Distances map[int]map[int]int
}

type DeviceCandidate struct {
	ID       string
	Node     int // -1 for unknown PCI locality
	Affinity domain.PCIAffinity
}

func HostLocality(sysRoot string) Locality {
	t := Locality{CPUs: map[uint32]int{}, Sockets: map[int]int{}, Distances: map[int]map[int]int{}}
	base := filepath.Join(sysRoot, "devices/system")
	root := filepath.Join(base, "node")
	online, err := readCPUSet(filepath.Join(root, "online"))
	if err != nil {
		return t
	}
	for _, id := range online {
		node := int(id)
		dir := filepath.Join(root, fmt.Sprintf("node%d", node))
		cpus, err := readCPUSet(filepath.Join(dir, "cpulist"))
		if err != nil {
			continue
		}
		for _, cpu := range cpus {
			t.CPUs[cpu] = node
		}
		if len(cpus) > 0 {
			top := filepath.Join(base, fmt.Sprintf("cpu/cpu%d/topology", cpus[0]))
			if socket, ok := readID(filepath.Join(top, "physical_package_id")); ok {
				// Some virtual NUMA configurations span physical packages.
				packageCPUs, e := readCPUSet(filepath.Join(top, "package_cpus_list"))
				if os.IsNotExist(e) {
					packageCPUs, e = readCPUSet(filepath.Join(top, "core_siblings_list"))
				}
				if e == nil && allMembers(cpus, packageCPUs) {
					t.Sockets[node] = socket
				}
			}
		}
		// Linux emits columns for online nodes in ascending node-ID order.
		raw, _ := os.ReadFile(filepath.Join(dir, "distance"))
		columns := strings.Fields(string(raw))
		if len(columns) != len(online) {
			continue
		}
		row := map[int]int{}
		for i, column := range columns {
			d, err := strconv.ParseUint(column, 10, 16)
			if err == nil && d > 0 {
				row[int(online[i])] = int(d)
			}
		}
		t.Distances[node] = row
	}
	return t
}

func allMembers(cpus, set []uint32) bool {
	for _, cpu := range cpus {
		if _, exists := slices.BinarySearch(set, cpu); !exists {
			return false
		}
	}
	return true
}

func readID(path string) (int, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 32)
	return int(id), err == nil && id >= 0
}

// PCIDevice uses the kernel device path, rather than deriving parents from
// bus numbers. Some platforms nest the host bridge beneath a platform device.
func PCIDevice(sysRoot, id, address string, t Locality) DeviceCandidate {
	d := DeviceCandidate{ID: id, Node: -1}
	bdf, ok := domain.CanonicalPCIAddress(address)
	if !ok {
		return d
	}
	dir := filepath.Join(sysRoot, "bus/pci/devices", bdf)
	node, known := readID(filepath.Join(dir, "numa_node"))
	cpus, _ := readCPUSet(filepath.Join(dir, "local_cpulist"))

	if dest, err := filepath.EvalSymlinks(dir); err == nil && filepath.Base(dest) == bdf {
		devices := filepath.Join(sysRoot, "devices")
		parent := filepath.Dir(dest)
		if rel, err := filepath.Rel(devices, parent); err == nil && filepath.IsLocal(rel) {
			hops := strings.Split(filepath.ToSlash(rel), "/")
			for i, hop := range hops {
				if !strings.HasPrefix(hop, "pci") {
					continue
				}
				a := domain.PCIAffinity{PCIPath: strings.Join(hops[i:], "/")}
				if !a.Valid() {
					continue
				}
				d.Affinity = a
				for j := len(hops) - 1; j > i && (!known || len(cpus) == 0); j-- {
					if !known {
						node, known = readID(filepath.Join(parent, "numa_node"))
					}
					if len(cpus) == 0 {
						cpus, _ = readCPUSet(filepath.Join(parent, "local_cpulist"))
					}
					parent = filepath.Dir(parent)
				}
				if len(cpus) == 0 {
					cpus, _ = readCPUSet(filepath.Join(sysRoot, "class/pci_bus", strings.TrimPrefix(hop, "pci"), "cpulistaffinity"))
				}
				break
			}
		}
	}
	d.Affinity.LocalCPUs = domain.FormatCPUSet(cpus)
	if known {
		d.Node = node
		return d
	}
	if len(cpus) > 0 {
		node, known = t.CPUs[cpus[0]]
		if known && allOnNode(t, cpus, node) {
			d.Node = node
		}
	}
	return d
}

func allOnNode(t Locality, cpus []uint32, node int) bool {
	for _, cpu := range cpus {
		if other, ok := t.CPUs[cpu]; !ok || other != node {
			return false
		}
	}
	return true
}

func PCINode(sysRoot, address string, t Locality) (int, bool) {
	node := PCIDevice(sysRoot, "", address, t).Node
	return node, node >= 0
}

func FreeCoresByNode(available []uint32, loads map[uint32]int, cores map[uint32]uint32, t Locality) map[int]int {
	busy := map[uint32]bool{}
	for cpu, load := range loads {
		if core, ok := cores[cpu]; ok && load > 0 {
			busy[core] = true
		}
	}
	free := map[int]int{}
	for _, cpu := range available {
		node, knownNode := t.CPUs[cpu]
		core, knownCore := cores[cpu]
		if knownNode && knownCore && !busy[core] {
			free[node]++
			busy[core] = true
		}
	}
	return free
}

const unknownDistance = 1 << 20

func (t Locality) distance(a, b int) int {
	if a < 0 || b < 0 {
		return unknownDistance
	}
	if a == b {
		return 0
	}
	if d := t.Distances[a][b]; d > 0 {
		return d
	}
	socket, known := t.Sockets[a]
	other, ok := t.Sockets[b]
	if known && ok && socket == other {
		return unknownDistance / 4
	}
	return unknownDistance / 2
}

// CPURanks prefers CPUs on the selected devices' nodes, then nearby nodes.
// Within an equal distance, stripe across device-local nodes by GPU count.
func (t Locality) CPURanks(devices []DeviceCandidate) map[uint32]int {
	weights := map[int]int{}
	for _, d := range devices {
		if d.Node >= 0 {
			weights[d.Node]++
		}
	}
	localityHits := map[uint32]int{}
	for _, dev := range devices {
		mask, err := domain.ParseCPUSet(dev.Affinity.LocalCPUs)
		if err != nil {
			continue
		}
		for _, cpu := range mask {
			localityHits[cpu]++
		}
	}
	if len(weights) == 0 && len(localityHits) == 0 {
		return nil
	}
	type entry struct {
		cpu                   uint32
		distance, round, node int
	}
	groups := map[int][]uint32{}
	for cpu := range localityHits {
		if _, ok := t.CPUs[cpu]; !ok {
			groups[-1] = append(groups[-1], cpu)
		}
	}
	for cpu, node := range t.CPUs {
		groups[node] = append(groups[node], cpu)
	}
	var entries []entry
	for node, cpus := range groups {
		d := unknownDistance
		for local := range weights {
			d = min(d, t.distance(local, node))
		}
		slices.Sort(cpus)
		for i, cpu := range cpus {
			entries = append(entries, entry{cpu, d, i / max(1, weights[node]), node})
		}
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(cmp.Compare(a.distance, b.distance), cmp.Compare(localityHits[b.cpu], localityHits[a.cpu]), cmp.Compare(a.round, b.round), cmp.Compare(a.node, b.node), cmp.Compare(a.cpu, b.cpu))
	})
	ranks := make(map[uint32]int, len(entries))
	for rank, e := range entries {
		ranks[e.cpu] = rank
	}
	return ranks
}
