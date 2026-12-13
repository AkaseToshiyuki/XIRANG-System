//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/link"
	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/cpuplacement"
	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

type deviceRule struct {
	deviceType uint32
	major      uint32
	minor      uint32
	anyMinor   bool
}

type deviceAuthorization struct {
	program *ebpf.Program
	link    link.Link
}

func (authorization *deviceAuthorization) Close() error {
	if authorization == nil {
		return nil
	}
	var result []error
	if authorization.link != nil {
		result = append(result, authorization.link.Close())
	}
	if authorization.program != nil {
		result = append(result, authorization.program.Close())
	}
	return errors.Join(result...)
}

func probeDeviceEnforcement(cgroupRoot string) error {
	path, err := os.MkdirTemp(cgroupRoot, ".xirang-device-probe-")
	if err != nil {
		return err
	}
	defer os.Remove(path)
	program, err := newDeviceProgram(baselineDeviceRules())
	if err != nil {
		return err
	}
	defer program.Close()
	attached, err := link.AttachCgroup(link.CgroupOptions{
		Path: path, Attach: ebpf.AttachCGroupDevice, Program: program,
	})
	if err != nil {
		return err
	}
	return attached.Close()
}

// GPU telemetry reads this without the placement lock so that an inventory
// refresh never waits for another job's device probe. Only the exact cgroup
// and assigned GPU pair qualify as a managed native compute client.
func (manager *CgroupManager) ownsGPUContext(cgroup, uuid string) bool {
	path, ok := strings.CutPrefix(cgroup, "0::/")
	if manager == nil || !ok || uuid == "" {
		return false
	}
	value, ok := manager.activeGroups.Load(filepath.Join(cpuplacement.CgroupRoot, path))
	if !ok {
		return false
	}
	group := value.(*assignmentCgroup)
	for resource, paths := range group.selectedDevices {
		if !domain.IsComputeGPUResource(resource) {
			continue
		}
		for _, p := range paths {
			if group.deviceUUIDs[p] == uuid {
				return true
			}
		}
	}
	return false
}

