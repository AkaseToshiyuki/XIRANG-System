// Package rocm reads Linux KFD and DRM sysfs. KFD GPU IDs address queues,
// render minors address device nodes, and PCI addresses identify whole cards.
package rocm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
)

const SysKFD = "/sys/class/kfd/kfd"
const SysDRM = "/sys/class/drm"

type Device struct {
	GPU   domain.InteractiveGPU
	PCI   string
	KFDID uint32
}

func readNumber(path string, bits int) (uint64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(raw)), 10, bits)
}

// Multiple KFD nodes for a single PCI function can represent partitions.
// Do not advertise those as independently allocatable whole cards.
func Discover(kfd, drm string) ([]Device, error) {
	nodes := filepath.Join(kfd, "topology", "nodes")
	entries, err := os.ReadDir(nodes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Device
	counts := map[string]int{}
	ids := map[uint32]bool{}
	for _, entry := range entries {
		dir := filepath.Join(nodes, entry.Name())
		id, err := readNumber(filepath.Join(dir, "gpu_id"), 32)
		if err != nil {
			return nil, err
		}
		if id == 0 {
			continue
		} // host CPU topology node
		raw, err := os.ReadFile(filepath.Join(dir, "properties"))
		if err != nil {
			return nil, err
		}
		props := map[string]string{}
		for line := range strings.SplitSeq(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 {
				props[fields[0]] = fields[1]
			}
		}
		minor, err := strconv.ParseUint(props["drm_render_minor"], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid KFD render minor for node %s", entry.Name())
		}
		if minor < 128 {
			continue
		}
		device := filepath.Join(drm, fmt.Sprintf("renderD%d", minor), "device")
		pci, err := filepath.EvalSymlinks(device)
		if err != nil {
			return nil, err
		}
		vendor, err := os.ReadFile(filepath.Join(device, "vendor"))
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(vendor)) != "0x1002" {
			continue
		}
		bdf := strings.ToLower(filepath.Base(pci))
		uuid := "AMD-" + bdf
		if !domain.ValidGPUUUID(uuid) || ids[uint32(id)] {
			return nil, errors.New("invalid or duplicate AMD GPU identity")
		}
		ids[uint32(id)] = true
		counts[bdf]++
		out = append(out, Device{domain.InteractiveGPU{UUID: uuid, Minor: uint32(minor)}, bdf, uint32(id)})
	}
	out = slices.DeleteFunc(out, func(d Device) bool { return counts[d.PCI] != 1 })
	slices.SortFunc(out, func(a, b Device) int { return strings.Compare(a.PCI, b.PCI) })
	return out, nil
}
