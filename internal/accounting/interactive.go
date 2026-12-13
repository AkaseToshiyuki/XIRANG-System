package accounting

import (
	"context"
	"errors"
	"math"
	"math/big"
	"sort"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

type interactiveUsageReader interface {
	ListInteractiveUsage(context.Context, time.Time, time.Time, string) ([]domain.InteractiveUsageInterval, error)
}

// Read the compact billing projection when the repository supplies it.
func (service *Service) billingIntervals(ctx context.Context, from, to time.Time, owner string, rates []domain.BillingRate) ([]domain.InteractiveUsageInterval, error) {
	if r, ok := service.repository.(interface {
		BillingIntervals(context.Context, time.Time, time.Time, string, []domain.BillingRate) ([]domain.InteractiveUsageInterval, error)
	}); ok {
		return r.BillingIntervals(ctx, from, to, owner, rates)
	}
	if r, ok := service.repository.(interactiveUsageReader); ok {
		return r.ListInteractiveUsage(ctx, from, to, owner)
	}
	return nil, nil
}

type interactiveDay struct {
	ownerID, ownerName, date                        string
	cpu, memoryNano, gpuNano, storageNano, wallNano *big.Int
	peakWorkspace                                   uint64
	prices                                          currencyPrices
}

func newInteractiveDay(date, ownerID, ownerName string) *interactiveDay {
	return &interactiveDay{ownerID: ownerID, ownerName: ownerName, date: date,
		cpu: new(big.Int), memoryNano: new(big.Int), gpuNano: new(big.Int), storageNano: new(big.Int), wallNano: new(big.Int),
		prices: currencyPrices{}}
}

func fractionalNanos(counter domain.FractionalCounter) *big.Int {
	result := new(big.Int).Mul(new(big.Int).SetUint64(counter.Whole), big.NewInt(1_000_000_000))
	return result.Add(result, new(big.Int).SetUint64(uint64(counter.Nanofraction)))
}

func fractionFromNanos(value *big.Int) (domain.FractionalCounter, error) {
	whole, remainder := new(big.Int), new(big.Int)
	whole.QuoRem(value, big.NewInt(1_000_000_000), remainder)
	if !whole.IsUint64() {
		return domain.FractionalCounter{}, errors.New("interactive usage total overflow")
	}
	return domain.FractionalCounter{Whole: whole.Uint64(), Nanofraction: uint32(remainder.Uint64())}, nil
}

// intervalPart is a proportional split of a measured sample, with conserved
// integer remainders. Splitting CPU/memory samples at a time or tariff boundary
// assumes uniform use inside that sample; callers expose TimeSplitEstimated.
func intervalPart(value *big.Int, left, right, duration time.Duration) *big.Int {
	a := new(big.Int).Quo(new(big.Int).Mul(value, big.NewInt(int64(left))), big.NewInt(int64(duration)))
	b := new(big.Int).Quo(new(big.Int).Mul(value, big.NewInt(int64(right))), big.NewInt(int64(duration)))
	return b.Sub(b, a)
}

func addRationalCost(total *big.Rat, quantity *big.Int, price int64, denominator *big.Int) {
	if price <= 0 {
		return
	}
	numerator := new(big.Int).Mul(quantity, big.NewInt(price))
	total.Add(total, new(big.Rat).SetFrac(numerator, denominator))
}

func roundedCost(value *big.Rat) (int64, error) {
	// Costs are nonnegative. Round once per owner/day, after all WAL samples.
	numerator := new(big.Int).Add(value.Num(), new(big.Int).Quo(value.Denom(), big.NewInt(2)))
	numerator.Quo(numerator, value.Denom())
	if !numerator.IsInt64() {
		return 0, ErrOverflow
	}
	return numerator.Int64(), nil
}

var ErrOverflow = errors.New("accounting aggregate overflow")

func addCounterChecked(target *uint64, delta uint64) error {
	if math.MaxUint64-*target < delta {
		return ErrOverflow
	}
	*target += delta
	return nil
}

func addCostChecked(target *int64, delta int64) error {
	if delta < 0 || *target < 0 || math.MaxInt64-*target < delta {
		return ErrOverflow
	}
	*target += delta
	return nil
}

// collectInteractivePrices splits measured deltas at reporting and tariff boundaries.
func collectInteractivePrices(result *domain.UsageSummary, intervals []domain.InteractiveUsageInterval, rates []domain.BillingRate, from, to time.Time, step time.Duration, layout string) map[string]*interactiveDay {
	days := map[string]*interactiveDay{}
	orderedRates := append([]domain.BillingRate(nil), rates...)
	sort.Slice(orderedRates, func(i, j int) bool { return orderedRates[i].EffectiveAt.Before(orderedRates[j].EffectiveAt) })
	for _, interval := range intervals {
		if interval.Phase == "storage" && !interval.Gap {
			result.StorageMeasured = true
		}
		if interval.Gap && (interval.GapStart == nil || interval.GapStart.Before(to)) && interval.IntervalEnd.After(from) {
			result.AccountingGap = true
		}
		start, end := interval.IntervalStart.UTC(), interval.IntervalEnd.UTC()
		if !end.After(start) {
			continue
		}
		if start.Before(from) {
			start = from
		}
		if end.After(to) {
			end = to
		}
		if !end.After(start) {
			continue
		}
		cpu := new(big.Int).SetUint64(interval.Delta.CPUUsageMicros)
		memory, gpu := fractionalNanos(interval.Delta.MemoryByteSeconds), fractionalNanos(interval.Delta.GPUDeviceSeconds)
		storage := fractionalNanos(interval.Delta.WorkspaceByteSeconds)
		wall := new(big.Int).SetUint64(interval.Delta.WallTimeNanos)
		for at := start; at.Before(end); {
			next := at.Truncate(step).Add(step)
			if next.After(end) {
				next = end
			}
			var rate domain.BillingRate
			for _, candidate := range orderedRates {
				if !candidate.EffectiveAt.After(at) {
					rate = candidate
					continue
				}
				if candidate.EffectiveAt.Before(next) {
					next = candidate.EffectiveAt
				}
				break
			}
			if !at.Equal(interval.IntervalStart) || !next.Equal(interval.IntervalEnd) {
				result.TimeSplitEstimated = true
			}
			period := at.Truncate(step).Format(layout)
			key := period + "\x00" + interval.OwnerID
			day := days[key]
			if day == nil {
				day = newInteractiveDay(period, interval.OwnerID, interval.OwnerName)
				days[key] = day
			}
			left, right, total := at.Sub(interval.IntervalStart), next.Sub(interval.IntervalStart), interval.IntervalEnd.Sub(interval.IntervalStart)
			partCPU, partMemory, partGPU, partWall := intervalPart(cpu, left, right, total), intervalPart(memory, left, right, total), intervalPart(gpu, left, right, total), intervalPart(wall, left, right, total)
			partStorage := intervalPart(storage, left, right, total)
			day.storageNano.Add(day.storageNano, partStorage)
			day.peakWorkspace = max(day.peakWorkspace, interval.WorkspaceBytes)
			price := day.prices.forCurrency(rate.Currency)
			addRationalCost(&price[3], partStorage, rate.StorageGiBDayMicros, new(big.Int).Mul(big.NewInt((1<<30)*86400), big.NewInt(1_000_000_000)))
			day.cpu.Add(day.cpu, partCPU)
			day.memoryNano.Add(day.memoryNano, partMemory)
			day.gpuNano.Add(day.gpuNano, partGPU)
			day.wallNano.Add(day.wallNano, partWall)
			addRationalCost(&price[0], partCPU, rate.CPUCoreHourMicros, big.NewInt(1_000_000*3600))
			addRationalCost(&price[1], partMemory, rate.MemoryGiBHourMicros, new(big.Int).Mul(big.NewInt((1<<30)*3600), big.NewInt(1_000_000_000)))
			addRationalCost(&price[2], partGPU, rate.GPUDeviceHourMicros, big.NewInt(3600*1_000_000_000))
			at = next
		}
	}
	return days
}

func mergeInteractiveUsage(result *domain.UsageSummary, intervals []domain.InteractiveUsageInterval, rates []domain.BillingRate, from, to time.Time) error {
	if len(intervals) == 0 {
		return nil
	}
	days := collectInteractivePrices(result, intervals, rates, from, to, 24*time.Hour, time.DateOnly)
	var total domain.InteractiveCounters
	for _, day := range days {
		memory, err := fractionFromNanos(day.memoryNano)
		if err != nil {
			return err
		}
		gpu, err := fractionFromNanos(day.gpuNano)
		if err != nil {
			return err
		}
		storage, err := fractionFromNanos(day.storageNano)
		if err != nil {
			return err
		}
		total.WorkspaceByteSeconds, err = total.WorkspaceByteSeconds.Add(storage)
		if err != nil {
			return err
		}
		if !day.cpu.IsUint64() || !day.wallNano.IsUint64() {
			return errors.New("interactive daily counter overflow")
		}
		if err := addCounterChecked(&total.CPUUsageMicros, day.cpu.Uint64()); err != nil {
			return err
		}
		if err := addCounterChecked(&total.WallTimeNanos, day.wallNano.Uint64()); err != nil {
			return err
		}
		total.MemoryByteSeconds, err = total.MemoryByteSeconds.Add(memory)
		if err != nil {
			return err
		}
		total.GPUDeviceSeconds, err = total.GPUDeviceSeconds.Add(gpu)
		if err != nil {
			return err
		}
		var item *domain.DailyUsageCost
		for i := range result.Daily {
			if result.Daily[i].Date == day.date && result.Daily[i].OwnerID == day.ownerID {
				item = &result.Daily[i]
				break
			}
		}
		if item == nil {
			result.Daily = append(result.Daily, domain.DailyUsageCost{DailyUsage: domain.DailyUsage{Date: day.date, OwnerID: day.ownerID, OwnerName: day.ownerName}})
			item = &result.Daily[len(result.Daily)-1]
		}
		item.PeakWorkspaceBytes = max(item.PeakWorkspaceBytes, day.peakWorkspace)
		result.PeakWorkspaceBytes = max(result.PeakWorkspaceBytes, day.peakWorkspace)
		item.InteractiveUsage = &domain.InteractiveCounters{WorkspaceByteSeconds: storage, CPUUsageMicros: day.cpu.Uint64(), MemoryByteSeconds: memory, GPUDeviceSeconds: gpu, WallTimeNanos: day.wallNano.Uint64()}
		for _, pair := range []struct {
			target *uint64
			delta  uint64
		}{
			{&item.WorkspaceByteSeconds, storage.Whole}, {&item.CPUUsageMicros, day.cpu.Uint64()}, {&item.MemoryByteSeconds, memory.Whole}, {&item.GPUDeviceSeconds, gpu.Whole}, {&item.WallTimeMillis, day.wallNano.Uint64() / uint64(time.Millisecond)},
		} {
			if err := addCounterChecked(pair.target, pair.delta); err != nil {
				return err
			}
		}
		costs, err := currencyPrices{}.accrue(day.prices, domain.CurrencyCosts{})
		if err != nil {
			return err
		}
		for currency, amount := range costs {
			if err := addDailyCharge(result, item, currency, amount); err != nil {
				return err
			}
		}
		if result.OwnerID != "" && result.OwnerName == "" {
			result.OwnerName = day.ownerName
		}
	}
	result.InteractiveUsage = &total
	for _, pair := range []struct {
		target *uint64
		delta  uint64
	}{
		{&result.WorkspaceByteSeconds, total.WorkspaceByteSeconds.Whole}, {&result.CPUUsageMicros, total.CPUUsageMicros}, {&result.MemoryByteSeconds, total.MemoryByteSeconds.Whole}, {&result.GPUDeviceSeconds, total.GPUDeviceSeconds.Whole}, {&result.WallTimeMillis, total.WallTimeNanos / uint64(time.Millisecond)},
	} {
		if err := addCounterChecked(pair.target, pair.delta); err != nil {
			return err
		}
	}
	sort.Slice(result.Daily, func(i, j int) bool {
		if result.Daily[i].Date != result.Daily[j].Date {
			return result.Daily[i].Date < result.Daily[j].Date
		}
		return result.Daily[i].OwnerID < result.Daily[j].OwnerID
	})
	return nil
}