func (manager *CgroupManager) idleGPUIdentities(ctx context.Context, devices []DeviceInventory, requested map[string]int64) (map[string]bool, error) {
	var pool []domain.InteractiveGPU
	for _, device := range devices {
		path, uuid := device.Attributes["devicePath"], device.Attributes["uuid"]
		if requested[device.ResourceName] > 0 && domain.IsComputeGPUResource(device.ResourceName) && manager.devicePaths[device.ResourceName][path] && domain.ValidGPUUUID(uuid) {
			gpu := domain.InteractiveGPU{UUID: uuid}
			if gpu.ResourceName() != device.ResourceName {
				continue
			}
			if device.ResourceName == domain.AMDResource {
				minor, err := strconv.ParseUint(device.Attributes["renderMinor"], 10, 32)
				if err != nil {
					continue
				}
				gpu.Minor = uint32(minor)
			}
			pool = append(pool, gpu)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	free, err := manager.idleBatchGPUs(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("verify idle GPUs: %w", err)
	}
	idle := make(map[string]bool, len(free))
	for _, gpu := range free {
		idle[gpu.UUID] = true
	}
	return idle, nil
}

// selectDevices runs while the manager lock is held. Unknown locality remains
// eligible for unconstrained requests, but cannot satisfy an explicit NUMA mask.
func (group *assignmentCgroup) selectDevices(devices []DeviceInventory, resources *xirangv1.ResourceRequest, pool cpuplacement.QuotaPool, topo cpuplacement.Locality, idle map[string]bool) ([]cpuplacement.DeviceCandidate, error) {
	allowedNUMA, err := parseLinuxIDList(resources.NumaNodes)
	if err != nil {
		return nil, err
	}
	if resources.CpuSet != "" {
		// This exact CPU mask takes precedence even if some CPUs are currently
		// shared. Rank the devices against where the caller actually runs.
		cpus, err := domain.ParseCPUSet(resources.CpuSet)
		if err != nil {
			return nil, err
		}
		cores, err := cpuplacement.CoreMap(filepath.Join(group.manager.sysRoot, "devices/system/cpu"), cpus)
		if err != nil {
			cores = map[uint32]uint32{}
			for _, cpu := range cpus {
				cores[cpu] = cpu
			}
		}
		pool = cpuplacement.QuotaPool{Available: cpus, Cores: cores}
	}
	topo.SetAvailableCores(pool.Available, pool.Loads, pool.Cores)
	free := cpuplacement.FreeCoresByNode(pool.Available, pool.Loads, pool.Cores, topo)
	group.selectedDevices = make(map[string][]string, len(resources.Devices))
	group.deviceUUIDs = map[string]string{}
	groups := make(map[string][]cpuplacement.DeviceCandidate, len(resources.Devices))
	deviceByPath := make(map[string]DeviceInventory, len(devices))
	for resource, quantity := range resources.Devices {
		if quantity <= 0 || quantity > 1_000_000 {
			return nil, fmt.Errorf("invalid requested device quantity for %s", resource)
		}
	}
	for _, d := range devices {
		resource := d.ResourceName
		if resources.Devices[resource] == 0 || (domain.IsComputeGPUResource(resource) && !idle[d.Attributes["uuid"]]) {
			continue
		}
		p := filepath.Clean(d.Attributes["devicePath"])
		if !strings.HasPrefix(p, "/dev/") || !groupManagerDevicePathAllowed(group, resource, p) || group.manager.deviceOwners[p] != nil {
			continue
		}
		if _, err := deviceRuleForPath(p); err != nil {
			continue
		}
		candidate := cpuplacement.PCIDevice(group.manager.sysRoot, p, d.Attributes["pciAddress"], topo)
		if candidate.Node < 0 {
			if reported, err := strconv.Atoi(d.Attributes["numaNode"]); err == nil && reported >= 0 {
				candidate.Node = reported
			}
		}
		if len(allowedNUMA) > 0 && (candidate.Node < 0 || !allowedNUMA[uint32(candidate.Node)]) {
			continue
		}
		if seen, ok := deviceByPath[p]; ok {
			if resource != seen.ResourceName || d.Attributes["uuid"] != seen.Attributes["uuid"] {
				return nil, fmt.Errorf("conflicting inventory identities for %s", p)
			}
			continue
		}
		deviceByPath[p] = d
		groups[resource] = append(groups[resource], candidate)
	}
	for resource, quantity := range resources.Devices {
		if available := len(groups[resource]); int64(available) < quantity {
			return nil, fmt.Errorf("requested %d %s devices but only %d free enforceable devices match", quantity, resource, available)
		}
	}
	selected := cpuplacement.RankDevicePools(groups, resources.Devices, nil, int((resources.MilliCpu-1)/1000+1), free, topo)
	if len(selected) == 0 && len(resources.Devices) != 0 {
		return nil, errors.New("no enforceable placement satisfies the requested devices")
	}
	for _, candidate := range selected {
		d := deviceByPath[candidate.ID]
		group.selectedDevices[d.ResourceName] = append(group.selectedDevices[d.ResourceName], candidate.ID)
		if uuid := d.Attributes["uuid"]; domain.IsComputeGPUResource(d.ResourceName) && domain.ValidGPUUUID(uuid) {
			group.deviceUUIDs[candidate.ID] = uuid
		}
	}
	return selected, nil
}

func (group *assignmentCgroup) authorizeDevices(devices []DeviceInventory) error {
	rules := baselineDeviceRules()
	for _, paths := range group.selectedDevices {
		for _, p := range paths {
			rule, err := deviceRuleForPath(p)
			if err != nil {
				return fmt.Errorf("authorize selected device %s: %w", p, err)
			}
			rules = append(rules, rule)
		}
	}
	if len(group.selectedDevices[domain.AMDResource]) > 0 {
		kfd, err := deviceRuleForPath("/dev/kfd")
		if err != nil {
			return fmt.Errorf("authorize AMD compute interface: %w", err)
		}
		rules = append(rules, kfd)
	}
	if len(group.selectedDevices["nvidia.com/gpu"]) > 0 {
		// The proprietary NVIDIA driver probes every numbered GPU device before
		// applying CUDA_VISIBLE_DEVICES. Returning EPERM for an unselected but
		// present /dev/nvidiaN makes CUDA initialization fail on multi-GPU
		// hosts. Authorize the numbered peers for driver discovery and keep the
		// scheduler-selected set in CUDA_VISIBLE_DEVICES/XIRANG_ASSIGNED_DEVICES.
		// Strong per-GPU isolation will require a device mount namespace in
		// addition to the cgroup filter.
		for _, device := range devices {
			if device.ResourceName != "nvidia.com/gpu" {
				continue
			}
			path := filepath.Clean(device.Attributes["devicePath"])
			if !groupManagerDevicePathAllowed(group, "nvidia.com/gpu", path) {
				continue
			}
			if rule, ruleErr := deviceRuleForPath(path); ruleErr == nil {
				rules = append(rules, rule)
			}
		}
		paths := []string{"/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools", "/dev/nvidia-modeset"}
		// Recent proprietary drivers expose capability nodes separately from
		// the GPU and UVM devices. CUDA may inspect these during initialization
		// even when MIG is disabled, so include the existing capability nodes;
		// normal Unix ownership and mode checks still apply inside the task.
		if capabilityPaths, globErr := filepath.Glob("/dev/nvidia-caps/*"); globErr == nil {
			paths = append(paths, capabilityPaths...)
		}
		for _, path := range paths {
			if rule, err := deviceRuleForPath(path); err == nil {
				rules = append(rules, rule)
			}
		}
	}
	auth, err := group.manager.attachDeviceRules(group.path, uniqueDeviceRules(rules))
	if err == nil {
		group.deviceLink = auth
	}
	return err
}

// CPU-only native tasks keep ordinary device access, but must not be able to
// use the task user's render/video groups to access leased ROCm devices.
func (group *assignmentCgroup) denyUnrequestedAMD() error {
	denied, err := unrequestedAMDDeviceRules("/dev/kfd", group.manager.devicePaths[domain.AMDResource])
	if err != nil || len(denied) == 0 {
		return err
	}
	group.deviceLink, err = attachDeviceFilter(group.path, denied, false)
	return err
}

func unrequestedAMDDeviceRules(kfd string, paths map[string]bool) ([]deviceRule, error) {
	// KFD can appear after agent startup or remain accessible even when
	// topology and DAC checks exclude every render node from the managed pool.
	nodes := append(slices.Sorted(maps.Keys(paths)), kfd)
	var denied []deviceRule
	for _, p := range nodes {
		rule, err := deviceRuleForPath(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		denied = append(denied, rule)
	}
	return uniqueDeviceRules(denied), nil
}

func attachCgroupDeviceRules(path string, rules []deviceRule) (io.Closer, error) {
	return attachDeviceFilter(path, rules, true)
}
func attachDeviceFilter(path string, rules []deviceRule, grant bool) (io.Closer, error) {
	program, err := newDeviceFilter(rules, grant)
	if err != nil {
		return nil, fmt.Errorf("load cgroup device authorization: %w", err)
	}
	attached, err := link.AttachCgroup(link.CgroupOptions{
		Path: path, Attach: ebpf.AttachCGroupDevice, Program: program,
	})
	if err != nil {
		program.Close()
		return nil, fmt.Errorf("attach cgroup device authorization: %w", err)
	}
	return &deviceAuthorization{program: program, link: attached}, nil
}

func groupManagerDevicePathAllowed(group *assignmentCgroup, resource, path string) bool {
	if group == nil || group.manager == nil {
		return false
	}
	return group.manager.devicePaths[resource][path]
}

func baselineDeviceRules() []deviceRule {
	return []deviceRule{
		{deviceType: unix.BPF_DEVCG_DEV_CHAR, major: 1, minor: 3},
		{deviceType: unix.BPF_DEVCG_DEV_CHAR, major: 1, minor: 5},
		{deviceType: unix.BPF_DEVCG_DEV_CHAR, major: 1, minor: 7},
		{deviceType: unix.BPF_DEVCG_DEV_CHAR, major: 1, minor: 8},
		{deviceType: unix.BPF_DEVCG_DEV_CHAR, major: 1, minor: 9},
		{deviceType: unix.BPF_DEVCG_DEV_CHAR, major: 5, minor: 0},
		{deviceType: unix.BPF_DEVCG_DEV_CHAR, major: 5, minor: 2},
		{deviceType: unix.BPF_DEVCG_DEV_CHAR, major: 136, anyMinor: true},
	}
}

func deviceRuleForPath(path string) (deviceRule, error) {
	info, err := os.Stat(path)
	if err != nil {
		return deviceRule{}, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return deviceRule{}, errors.New("device metadata is unavailable")
	}
	deviceType := uint32(unix.BPF_DEVCG_DEV_CHAR)
	if info.Mode()&os.ModeDevice == 0 {
		return deviceRule{}, errors.New("path is not a device")
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		deviceType = uint32(unix.BPF_DEVCG_DEV_BLOCK)
	}
	return deviceRule{
		deviceType: deviceType, major: uint32(unix.Major(uint64(stat.Rdev))), minor: uint32(unix.Minor(uint64(stat.Rdev))),
	}, nil
}

func uniqueDeviceRules(rules []deviceRule) []deviceRule {
	seen := make(map[deviceRule]bool, len(rules))
	result := make([]deviceRule, 0, len(rules))
	for _, rule := range rules {
		if !seen[rule] {
			seen[rule] = true
			result = append(result, rule)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].deviceType != result[j].deviceType {
			return result[i].deviceType < result[j].deviceType
		}
		if result[i].major != result[j].major {
			return result[i].major < result[j].major
		}
		if result[i].anyMinor != result[j].anyMinor {
			return result[i].anyMinor
		}
		return result[i].minor < result[j].minor
	})
	return result
}

func newDeviceProgram(rules []deviceRule) (*ebpf.Program, error) { return newDeviceFilter(rules, true) }
func newDeviceFilter(rules []deviceRule, grant bool) (*ebpf.Program, error) {
	var matched int32
	if grant {
		matched = 1
	}
	instructions := asm.Instructions{
		asm.LoadMem(asm.R2, asm.R1, 4, asm.Word),
		asm.LoadMem(asm.R3, asm.R1, 8, asm.Word),
		asm.LoadMem(asm.R4, asm.R1, 0, asm.Word),
		asm.And.Imm(asm.R4, 0xffff),
	}
	for index, rule := range rules {
		next := fmt.Sprintf("device_rule_%d", index)
		instructions = append(instructions,
			asm.JNE.Imm(asm.R4, int32(rule.deviceType), next),
			asm.JNE.Imm(asm.R2, int32(rule.major), next),
		)
		if rule.anyMinor {
			instructions = append(instructions, asm.Ja.Label("matched"))
		} else {
			instructions = append(instructions, asm.JEq.Imm(asm.R3, int32(rule.minor), "matched"))
		}
		instructions = append(instructions, asm.Mov.Imm(asm.R0, 0).WithSymbol(next))
	}
	instructions = append(instructions,
		asm.Mov.Imm(asm.R0, 1-matched),
		asm.Return(),
		asm.Mov.Imm(asm.R0, matched).WithSymbol("matched"),
		asm.Return(),
	)
	return ebpf.NewProgramWithOptions(&ebpf.ProgramSpec{
		Name: "xirang_devices", Type: ebpf.CGroupDevice, AttachType: ebpf.AttachCGroupDevice,
		Instructions: instructions, License: "GPL",
	}, ebpf.ProgramOptions{LogLevel: ebpf.LogLevelInstruction, LogSizeStart: 1 << 20})
}

func parseLinuxIDList(value string) (map[uint32]bool, error) {
	result := make(map[uint32]bool)
	if value == "" {
		return result, nil
	}
	if !validCPUList(value) {
		return nil, errors.New("invalid Linux ID list")
	}
	for _, part := range strings.Split(value, ",") {
		startText, endText, found := strings.Cut(part, "-")
		start, err := strconv.ParseUint(startText, 10, 32)
		if err != nil {
			return nil, errors.New("invalid Linux ID list")
		}
		end := start
		if found {
			end, err = strconv.ParseUint(endText, 10, 32)
			if err != nil || end < start || end-start > 1_000_000 {
				return nil, errors.New("invalid Linux ID list range")
			}
		}
		for current := start; current <= end; current++ {
			result[uint32(current)] = true
		}
	}
	return result, nil
}

func validCPUList(value string) bool {
	if value == "" || len(value) > 4096 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && character != ',' && character != '-' {
			return false
		}
	}
	return true
}
