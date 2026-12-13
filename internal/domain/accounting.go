package domain

import (
	"math"
	"time"
)

// DailyUsage is a controller-owned aggregate of cumulative Agent counters.
// Raw units are retained so changing display precision never changes evidence.
type DailyUsage struct {
	Date                 string `json:"date"`
	OwnerID              string `json:"ownerId"`
	OwnerName            string `json:"ownerName,omitempty"`
	CPUUsageMicros       uint64 `json:"cpuUsageMicros"`
	MemoryByteSeconds    uint64 `json:"memoryByteSeconds"`
	GPUDeviceSeconds     uint64 `json:"gpuDeviceSeconds"`
	WallTimeMillis       uint64 `json:"wallTimeMillis"`
	WorkspaceByteSeconds uint64 `json:"workspaceByteSeconds"`
	PeakWorkspaceBytes   uint64 `json:"peakWorkspaceBytes"`
}

// AddCounters combines usage periods with the same saturation rules as the durable ledger.
func (usage *DailyUsage) AddCounters(delta DailyUsage) {
	add := func(current, extra uint64) uint64 { return current + min(math.MaxUint64-current, extra) }
	usage.CPUUsageMicros = add(usage.CPUUsageMicros, delta.CPUUsageMicros)
	usage.MemoryByteSeconds = add(usage.MemoryByteSeconds, delta.MemoryByteSeconds)
	usage.GPUDeviceSeconds = add(usage.GPUDeviceSeconds, delta.GPUDeviceSeconds)
	usage.WorkspaceByteSeconds = add(usage.WorkspaceByteSeconds, delta.WorkspaceByteSeconds)
	usage.WallTimeMillis = add(usage.WallTimeMillis, delta.WallTimeMillis)
	usage.PeakWorkspaceBytes = max(usage.PeakWorkspaceBytes, delta.PeakWorkspaceBytes)
}

// BillingRate is immutable once created. A replacement is a new version with
// a later EffectiveAt timestamp, preserving historical invoice reproducibility.
type BillingRate struct {
	ID                  string    `json:"id"`
	Currency            string    `json:"currency"`
	CPUCoreHourMicros   int64     `json:"cpuCoreHourMicros"`
	MemoryGiBHourMicros int64     `json:"memoryGiBHourMicros"`
	GPUDeviceHourMicros int64     `json:"gpuDeviceHourMicros"`
	StorageGiBDayMicros int64     `json:"storageGiBDayMicros"`
	EffectiveAt         time.Time `json:"effectiveAt"`
	CreatedAt           time.Time `json:"createdAt"`
	CreatedBy           string    `json:"createdBy"`
}

type UsageCost struct {
	SharedStorageCostMicros int64 `json:"sharedStorageCostMicros,omitempty"` // Included in StorageCostMicros.
	CPUCostMicros           int64 `json:"cpuCostMicros"`
	MemoryCostMicros        int64 `json:"memoryCostMicros"`
	GPUCostMicros           int64 `json:"gpuCostMicros"`
	StorageCostMicros       int64 `json:"storageCostMicros"`
	TotalCostMicros         int64 `json:"totalCostMicros"`
}

// CurrencyCosts retains each original denomination. Scalar cost fields apply to single-currency results.
type CurrencyCosts map[string]UsageCost

type SharedStorageMeter struct {
	SharedStorageGiBDays        float64 `json:"sharedStorageGiBDays,omitempty"`
	SharedStorageMeteredSeconds float64 `json:"sharedStorageMeteredSeconds,omitempty"`
}

type DailyUsageCost struct {
	Currency        string        `json:"currency"`
	CostsByCurrency CurrencyCosts `json:"costsByCurrency,omitempty"`
	SharedStorageMeter
	DailyUsage
	Cost             UsageCost            `json:"cost"`
	InteractiveUsage *InteractiveCounters `json:"interactiveUsage,omitempty"`
}

// PersonalSharedUsage is a current observation, independent of the billing period.
type PersonalSharedUsage struct {
	Bytes      uint64    `json:"bytes"`
	ObservedAt time.Time `json:"observedAt"`
	OwnerName  string    `json:"-"`
}

// SharedStorageInterval covers two successive complete personal directory samples.
type SharedStorageInterval struct {
	OwnerID, OwnerName string
	Start, End         time.Time
	Bytes              uint64
}

type UsageSummary struct {
	CostsByCurrency CurrencyCosts `json:"costsByCurrency,omitempty"`
	SharedStorageMeter
	PersonalSharedUsage  *PersonalSharedUsage `json:"personalSharedUsage,omitempty"`
	OwnerID              string               `json:"ownerId,omitempty"`
	OwnerName            string               `json:"ownerName,omitempty"`
	From                 string               `json:"from"`
	To                   string               `json:"to"`
	Currency             string               `json:"currency"`
	CPUUsageMicros       uint64               `json:"cpuUsageMicros"`
	MemoryByteSeconds    uint64               `json:"memoryByteSeconds"`
	GPUDeviceSeconds     uint64               `json:"gpuDeviceSeconds"`
	WallTimeMillis       uint64               `json:"wallTimeMillis"`
	WorkspaceByteSeconds uint64               `json:"workspaceByteSeconds"`
	PeakWorkspaceBytes   uint64               `json:"peakWorkspaceBytes"`
	Cost                 UsageCost            `json:"cost"`
	Daily                []DailyUsageCost     `json:"daily"`
	InteractiveUsage     *InteractiveCounters `json:"interactiveUsage,omitempty"`
	StorageMeasured      bool                 `json:"storageMeasured,omitempty"`
	AccountingGap        bool                 `json:"accountingGap,omitempty"`
	TimeSplitEstimated   bool                 `json:"timeSplitEstimated,omitempty"`
}

// PersonalBill prices one UTC day. DailyOnly holds legacy batch samples without hourly records.
type PersonalBill struct {
	CostsByCurrency    CurrencyCosts  `json:"costsByCurrency,omitempty"`
	DailyOnlyCurrency  string         `json:"dailyOnlyCurrency,omitempty"`
	Date               string         `json:"date"`
	Currency           string         `json:"currency"`
	Hours              []HourlyCharge `json:"hours"`
	DailyOnly          *UsageCost     `json:"dailyOnly,omitempty"`
	Total              UsageCost      `json:"total"`
	AccountingGap      bool           `json:"accountingGap,omitempty"`
	TimeSplitEstimated bool           `json:"timeSplitEstimated,omitempty"`
}
type HourlyCharge struct {
	Currency        string        `json:"currency"`
	CostsByCurrency CurrencyCosts `json:"costsByCurrency,omitempty"`
	Hour            string        `json:"hour"`
	Cost            UsageCost     `json:"cost"`
}
