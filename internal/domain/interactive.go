package domain

import (
	"errors"
	"math"
	"math/bits"
	"regexp"
	"time"
)

const (
	JobKindInteractive              = "interactive"
	InteractiveCapability           = "managed-interactive-v1"
	InteractiveSettlementCapability = "managed-interactive-settlement-v1"
)

var interactiveIdentifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)

func ValidInteractiveID(value string) bool { return interactiveIdentifier.MatchString(value) }

// InteractiveIdentity is an administrator-owned binding, never an assertion
// made by the browser. The node independently checks its root-owned account map.
type InteractiveIdentity struct {
	Automatic bool   `json:"automatic,omitempty"`
	OwnerID   string `json:"ownerId"`
	NodeID    string `json:"nodeId"`
	Username  string `json:"username"`
	UID       uint32 `json:"uid"`
	GID       uint32 `json:"gid"`
	Revision  uint64 `json:"revision"`
	Enabled   bool   `json:"enabled"`
}

func (i InteractiveIdentity) Validate() error {
	if !ValidInteractiveID(i.OwnerID) || !ValidInteractiveID(i.NodeID) || !ValidInteractiveID(i.Username) ||
		i.UID == 0 || i.GID == 0 || i.Revision == 0 {
		return errors.New("invalid managed Unix identity")
	}
	return nil
}

type InteractiveEndSource string

const (
	InteractiveEndOwner InteractiveEndSource = "owner"
	InteractiveEndAdmin InteractiveEndSource = "administrator"
)

// InteractiveAllocation persists independently of all browser/SSH connections.
// Sequence and Counters acknowledge only durably committed node WAL records.
type InteractiveAllocation struct {
	EndRequestedBy  InteractiveEndSource      `json:"endRequestedBy,omitempty"`
	Identity        InteractiveIdentity       `json:"identity"`
	ExclusiveCores  uint32                    `json:"exclusiveCores,omitempty"`
	Lease           *InteractiveResourceSet   `json:"lease,omitempty"`
	Resize          *InteractiveResize        `json:"resize,omitempty"`
	LastResize      *InteractiveResizeReceipt `json:"lastResize,omitempty"`
	Revision        uint64                    `json:"revision"`
	ExpiresAt       time.Time                 `json:"expiresAt"`
	BootID          string                    `json:"bootId,omitempty"`
	Epoch           string                    `json:"epoch,omitempty"`
	Sequence        uint64                    `json:"sequence"`
	Counters        InteractiveCounters       `json:"counters"`
	Total           InteractiveCounters       `json:"total"`
	LastIntervalEnd time.Time                 `json:"lastIntervalEnd,omitempty"`
	AccountingGap   bool                      `json:"accountingGap,omitempty"`
	Final           bool                      `json:"final,omitempty"`
}

// FractionalCounter keeps the subsecond integral without overflowing by storing
// byte-nanoseconds in one uint64. Nanofraction is always less than one billion.
type FractionalCounter struct {
	Whole        uint64 `json:"whole"`
	Nanofraction uint32 `json:"nanofraction"`
}

func (c FractionalCounter) Valid() bool { return c.Nanofraction < 1_000_000_000 }

func (c FractionalCounter) Subtract(previous FractionalCounter) (FractionalCounter, error) {
	if !c.Valid() || !previous.Valid() || c.Whole < previous.Whole ||
		(c.Whole == previous.Whole && c.Nanofraction < previous.Nanofraction) {
		return FractionalCounter{}, errors.New("fractional counter regressed or is invalid")
	}
	whole := c.Whole - previous.Whole
	fraction := int64(c.Nanofraction) - int64(previous.Nanofraction)
	if fraction < 0 {
		whole--
		fraction += 1_000_000_000
	}
	return FractionalCounter{Whole: whole, Nanofraction: uint32(fraction)}, nil
}

func (c FractionalCounter) Add(other FractionalCounter) (FractionalCounter, error) {
	if !c.Valid() || !other.Valid() {
		return FractionalCounter{}, errors.New("invalid fractional counter")
	}
	fraction := uint64(c.Nanofraction) + uint64(other.Nanofraction)
	carry := fraction / 1_000_000_000
	if math.MaxUint64-c.Whole < other.Whole || math.MaxUint64-c.Whole-other.Whole < carry {
		return FractionalCounter{}, errors.New("fractional counter overflow")
	}
	return FractionalCounter{Whole: c.Whole + other.Whole + carry, Nanofraction: uint32(fraction % 1_000_000_000)}, nil
}

