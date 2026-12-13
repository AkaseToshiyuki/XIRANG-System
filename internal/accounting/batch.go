package accounting

import (
	"errors"
	"math/big"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

func addBatchPrice(prices currencyPrices, usage domain.DailyUsage, rate domain.BillingRate) {
	c := prices.forCurrency(rate.Currency)
	for i, v := range []struct {
		q           uint64
		price, unit int64
	}{
		{usage.CPUUsageMicros, rate.CPUCoreHourMicros, 3_600_000_000}, {usage.MemoryByteSeconds, rate.MemoryGiBHourMicros, (1 << 30) * 3600},
		{usage.GPUDeviceSeconds, rate.GPUDeviceHourMicros, 3600}, {usage.WorkspaceByteSeconds, rate.StorageGiBDayMicros, (1 << 30) * 86400},
	} {
		addRationalCost(&c[i], new(big.Int).SetUint64(v.q), v.price, big.NewInt(v.unit))
	}
}

func subtractUsage(total *domain.DailyUsage, used domain.DailyUsage) error {
	for _, v := range []struct {
		total *uint64
		used  uint64
	}{
		{&total.CPUUsageMicros, used.CPUUsageMicros}, {&total.MemoryByteSeconds, used.MemoryByteSeconds},
		{&total.GPUDeviceSeconds, used.GPUDeviceSeconds}, {&total.WorkspaceByteSeconds, used.WorkspaceByteSeconds}, {&total.WallTimeMillis, used.WallTimeMillis},
	} {
		if *v.total < v.used {
			return errors.New("batch billing detail exceeds its enclosing counter")
		}
		*v.total -= v.used
	}
	return nil
}

func hasCounters(d domain.DailyUsage) bool {
	return d.CPUUsageMicros|d.MemoryByteSeconds|d.GPUDeviceSeconds|d.WorkspaceByteSeconds|d.WallTimeMillis != 0
}

// Hourly receipts use the hour's opening rate. When a tariff takes effect inside
// the hour, newer ledgers retain the counters after that exact boundary separately.
// Older unlocated daily counters keep the historical UTC closing tariff.
func priceBatchDay(start time.Time, day domain.DailyUsage, hours map[string]domain.DailyUsage, rates []domain.BillingRate) (domain.PersonalBill, error) {
	b := domain.PersonalBill{Date: start.Format(time.DateOnly), Hours: []domain.HourlyCharge{}, CostsByCurrency: domain.CurrencyCosts{}}
	closing := rateAt(start.Add(24*time.Hour-time.Nanosecond), rates)
	remainder := day
	running := currencyPrices{}
	parts := [24]currencyPrices{}
	residual := [24]domain.DailyUsage{}
	if len(hours) > 0 {
		for i := range 24 {
			residual[i] = hours[start.Add(time.Duration(i)*time.Hour).Format("15:04")]
		}
		for key, usage := range hours {
			if len(key) == 5 {
				continue
			}
			at, err := time.Parse(time.DateOnly+"T15:04:05.999999999", b.Date+"T"+key)
			if err != nil {
				return b, err
			}
			i := at.Hour()
			if err := subtractUsage(&residual[i], usage); err != nil {
				return b, err
			}
			if parts[i] == nil {
				parts[i] = currencyPrices{}
			}
			addBatchPrice(parts[i], usage, rateAt(at, rates))
		}
		for i := range 24 {
			at := start.Add(time.Duration(i) * time.Hour)
			key := at.Format("15:04")
			total, ok := hours[key]
			if !ok {
				continue
			}
			if err := subtractUsage(&remainder, total); err != nil {
				return b, err
			}
			if parts[i] == nil {
				parts[i] = currencyPrices{}
			}
			if hasCounters(residual[i]) || len(parts[i]) == 0 {
				addBatchPrice(parts[i], residual[i], rateAt(at, rates))
			}
			delta, err := running.accrue(parts[i], b.CostsByCurrency)
			if err != nil {
				return b, err
			}
			currency, cost := scalarCharge(delta, closing.Currency)
			b.Hours = append(b.Hours, domain.HourlyCharge{Hour: key, Currency: currency, Cost: cost, CostsByCurrency: delta})
		}
	}
	if hasCounters(remainder) || (len(hours) == 0 && day.Date != "") {
		legacy := currencyPrices{}
		addBatchPrice(legacy, remainder, closing)
		delta, err := running.accrue(legacy, b.CostsByCurrency)
		if err != nil {
			return b, err
		}
		currency, cost := scalarCharge(delta, closing.Currency)
		b.DailyOnlyCurrency, b.DailyOnly = currency, &cost
	}
	b.Currency, b.Total = scalarCharge(b.CostsByCurrency, closing.Currency)
	return b, nil
}
