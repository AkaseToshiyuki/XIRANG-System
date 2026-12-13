// Package interactive owns persistent managed compute terminals. Browser
// connections never own workload lifetime or reservation release.
package interactive

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/domain"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	DefaultConfigPath     = "/etc/xirang/interactive.json"
	DefaultStateDirectory = "/var/lib/xirang-interactive"
	DefaultBinaryPath     = "/usr/local/bin/xirang-interactive"
	DefaultLoginPath      = "/usr/local/bin/xirang-interactive-login"
	MaximumDuration       = time.Duration(domain.MaxSupportedJobTimeoutSeconds) * time.Second
	MaxFrameBytes         = 64 << 10
	MaxDownloadChunk      = 256 << 10
)

var (
	ErrUnavailable = errors.New("managed interactive execution unavailable")
	ErrInvalid     = errors.New("invalid managed interactive request")
	ErrConflict    = errors.New("managed interactive state conflict")
)

type Spec struct {
	JobID        string                     `json:"jobId"`
	AllocationID string                     `json:"allocationId"`
	Identity     domain.InteractiveIdentity `json:"identity"`
	CPUs         []uint32                   `json:"cpus,omitempty"`
	GPUs         []domain.InteractiveGPU    `json:"gpus,omitempty"`
	Resources    domain.ResourceVector      `json:"resources"`
	Revision     uint64                     `json:"revision"`
	ExpiresAt    time.Time                  `json:"expiresAt"`
}

func (s Spec) Validate() error {
	if !domain.ValidInteractiveID(s.JobID) || !domain.ValidInteractiveID(s.AllocationID) || len(s.AllocationID) > 48 ||
		s.Identity.Validate() != nil || !s.Identity.Enabled || s.Revision == 0 || s.ExpiresAt.IsZero() ||
		s.Resources.Validate() != nil || s.Resources.MilliCPU <= 0 || s.Resources.MilliCPU > 1_000_000 ||
		s.Resources.MemoryBytes < 16<<20 || s.ResourceSet().Validate() != nil {
		return ErrInvalid
	}
	return nil
}

func SpecForJob(job domain.Job) (Spec, error) {
	if job.Interactive == nil {
		return Spec{}, ErrInvalid
	}
	lease := job.Interactive.AppliedResources(job.Task.Resources)
	spec := Spec{CPUs: lease.CPUs, GPUs: lease.GPUs, JobID: job.ID, AllocationID: job.AssignmentID, Identity: job.Interactive.Identity, Resources: lease.Resources,
		Revision: job.Interactive.Revision, ExpiresAt: job.Interactive.ExpiresAt}
	return spec, spec.Validate()
}

func (s Spec) ResourceSet() domain.InteractiveResourceSet {
	return domain.InteractiveResourceSet{Resources: s.Resources, CPUs: s.CPUs, GPUs: s.GPUs}
}

func (s Spec) Proto() *xirangv1.StartInteractive {
	gpus := make([]*xirangv1.InteractiveGPU, 0, len(s.GPUs))
	for _, g := range s.GPUs {
		gpus = append(gpus, &xirangv1.InteractiveGPU{Uuid: g.UUID, Minor: g.Minor})
	}
	version := uint32(0)
	if s.ResourceSet().Extended() || s.Revision > 1 {
		version = 2
	}
	return &xirangv1.StartInteractive{ExclusiveCpus: s.CPUs, Gpus: gpus, IsolationVersion: version, JobId: s.JobID, AllocationId: s.AllocationID, Revision: s.Revision, ExpiresAt: timestamppb.New(s.ExpiresAt),
		Identity:  &xirangv1.ManagedUnixIdentity{Automatic: s.Identity.Automatic, OwnerId: s.Identity.OwnerID, NodeId: s.Identity.NodeID, Username: s.Identity.Username, Uid: s.Identity.UID, Gid: s.Identity.GID, Revision: s.Identity.Revision},
		Resources: &xirangv1.ResourceRequest{MilliCpu: s.Resources.MilliCPU, MemoryBytes: uint64(s.Resources.MemoryBytes), EphemeralStorageBytes: uint64(s.Resources.EphemeralStorageBytes), Devices: s.Resources.Devices}}
}

