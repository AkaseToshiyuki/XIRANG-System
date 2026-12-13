package interactive

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xirang-grid/xirang/internal/cpuplacement"
	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

func writeControl(path, name, value string) error {
	return os.WriteFile(filepath.Join(path, name), []byte(value), 0644)
}
func (group *workloadCgroup) applyCPUSet(spec Spec, pool string) error {
	lock, err := os.OpenFile(filepath.Join(DefaultStateDirectory, "cpuset.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	release, err := cpuplacement.Lock()
	if err != nil {
		return err
	}
	defer release()
	cpus := spec.CPUs
	unit := filepath.Dir(group.path)
	slice := filepath.Dir(unit)
	if len(cpus) == 0 {
		_, err := os.Stat(filepath.Join(group.path, "cpuset.cpus.exclusive"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			for _, entry := range []struct{ path, name, value string }{{group.path, "cpuset.cpus.partition", "member"}, {group.path, "cpuset.cpus.exclusive", "\n"}, {unit, "cpuset.cpus.exclusive", "\n"}} {
				if err := writeControl(entry.path, entry.name, entry.value); err != nil {
					return err
				}
			}
		}
		placement := filepath.Join(DefaultStateDirectory, "allocations", spec.AllocationID, "quota-cpus")
		return group.applyQuotaCPUs(placement, spec, pool)
	}
	if _, err := discoverCores(pool); err != nil {
		return err
	}
	allowed, err := domain.ParseCPUSet(pool)
	if err != nil {
		return err
	}
	for _, cpu := range cpus {
		if !slices.Contains(allowed, cpu) {
			return errors.New("CPU is outside configured pool")
		}
	}
	ancestors := []string{}
	for parent := slice; parent != "/sys/fs/cgroup"; parent = filepath.Dir(parent) {
		if !strings.HasPrefix(parent, "/sys/fs/cgroup/") {
			return ErrInvalid
		}
		ancestors = append(ancestors, parent)
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		previous, err := os.ReadFile(filepath.Join(ancestors[i], "cpuset.cpus.exclusive"))
		if err != nil {
			return err
		}
		inherited, err := domain.ParseCPUSet(strings.TrimSpace(string(previous)))
		if err != nil {
			return err
		}
		// Preserve other descendant partitions; changing our configured pool
		// must not silently revoke a sibling's exclusive CPUs.
		mask := domain.FormatCPUSet(append(inherited, allowed...))
		if err := writeControl(ancestors[i], "cpuset.cpus.exclusive", mask); err != nil {
			return err
		}
	}

	// Widen the ancestor first. A frozen payload may temporarily have an
	// invalid partition while the two dependent kernel masks are changed.
	oldText, err := os.ReadFile(filepath.Join(unit, "cpuset.cpus.exclusive"))
	if err != nil {
		return err
	}
	old, err := domain.ParseCPUSet(strings.TrimSpace(string(oldText)))
	if err != nil {
		return err
	}
	union := append(old, cpus...)
	if err := writeControl(unit, "cpuset.cpus.exclusive", domain.FormatCPUSet(union)); err != nil {
		return err
	}
	mems, err := os.ReadFile(filepath.Join(unit, "cpuset.mems.effective"))
	if err != nil {
		return err
	}
	for _, entry := range []struct{ name, value string }{{"cpuset.mems", strings.TrimSpace(string(mems))}, {"cpuset.cpus", domain.FormatCPUSet(cpus)}, {"cpuset.cpus.exclusive", domain.FormatCPUSet(cpus)}, {"cpuset.cpus.partition", "root"}} {
		if err := writeControl(group.path, entry.name, entry.value); err != nil {
			return fmt.Errorf("apply %s: %w", entry.name, err)
		}
	}
	if err := writeControl(unit, "cpuset.cpus.exclusive", domain.FormatCPUSet(cpus)); err != nil {
		return err
	}
	group.quotaCPUs = nil
	return group.verifyCPUSet(cpus)
}
func (group *workloadCgroup) verifyCPUSet(cpus []uint32) error {
	if len(cpus) == 0 {
		if len(group.quotaCPUs) == 0 {
			return errors.New("CPU quota has no assigned logical CPUs")
		}
		return group.verifyCPUMask("cpuset.cpus.effective", group.quotaCPUs)
	}
	partition, err := os.ReadFile(filepath.Join(group.path, "cpuset.cpus.partition"))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(partition)) != "root" {
		return errors.New("exclusive CPU partition is invalid")
	}
	for _, name := range []string{"cpuset.cpus.effective", "cpuset.cpus.exclusive.effective"} {
		if err := group.verifyCPUMask(name, cpus); err != nil {
			return err
		}
	}
	return nil
}
func (group *workloadCgroup) verifyCPUMask(name string, want []uint32) error {
	got, err := readCPUSet(group.path, name)
	if err != nil {
		return err
	}
	if domain.FormatCPUSet(got) != domain.FormatCPUSet(want) {
		return fmt.Errorf("%s differs from assigned CPUs", name)
	}
	return nil
}
func readCPUSet(dir, name string) ([]uint32, error) {
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	return domain.ParseCPUSet(strings.TrimSpace(string(raw)))
}
