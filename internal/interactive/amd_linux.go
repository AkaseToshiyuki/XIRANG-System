package interactive

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

// Common udev rules make KFD/render nodes group-rw. Only grant the known
// device groups that own this unit's AMD devices. Never inherit arbitrary
// host group membership from a device with a custom owner.
func amdDeviceGroup(path string) (uint32, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return 0, errors.New("AMD device is not a character node")
	}
	if st.Mode&0006 == 0006 {
		return 0, nil
	}
	if st.Gid == 0 || st.Mode&0060 != 0060 {
		return 0, errors.New("AMD device requires render or video group read/write permissions")
	}
	g, err := user.LookupGroupId(strconv.FormatUint(uint64(st.Gid), 10))
	if err != nil {
		return 0, err
	}
	if g.Name != "render" && g.Name != "video" {
		return 0, fmt.Errorf("unsupported AMD device group on %s", path)
	}
	return st.Gid, nil
}

func hostGPUAddresses(allowed []string, addresses map[string]string) ([]domain.InteractiveGPU, error) {
	pool, err := discoverGPUAddresses(allowed, addresses)
	if err != nil {
		return nil, err
	}
	usable := pool[:0]
	for _, g := range pool {
		if g.ResourceName() == domain.AMDResource {
			if _, err := amdCardGroups(g, func(path string) string { return path }); err != nil {
				if allowed != nil {
					return nil, err
				}
				slog.Warn("AMD GPU excluded from automatic discovery", "gpu", g.UUID, "error", err)
				continue
			}
		}
		usable = append(usable, g)
	}
	return usable, nil
}

func amdCardGroups(g domain.InteractiveGPU, source func(string) string) ([]uint32, error) {
	var groups []uint32
	for _, path := range gpuDevicePaths([]domain.InteractiveGPU{g}) {
		gid, err := amdDeviceGroup(source(path))
		if err != nil {
			return nil, err
		}
		if gid != 0 && !slices.Contains(groups, gid) {
			groups = append(groups, gid)
		}
	}
	return groups, nil
}

// The unit's device list has already passed host KFD discovery and admission.
// KFD hides ungranted GPU topology from the payload cgroup. Resolve its recorded
// PCI identities through DRM sysfs, which does not require opening a GPU.
func unitGPUAddresses(allowed []string, addresses map[string]string) ([]domain.InteractiveGPU, error) {
	return unitGPUAddressesAt("/sys/bus/pci/devices", "/proc/driver/nvidia/gpus", allowed, addresses)
}

func unitGPUAddressesAt(pciRoot, nvidiaRoot string, allowed []string, addresses map[string]string) ([]domain.InteractiveGPU, error) {
	var pool []domain.InteractiveGPU
	nvidia := []string{}
	seen := make(map[string]bool, len(allowed))
	for _, uuid := range allowed {
		if !domain.ValidGPUUUID(uuid) || seen[uuid] {
			return nil, ErrInvalid
		}
		seen[uuid] = true
		bdf, amd := strings.CutPrefix(uuid, "AMD-")
		if !amd {
			nvidia = append(nvidia, uuid)
			continue
		}
		device := filepath.Join(pciRoot, bdf)
		vendor, err := os.ReadFile(filepath.Join(device, "vendor"))
		if err != nil {
			return nil, err
		}
		renders, err := filepath.Glob(filepath.Join(device, "drm", "renderD*"))
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(vendor)) != "0x1002" || len(renders) != 1 {
			return nil, fmt.Errorf("ambiguous or missing AMD render device for %s", uuid)
		}
		minor, err := strconv.ParseUint(strings.TrimPrefix(filepath.Base(renders[0]), "renderD"), 10, 32)
		if err != nil || minor < 128 {
			return nil, fmt.Errorf("invalid AMD render minor for %s", uuid)
		}
		pool = append(pool, domain.InteractiveGPU{UUID: uuid, Minor: uint32(minor)})
		if addresses != nil {
			addresses[uuid] = bdf
		}
	}
	nv, err := discoverDriverGPUs(nvidiaRoot, nvidia, addresses)
	if err != nil {
		return nil, err
	}
	return append(pool, nv...), nil
}

func shellGPUDeviceGroups(id string, groups []uint32) ([]uint32, error) {
	config, err := allocationDeviceConfig(id)
	if err != nil {
		return nil, err
	}
	// A running shell can gain a GPU on resize. Include device groups of the
	// fixed unit pool; the cgroup and private /dev enforce the current grant.
	var amd []string
	for _, uuid := range config.GPUUUIDs {
		if (domain.InteractiveGPU{UUID: uuid}).ResourceName() == domain.AMDResource {
			amd = append(amd, uuid)
		}
	}
	if len(amd) == 0 {
		return groups, nil
	}
	pool, err := unitGPUAddresses(amd, nil)
	if err != nil {
		return nil, err
	}
	for _, g := range pool {
		extra, err := amdCardGroups(g, deviceSourcePath)
		if err != nil {
			return nil, err
		}
		for _, gid := range extra {
			if !slices.Contains(groups, gid) {
				groups = append(groups, gid)
			}
		}
	}
	return groups, nil
}
