package domain

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	InteractiveFilesCapability     = "managed-interactive-files-v1"
	InteractiveMultiCapability     = "managed-interactive-multi-v1"
	InteractiveResourcesCapability = "managed-interactive-resources-v2"
	InteractiveInventoryFact       = "xirang.interactive.resources.v2"
	NVIDIAResource                 = "nvidia.com/gpu"
	AMDResource                    = "amd.com/gpu"
)

// InteractiveGPU identifies a whole physical device. MIG/MPS shares require a
// different inventory and accounting contract; they cannot masquerade as GPUs.
type InteractiveGPU struct {
	UUID  string `json:"uuid"`
	Minor uint32 `json:"minor"`
}

// ResourceName identifies the independent driver and resource accounting pool.
func (g InteractiveGPU) ResourceName() string {
	if strings.HasPrefix(g.UUID, "AMD-") {
		return AMDResource
	}
	return NVIDIAResource
}

func IsComputeGPUResource(name string) bool { return name == NVIDIAResource || name == AMDResource }

// The NVIDIA and DRM drivers have separate device major numbers, so the same
// minor can legitimately identify one card from each vendor.
type gpuDeviceNumber struct {
	resource string
	minor    uint32
}

func (g InteractiveGPU) deviceNumber() gpuDeviceNumber {
	return gpuDeviceNumber{g.ResourceName(), g.Minor}
}

// InteractiveNUMADomain is optional locality telemetry. Missing values remain
// unknown rather than being interpreted as socket zero or an exhausted pool.
type InteractiveNUMADomain struct {
	ID             uint32            `json:"id"`
	CPUs           string            `json:"cpus"`
	Socket         *uint32           `json:"socket,omitempty"`
	Distances      map[uint32]uint32 `json:"distances,omitempty"`
	FreeQuotaCores *uint32           `json:"freeQuotaCores,omitempty"`
}

type InteractiveInventory struct {
	GPUAffinity   map[string]PCIAffinity  `json:"gpuAffinity,omitempty"`
	GPUNUMANodes  map[string]uint32       `json:"gpuNumaNodes,omitempty"`
	NUMADomains   []InteractiveNUMADomain `json:"numaDomains,omitempty"`
	Version       uint32                  `json:"version"`
	ObservedAt    time.Time               `json:"observedAt"`
	GPUs          []InteractiveGPU        `json:"gpus,omitempty"`
	Cores         [][]uint32              `json:"cores,omitempty"` // every online SMT sibling of each core
	StorageOwners []string                `json:"storageOwners,omitempty"`
}

func (i InteractiveInventory) Validate() error {
	if i.Version != 2 || i.ObservedAt.IsZero() || len(i.GPUs) > 256 || len(i.Cores) > 4096 {
		return errors.New("invalid interactive resource inventory")
	}
	uuids, minors, cpus := map[string]bool{}, map[gpuDeviceNumber]bool{}, map[uint32]bool{}
	for _, g := range i.GPUs {
		if !ValidGPUUUID(g.UUID) || uuids[g.UUID] || minors[g.deviceNumber()] {
			return errors.New("invalid or duplicate GPU identity")
		}
		uuids[g.UUID], minors[g.deviceNumber()] = true, true
	}
	for _, core := range i.Cores {
		if len(core) == 0 || len(core) > 64 {
			return errors.New("invalid physical CPU core")
		}
		for _, cpu := range core {
			if cpu > 1<<20 || cpus[cpu] {
				return errors.New("duplicate CPU identity")
			}
			cpus[cpu] = true
		}
	}
	if len(i.NUMADomains) > 1024 || len(i.GPUNUMANodes) > len(uuids) {
		return errors.New("invalid NUMA inventory size")
	}
	nodes := map[uint32]bool{}
	nodeCPUs := map[uint32]bool{}
	for _, d := range i.NUMADomains {
		logical, err := ParseCPUSet(d.CPUs)
		if nodes[d.ID] || d.ID > 1<<20 || err != nil || len(nodeCPUs)+len(logical) > 4096 || len(d.Distances) > len(i.NUMADomains) || d.FreeQuotaCores != nil && *d.FreeQuotaCores > uint32(len(logical)) {
			return errors.New("invalid NUMA domain inventory")
		}
		nodes[d.ID] = true
		for _, cpu := range logical {
			if nodeCPUs[cpu] {
				return errors.New("overlapping NUMA CPU sets")
			}
			nodeCPUs[cpu] = true
		}
	}
	for _, d := range i.NUMADomains {
		for dest, distance := range d.Distances {
			if !nodes[dest] || distance == 0 || distance > 65535 {
				return errors.New("invalid NUMA distance")
			}
		}
	}
	for id, a := range i.GPUAffinity {
		if !uuids[id] || !a.Valid() {
			return errors.New("invalid GPU PCI affinity")
		}
	}
	for id, node := range i.GPUNUMANodes {
		if !uuids[id] || !nodes[node] {
			return errors.New("unknown GPU or NUMA domain in affinity map")
		}
	}
	for _, owner := range i.StorageOwners {
		if !ValidInteractiveID(owner) {
			return errors.New("invalid storage owner")
		}
	}
	return nil
}

