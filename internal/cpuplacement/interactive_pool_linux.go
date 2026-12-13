package cpuplacement

import "slices"

// InteractiveFreeCores samples the terminal delegation for admission ranking.
// The supervisor selects its final mask under the host placement lock.
func InteractiveFreeCores(reserved []uint32, topo Locality) map[int]int {
	available, err := inheritedCPUSet(InteractiveSlice)
	if err != nil {
		return nil
	}
	cores, err := CoreMap(SysCPU, available)
	if err != nil {
		return nil
	}
	host, err := installedPools("cpu-agent-pools.json")
	if err != nil {
		return nil
	}
	available = slices.DeleteFunc(available, func(cpu uint32) bool {
		return slices.Contains(reserved, cpu) || slices.Contains(host.Reserved, cpu)
	})
	loads, err := Loads("", InteractiveSlice)
	if err != nil {
		return nil
	}
	return FreeCoresByNode(available, loads, cores, topo)
}