func SpecFromProto(message *xirangv1.StartInteractive) (Spec, error) {
	if message == nil || message.Identity == nil || message.Resources == nil || message.ExpiresAt == nil || message.ExpiresAt.CheckValid() != nil {
		return Spec{}, ErrInvalid
	}
	if message.Resources.MemoryBytes > math.MaxInt64 || message.Resources.EphemeralStorageBytes > math.MaxInt64 {
		return Spec{}, ErrInvalid
	}
	if message.IsolationVersion != 0 && message.IsolationVersion != 2 {
		return Spec{}, ErrInvalid
	}
	gpus := []domain.InteractiveGPU{}
	for _, g := range message.Gpus {
		if g == nil {
			return Spec{}, ErrInvalid
		}
		gpus = append(gpus, domain.InteractiveGPU{UUID: g.Uuid, Minor: g.Minor})
	}
	i := message.Identity
	spec := Spec{CPUs: message.ExclusiveCpus, GPUs: gpus, JobID: message.JobId, AllocationID: message.AllocationId, Revision: message.Revision, ExpiresAt: message.ExpiresAt.AsTime(),
		Identity:  domain.InteractiveIdentity{Automatic: i.Automatic, OwnerID: i.OwnerId, NodeID: i.NodeId, Username: i.Username, UID: i.Uid, GID: i.Gid, Revision: i.Revision, Enabled: true},
		Resources: domain.ResourceVector{MilliCPU: message.Resources.MilliCpu, MemoryBytes: int64(message.Resources.MemoryBytes), EphemeralStorageBytes: int64(message.Resources.EphemeralStorageBytes), Devices: message.Resources.Devices}}
	if (spec.ResourceSet().Extended() || spec.Revision > 1) && message.IsolationVersion != 2 {
		return Spec{}, ErrInvalid
	}
	return spec, spec.Validate()
}

func UsageProto(record domain.InteractiveUsageRecord) *xirangv1.InteractiveUsage {
	var change *xirangv1.InteractiveResizeReceipt
	if r := record.ResourceChange; r != nil {
		change = &xirangv1.InteractiveResizeReceipt{Id: r.ID, Revision: r.Revision, Applied: r.Applied, Reason: r.Reason}
	}
	return &xirangv1.InteractiveUsage{WorkspaceBytes: record.WorkspaceBytes, WorkspaceByteSeconds: &xirangv1.FractionalUsageCounter{Whole: record.Counters.WorkspaceByteSeconds.Whole, Nanofraction: record.Counters.WorkspaceByteSeconds.Nanofraction}, ResourceChange: change, JobId: record.JobID, AllocationId: record.AllocationID, Revision: record.Revision, BootId: record.BootID, Epoch: record.Epoch, Sequence: record.Sequence,
		IntervalStart: timestamppb.New(record.IntervalStart), IntervalEnd: timestamppb.New(record.IntervalEnd),
		CpuUsageMicros: record.Counters.CPUUsageMicros, WallTimeNanos: record.Counters.WallTimeNanos,
		MemoryByteSeconds: &xirangv1.FractionalUsageCounter{Whole: record.Counters.MemoryByteSeconds.Whole, Nanofraction: record.Counters.MemoryByteSeconds.Nanofraction},
		GpuDeviceSeconds:  &xirangv1.FractionalUsageCounter{Whole: record.Counters.GPUDeviceSeconds.Whole, Nanofraction: record.Counters.GPUDeviceSeconds.Nanofraction},
		Gap:               record.Gap, Final: record.Final, EmptyVerified: record.EmptyVerified, ExitCode: record.ExitCode, Reason: record.Reason, Phase: record.Phase, KernelCpuUsageMicros: record.KernelCPUUsageMicros}
}

func UsageFromProto(nodeID string, message *xirangv1.InteractiveUsage) (domain.InteractiveUsageRecord, error) {
	if message == nil || message.IntervalStart == nil || message.IntervalEnd == nil || message.IntervalStart.CheckValid() != nil || message.IntervalEnd.CheckValid() != nil ||
		message.MemoryByteSeconds == nil || message.GpuDeviceSeconds == nil {
		return domain.InteractiveUsageRecord{}, ErrInvalid
	}
	if message.Phase != "prepared" && message.Phase != "running" && message.Phase != "stopping" && message.Phase != "final" && message.Phase != "storage" {
		return domain.InteractiveUsageRecord{}, ErrInvalid
	}
	if message.Final != (message.Phase == "final") {
		return domain.InteractiveUsageRecord{}, ErrInvalid
	}
	storage := domain.FractionalCounter{}
	if message.WorkspaceByteSeconds != nil {
		storage = domain.FractionalCounter{Whole: message.WorkspaceByteSeconds.Whole, Nanofraction: message.WorkspaceByteSeconds.Nanofraction}
	}
	var change *domain.InteractiveResizeReceipt
	if r := message.ResourceChange; r != nil {
		if !domain.ValidInteractiveID(r.Id) || r.Revision == 0 || len(r.Reason) > 2048 {
			return domain.InteractiveUsageRecord{}, ErrInvalid
		}
		change = &domain.InteractiveResizeReceipt{ID: r.Id, Revision: r.Revision, Applied: r.Applied, Reason: r.Reason}
	}
	return domain.InteractiveUsageRecord{WorkspaceBytes: message.WorkspaceBytes, ResourceChange: change, JobID: message.JobId, AllocationID: message.AllocationId, NodeID: nodeID, Revision: message.Revision,
		BootID: message.BootId, Epoch: message.Epoch, Sequence: message.Sequence, IntervalStart: message.IntervalStart.AsTime(), IntervalEnd: message.IntervalEnd.AsTime(),
		Counters: domain.InteractiveCounters{WorkspaceByteSeconds: storage, CPUUsageMicros: message.CpuUsageMicros, WallTimeNanos: message.WallTimeNanos,
			MemoryByteSeconds: domain.FractionalCounter{Whole: message.MemoryByteSeconds.Whole, Nanofraction: message.MemoryByteSeconds.Nanofraction},
			GPUDeviceSeconds:  domain.FractionalCounter{Whole: message.GpuDeviceSeconds.Whole, Nanofraction: message.GpuDeviceSeconds.Nanofraction}},
		Gap: message.Gap, Final: message.Final, EmptyVerified: message.EmptyVerified, ExitCode: message.ExitCode, Reason: message.Reason, Phase: message.Phase, KernelCPUUsageMicros: message.KernelCpuUsageMicros}, nil
}

