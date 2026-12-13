package domain

import (
	"errors"
	"fmt"
	"math"
)

// ResourceVector is the scheduler's canonical consumable-resource representation.
// CPU is expressed in millicores; byte values always use base-2 byte counts.
type ResourceVector struct {
	MilliCPU              int64            `json:"milliCpu"`
	MemoryBytes           int64            `json:"memoryBytes"`
	EphemeralStorageBytes int64            `json:"ephemeralStorageBytes"`
	Devices               map[string]int64 `json:"devices,omitempty"`
}

// Validate rejects values that cannot represent a schedulable resource quantity.
func (r ResourceVector) Validate() error {
	if r.MilliCPU < 0 || r.MemoryBytes < 0 || r.EphemeralStorageBytes < 0 {
		return errors.New("resource quantities cannot be negative")
	}
	for name, quantity := range r.Devices {
		if name == "" {
			return errors.New("device resource name cannot be empty")
		}
		if quantity < 0 {
			return fmt.Errorf("device %q quantity cannot be negative", name)
		}
	}
	return nil
}

// Fits reports whether available can satisfy requested without overcommit.
func (available ResourceVector) Fits(requested ResourceVector) bool {
	if available.MilliCPU < requested.MilliCPU ||
		available.MemoryBytes < requested.MemoryBytes ||
		available.EphemeralStorageBytes < requested.EphemeralStorageBytes {
		return false
	}
	for name, quantity := range requested.Devices {
		if available.Devices[name] < quantity {
			return false
		}
	}
	return true
}

// ExceededDeviceQuota preserves the scope of legacy DRM quotas across the
// introduction of a distinct resource for AMD compute render devices.
// Capacity and leases still use disjoint resource keys.
func (usage ResourceVector) ExceededDeviceQuota(limits map[string]int64) (name string, used int64, exceeded bool) {
	for resource, limit := range limits {
		if limit <= 0 {
			continue
		}
		count := usage.Devices[resource]
		if resource == "xirang.io/drm-render" {
			amd := usage.Devices[AMDResource]
			if amd > math.MaxInt64-count {
				return resource, math.MaxInt64, true
			}
			count += amd
		}
		if count > limit {
			return resource, count, true
		}
	}
	return "", 0, false
}

// WithinQuota checks nonzero limits; omitted resources are unlimited.
func (usage ResourceVector) WithinQuota(quota ResourceVector) bool {
	if quota.MilliCPU > 0 && usage.MilliCPU > quota.MilliCPU ||
		quota.MemoryBytes > 0 && usage.MemoryBytes > quota.MemoryBytes ||
		quota.EphemeralStorageBytes > 0 && usage.EphemeralStorageBytes > quota.EphemeralStorageBytes {
		return false
	}
	_, _, exceeded := usage.ExceededDeviceQuota(quota.Devices)
	return !exceeded
}

// Subtract returns remaining resources and refuses an underflow.
func (available ResourceVector) Subtract(requested ResourceVector) (ResourceVector, error) {
	if !available.Fits(requested) {
		return ResourceVector{}, errors.New("requested resources exceed available resources")
	}
	remaining := ResourceVector{
		MilliCPU:              available.MilliCPU - requested.MilliCPU,
		MemoryBytes:           available.MemoryBytes - requested.MemoryBytes,
		EphemeralStorageBytes: available.EphemeralStorageBytes - requested.EphemeralStorageBytes,
		Devices:               make(map[string]int64, len(available.Devices)),
	}
	for name, quantity := range available.Devices {
		remaining.Devices[name] = quantity - requested.Devices[name]
	}
	return remaining, nil
}

// Add combines reservations. Callers must validate inputs before persistence.
func (r ResourceVector) Add(other ResourceVector) ResourceVector {
	combined := ResourceVector{
		MilliCPU:              r.MilliCPU + other.MilliCPU,
		MemoryBytes:           r.MemoryBytes + other.MemoryBytes,
		EphemeralStorageBytes: r.EphemeralStorageBytes + other.EphemeralStorageBytes,
		Devices:               make(map[string]int64, len(r.Devices)+len(other.Devices)),
	}
	for name, quantity := range r.Devices {
		combined.Devices[name] = quantity
	}
	for name, quantity := range other.Devices {
		combined.Devices[name] += quantity
	}
	if len(combined.Devices) == 0 {
		combined.Devices = nil
	}
	return combined
}
