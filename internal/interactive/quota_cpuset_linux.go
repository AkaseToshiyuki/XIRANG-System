package interactive

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/xirang-grid/xirang/internal/cpuplacement"
	"github.com/xirang-grid/xirang/internal/domain"
)

// Caller holds cpuset.lock and the payload is frozen. A shared CPU-time lease
// has no claim to an exclusive core. Bound its execution width as well as its
// bandwidth, without taking a partition away from host or batch processes.
func (group *workloadCgroup) applyQuotaCPUs(placement string, spec Spec, exclusivePool string) error {
	var ranks map[uint32]int
	if len(spec.GPUs) > 0 {
		topo := cpuplacement.HostLocality("/sys")
		allowed := make([]string, 0, len(spec.GPUs))
		for _, g := range spec.GPUs {
			allowed = append(allowed, g.UUID)
		}
		pciByUUID := map[string]string{}
		if _, err := unitGPUAddresses(allowed, pciByUUID); err == nil {
			ranks = topo.CPURanks(gpuCandidates("/sys", topo, spec.GPUs, pciByUUID))
		}
	}
	return group.applyQuotaCPUsAt(placement, spec.Resources.MilliCPU, exclusivePool, cpuplacement.SysCPU, ranks, cpuplacement.Loads)
}

func (group *workloadCgroup) applyQuotaCPUsAt(placement string, milliCPU int64, exclusivePool, sysCPU string, ranks map[uint32]int, loadMasks func(string, ...string) (map[uint32]int, error)) error {
	unit := filepath.Dir(group.path)
	available, err := readCPUSet(unit, "cpuset.cpus.effective")
	if err != nil {
		return err
	}
	reserved, err := domain.ParseCPUSet(exclusivePool)
	if err != nil {
		return err
	}
	available = slices.DeleteFunc(available, func(cpu uint32) bool { return slices.Contains(reserved, cpu) })
	count := int((milliCPU + 999) / 1000)
	if count < 1 || count > len(available) {
		return fmt.Errorf("CPU quota requires %d logical CPUs; %d available outside the exclusive pool", count, len(available))
	}

	// Keep the order across shrinking, rollback and supervisor restarts. A
	// wider lease extends the prefix. A smaller lease never widens the mask.
	var order []uint32
	if err := readJSON(placement, &order); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	seen := make(map[uint32]bool, len(order))
	for _, cpu := range order {
		if seen[cpu] || cpu > 1<<20 {
			return errors.New("invalid saved CPU placement")
		}
		seen[cpu] = true
	}
	previously := slices.Clone(order)
	order = slices.DeleteFunc(order, func(cpu uint32) bool { return !slices.Contains(available, cpu) })
	// A dormant tail saved before shrinking owns no CPUs. When growing on
	// SMT, keep the currently bound prefix and select additional cores again.
	// On supervisor recovery (unchanged width), the recorded mask is replayed.
	cores, _ := cpuplacement.CoreMap(sysCPU, available)
	if !cpuplacement.SMT(cores) && len(ranks) == 0 {
		loadMasks = cpuplacement.LoadsIn
	} else if len(order) > 0 {
		active, err := readCPUSet(group.path, "cpuset.cpus")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if len(active) > 0 && len(active) < count {
			order = slices.DeleteFunc(order, func(cpu uint32) bool { return !slices.Contains(active, cpu) })
		}
	}
	if len(order) < count {
		loads, err := loadMasks(group.path, filepath.Dir(unit))
		if err != nil {
			return err
		}
		order = cpuplacement.ExtendNear(available, order, count, loads, cores, ranks)
	}
	if !slices.Equal(order, previously) {
		if err := writeJSONAtomic(placement, order, 0600); err != nil {
			return err
		}
	}
	mask := slices.Clone(order[:count])
	if err := writeControl(group.path, "cpuset.cpus", domain.FormatCPUSet(mask)); err != nil {
		return err
	}
	if err := group.verifyCPUMask("cpuset.cpus.effective", mask); err != nil {
		return err
	}
	group.quotaCPUs = mask
	return nil
}