func randomID(bytes int) (string, error) {
	value := make([]byte, bytes)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func InventoryProto(inventory domain.InteractiveInventory) *xirangv1.InteractiveResourceInventory {
	out := &xirangv1.InteractiveResourceInventory{Version: inventory.Version, ObservedAt: timestamppb.New(inventory.ObservedAt), StorageOwners: inventory.StorageOwners}
	for _, g := range inventory.GPUs {
		out.Gpus = append(out.Gpus, &xirangv1.InteractiveGPU{Uuid: g.UUID, Minor: g.Minor})
		if a, ok := inventory.GPUAffinity[g.UUID]; ok {
			if out.GpuAffinity == nil {
				out.GpuAffinity = map[string]*xirangv1.PCIAffinity{}
			}
			out.GpuAffinity[g.UUID] = &xirangv1.PCIAffinity{PciPath: a.PCIPath, LocalCpus: a.LocalCPUs}
		}
		// The Agent may have filtered unavailable GPUs after topology discovery.
		if node, ok := inventory.GPUNUMANodes[g.UUID]; ok {
			if out.GpuNumaNodes == nil {
				out.GpuNumaNodes = make(map[string]uint32)
			}
			out.GpuNumaNodes[g.UUID] = node
		}
	}
	for _, d := range inventory.NUMADomains {
		out.NumaDomains = append(out.NumaDomains, &xirangv1.InteractiveNUMADomain{Id: d.ID, Cpus: d.CPUs, Socket: d.Socket, Distances: d.Distances, FreeQuotaCores: d.FreeQuotaCores})
	}
	for _, core := range inventory.Cores {
		out.Cores = append(out.Cores, &xirangv1.InteractiveCPUCore{Threads: core})
	}
	return out
}
func InventoryFromProto(message *xirangv1.InteractiveResourceInventory) (domain.InteractiveInventory, error) {
	if message == nil || message.ObservedAt == nil || message.ObservedAt.CheckValid() != nil {
		return domain.InteractiveInventory{}, ErrInvalid
	}
	out := domain.InteractiveInventory{Version: message.Version, ObservedAt: message.ObservedAt.AsTime(), StorageOwners: message.StorageOwners}
	out.GPUNUMANodes = message.GpuNumaNodes
	if len(message.GpuAffinity) > len(message.Gpus) {
		return out, ErrInvalid
	}
	if len(message.GpuAffinity) > 0 {
		out.GPUAffinity = map[string]domain.PCIAffinity{}
	}
	for id, a := range message.GpuAffinity {
		if a == nil {
			return out, ErrInvalid
		}
		out.GPUAffinity[id] = domain.PCIAffinity{PCIPath: a.PciPath, LocalCPUs: a.LocalCpus}
	}
	for _, d := range message.NumaDomains {
		if d == nil {
			return out, ErrInvalid
		}
		out.NUMADomains = append(out.NUMADomains, domain.InteractiveNUMADomain{ID: d.Id, CPUs: d.Cpus, Socket: d.Socket, Distances: d.Distances, FreeQuotaCores: d.FreeQuotaCores})
	}
	for _, g := range message.Gpus {
		if g == nil {
			return out, ErrInvalid
		}
		out.GPUs = append(out.GPUs, domain.InteractiveGPU{UUID: g.Uuid, Minor: g.Minor})
	}
	for _, core := range message.Cores {
		if core == nil {
			return out, ErrInvalid
		}
		out.Cores = append(out.Cores, core.Threads)
	}
	return out, out.Validate()
}