// Integrate uses the actual monotonic duration, retaining fractional seconds.
func (c FractionalCounter) Integrate(quantity uint64, elapsed time.Duration) (FractionalCounter, error) {
	if elapsed < 0 {
		return FractionalCounter{}, errors.New("negative sample interval")
	}
	hi, lo := bits.Mul64(quantity, uint64(elapsed))
	if hi >= 1_000_000_000 {
		return FractionalCounter{}, errors.New("sample integral overflow")
	}
	whole, fraction := bits.Div64(hi, lo, 1_000_000_000)
	return c.Add(FractionalCounter{Whole: whole, Nanofraction: uint32(fraction)})
}

type InteractiveCounters struct {
	CPUUsageMicros       uint64            `json:"cpuUsageMicros"`
	MemoryByteSeconds    FractionalCounter `json:"memoryByteSeconds"`
	GPUDeviceSeconds     FractionalCounter `json:"gpuDeviceSeconds"`
	WorkspaceByteSeconds FractionalCounter `json:"workspaceByteSeconds"`
	WallTimeNanos        uint64            `json:"wallTimeNanos"`
}

func (c InteractiveCounters) Subtract(previous InteractiveCounters) (InteractiveCounters, error) {
	if c.CPUUsageMicros < previous.CPUUsageMicros || c.WallTimeNanos < previous.WallTimeNanos {
		return InteractiveCounters{}, errors.New("interactive counters regressed")
	}
	memory, err := c.MemoryByteSeconds.Subtract(previous.MemoryByteSeconds)
	if err != nil {
		return InteractiveCounters{}, err
	}
	gpu, err := c.GPUDeviceSeconds.Subtract(previous.GPUDeviceSeconds)
	if err != nil {
		return InteractiveCounters{}, err
	}
	storage, err := c.WorkspaceByteSeconds.Subtract(previous.WorkspaceByteSeconds)
	if err != nil {
		return InteractiveCounters{}, err
	}
	return InteractiveCounters{WorkspaceByteSeconds: storage, CPUUsageMicros: c.CPUUsageMicros - previous.CPUUsageMicros,
		MemoryByteSeconds: memory, GPUDeviceSeconds: gpu, WallTimeNanos: c.WallTimeNanos - previous.WallTimeNanos}, nil
}

// InteractiveUsageRecord is an ordered WAL record. Final is legal only with
// EmptyVerified, after the node has sealed the receipt and prohibited restart.
// A new epoch explicitly reports a measurement gap; it never subtracts counters
// from a previous boot or a lost measurement process.
type InteractiveUsageRecord struct {
	JobID                string                    `json:"jobId"`
	AllocationID         string                    `json:"allocationId"`
	NodeID               string                    `json:"nodeId"`
	Revision             uint64                    `json:"revision"`
	BootID               string                    `json:"bootId"`
	Epoch                string                    `json:"epoch"`
	Sequence             uint64                    `json:"sequence"`
	IntervalStart        time.Time                 `json:"intervalStart"`
	IntervalEnd          time.Time                 `json:"intervalEnd"`
	Counters             InteractiveCounters       `json:"counters"`
	Gap                  bool                      `json:"gap,omitempty"`
	Final                bool                      `json:"final,omitempty"`
	EmptyVerified        bool                      `json:"emptyVerified,omitempty"`
	ExitCode             int32                     `json:"exitCode,omitempty"`
	Reason               string                    `json:"reason,omitempty"`
	Phase                string                    `json:"phase,omitempty"`
	KernelCPUUsageMicros uint64                    `json:"kernelCpuUsageMicros,omitempty"`
	WorkspaceBytes       uint64                    `json:"workspaceBytes,omitempty"`
	ResourceChange       *InteractiveResizeReceipt `json:"resourceChange,omitempty"`
}

type InteractiveUsageInterval struct {
	InteractiveUsageRecord
	OwnerID   string              `json:"ownerId"`
	OwnerName string              `json:"ownerName"`
	Delta     InteractiveCounters `json:"delta"`
	GapStart  *time.Time          `json:"gapStart,omitempty"`
}

func (j Job) IsInteractive() bool { return j.Kind == JobKindInteractive || j.Interactive != nil }

// HoldsInteractiveGPUResource includes both sides of an unapplied resize.
func (j Job) HoldsInteractiveGPUResource(resource string) bool {
	if j.Interactive == nil {
		return false
	}
	holds := func(lease InteractiveResourceSet) bool {
		for _, gpu := range lease.GPUs {
			if gpu.ResourceName() == resource {
				return true
			}
		}
		return false
	}
	return holds(j.Interactive.AppliedResources(j.Task.Resources)) || (j.Interactive.Resize != nil && holds(j.Interactive.Resize.Target))
}
func (j Job) HoldsInteractiveGPUs() bool {
	return j.HoldsInteractiveGPUResource(NVIDIAResource) || j.HoldsInteractiveGPUResource(AMDResource)
}