func ValidGPUUUID(value string) bool {
	if address, amd := strings.CutPrefix(value, "AMD-"); amd {
		return len(address) == 12 && address[8] <= '1' && pciFunction.MatchString(address)
	}
	if len(value) != 40 || !strings.HasPrefix(value, "GPU-") {
		return false
	}
	for n, c := range value[4:] {
		if n == 8 || n == 13 || n == 18 || n == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func (inventory *InteractiveInventory) FreshAt(now time.Time) bool {
	return inventory != nil && !inventory.ObservedAt.IsZero() && !inventory.ObservedAt.After(now.Add(time.Minute)) && now.Sub(inventory.ObservedAt) <= 2*time.Minute
}

func InteractiveInventoryForNode(node Node, now time.Time) (InteractiveInventory, error) {
	var inventory InteractiveInventory
	if node.InteractiveResources == nil || !slices.Contains(node.Capabilities, InteractiveResourcesCapability) {
		return inventory, errors.New("node resource isolation inventory unavailable")
	}
	inventory = *node.InteractiveResources
	if err := inventory.Validate(); err != nil {
		return inventory, err
	}
	if !inventory.FreshAt(now) {
		return inventory, errors.New("node resource isolation inventory is stale")
	}
	return inventory, nil
}

// InteractiveResourceSet is an applied node contract. Job.Task.Resources is
// the capacity held at the controller, which may be larger during a transition.
type InteractiveResourceSet struct {
	Resources ResourceVector   `json:"resources"`
	CPUs      []uint32         `json:"cpus,omitempty"`
	GPUs      []InteractiveGPU `json:"gpus,omitempty"`
}

func (s InteractiveResourceSet) Validate() error {
	if s.Resources.Validate() != nil || s.Resources.MilliCPU <= 0 || s.Resources.MilliCPU > 1_000_000 || s.Resources.MemoryBytes <= 0 {
		return errors.New("invalid interactive resource quantities")
	}
	for name, n := range s.Resources.Devices {
		if !IsComputeGPUResource(name) || n <= 0 {
			return errors.New("unsupported interactive device type")
		}
	}
	counts := map[string]int64{}
	seenGPU, seenMinor, seenCPU := map[string]bool{}, map[gpuDeviceNumber]bool{}, map[uint32]bool{}
	for _, gpu := range s.GPUs {
		if !ValidGPUUUID(gpu.UUID) || seenGPU[gpu.UUID] || seenMinor[gpu.deviceNumber()] {
			return errors.New("invalid assigned GPU")
		}
		seenGPU[gpu.UUID], seenMinor[gpu.deviceNumber()] = true, true
		counts[gpu.ResourceName()]++
	}
	if !maps.Equal(counts, s.Resources.Devices) {
		return errors.New("GPU count differs from assigned identities")
	}
	for _, cpu := range s.CPUs {
		if cpu > 1<<20 || seenCPU[cpu] {
			return errors.New("invalid assigned CPU")
		}
		seenCPU[cpu] = true
	}
	if len(s.CPUs) > 0 && int64(len(s.CPUs))*1000 != s.Resources.MilliCPU {
		return errors.New("exclusive CPUs must reserve their full logical CPU capacity")
	}
	return nil
}

func (s InteractiveResourceSet) Equal(other InteractiveResourceSet) bool {
	return s.Resources.MilliCPU == other.Resources.MilliCPU && s.Resources.MemoryBytes == other.Resources.MemoryBytes && s.Resources.EphemeralStorageBytes == other.Resources.EphemeralStorageBytes && maps.Equal(s.Resources.Devices, other.Resources.Devices) && slices.Equal(s.CPUs, other.CPUs) && slices.Equal(s.GPUs, other.GPUs)
}
func (s InteractiveResourceSet) Extended() bool {
	return len(s.CPUs) > 0 || len(s.GPUs) > 0 || s.Resources.EphemeralStorageBytes > 0
}

func (s InteractiveResourceSet) ValidateInventory(inventory InteractiveInventory, owner string) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if err := inventory.Validate(); err != nil {
		return err
	}
	for _, g := range s.GPUs {
		if !slices.Contains(inventory.GPUs, g) {
			return errors.New("assigned GPU absent from verified pool")
		}
	}
	selected := map[uint32]bool{}
	for _, cpu := range s.CPUs {
		selected[cpu] = true
	}
	for _, core := range inventory.Cores {
		count := 0
		for _, cpu := range core {
			if selected[cpu] {
				count++
			}
		}
		if count != 0 && count != len(core) {
			return errors.New("exclusive CPU set omits SMT siblings")
		}
		for _, cpu := range core {
			delete(selected, cpu)
		}
	}
	if len(selected) > 0 {
		return errors.New("assigned CPU absent from verified pool")
	}
	if s.Resources.EphemeralStorageBytes > 0 && !slices.Contains(inventory.StorageOwners, owner) {
		return errors.New("managed project quota unavailable for account")
	}
	return nil
}

// HeldResources is the conservative component-wise envelope, including the
// union of identities (a same-count GPU replacement temporarily holds two).
func HeldInteractiveResources(a, b InteractiveResourceSet) ResourceVector {
	out := ResourceVector{MilliCPU: max(a.Resources.MilliCPU, b.Resources.MilliCPU), MemoryBytes: max(a.Resources.MemoryBytes, b.Resources.MemoryBytes), EphemeralStorageBytes: max(a.Resources.EphemeralStorageBytes, b.Resources.EphemeralStorageBytes)}
	ids := map[string]bool{}
	for _, g := range append(slices.Clone(a.GPUs), b.GPUs...) {
		if ids[g.UUID] {
			continue
		}
		ids[g.UUID] = true
		if out.Devices == nil {
			out.Devices = map[string]int64{}
		}
		out.Devices[g.ResourceName()]++
	}
	cpus := map[uint32]bool{}
	for _, cpu := range append(slices.Clone(a.CPUs), b.CPUs...) {
		cpus[cpu] = true
	}
	if len(cpus) > 0 {
		out.MilliCPU = max(out.MilliCPU, int64(len(cpus))*1000)
	}
	return out
}

type InteractiveResize struct {
	ID             string                 `json:"id"`
	Revision       uint64                 `json:"revision"`
	Target         InteractiveResourceSet `json:"target"`
	ExclusiveCores uint32                 `json:"exclusiveCores,omitempty"`
	RequestedAt    time.Time              `json:"requestedAt"`
}

type InteractiveResizeReceipt struct {
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
	Applied  bool   `json:"applied"`
	Reason   string `json:"reason,omitempty"`
}

func (a InteractiveAllocation) AppliedResources(fallback ResourceVector) InteractiveResourceSet {
	if a.Lease == nil {
		return InteractiveResourceSet{Resources: fallback}
	}
	return *a.Lease
}

func FormatCPUSet(cpus []uint32) string {
	values := slices.Clone(cpus)
	slices.Sort(values)
	values = slices.Compact(values)
	parts := []string{}
	for i := 0; i < len(values); i++ {
		start, end := values[i], values[i]
		for i+1 < len(values) && values[i+1] == end+1 {
			i++
			end = values[i]
		}
		part := strconv.FormatUint(uint64(start), 10)
		if end != start {
			part += fmt.Sprintf("-%d", end)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ",")
}

func ParseCPUSet(value string) ([]uint32, error) {
	if value == "" {
		return nil, nil
	}
	if len(value) > 65536 {
		return nil, errors.New("CPU list too long")
	}
	result := []uint32{}
	seen := map[uint32]bool{}
	for _, part := range strings.Split(value, ",") {
		first, last, has := strings.Cut(part, "-")
		a, err := strconv.ParseUint(first, 10, 20)
		if err != nil {
			return nil, err
		}
		b := a
		if has {
			b, err = strconv.ParseUint(last, 10, 20)
			if err != nil || b < a || b-a > 4096 {
				return nil, errors.New("invalid CPU range")
			}
		}
		for n := a; n <= b; n++ {
			if seen[uint32(n)] {
				return nil, errors.New("duplicate CPU")
			}
			seen[uint32(n)] = true
			result = append(result, uint32(n))
			if len(result) > 4096 {
				return nil, errors.New("too many CPUs")
			}
		}
	}
	slices.Sort(result)
	return result, nil
}

// Workspace reservations and usage outlive every compute allocation.
type InteractiveWorkspace struct {
	ID          string                `json:"id"`
	Identity    InteractiveIdentity   `json:"identity"`
	OwnerName   string                `json:"ownerName,omitempty"`
	Queue       string                `json:"queue,omitempty"`
	ProjectID   string                `json:"projectId,omitempty"`
	LimitBytes  int64                 `json:"limitBytes"`
	ActiveJobID string                `json:"activeJobId,omitempty"`
	Usage       InteractiveAllocation `json:"usage"`
	Bytes       uint64                `json:"bytes"`
	PeakBytes   uint64                `json:"peakBytes"`
	CreatedAt   time.Time             `json:"createdAt"`
}

func InteractiveWorkspaceID(identity InteractiveIdentity) string {
	hash := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%d", identity.OwnerID, identity.NodeID, identity.UID, identity.Revision)))
	return fmt.Sprintf("iw_%x", hash[:16])
}
