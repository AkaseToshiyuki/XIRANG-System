package accounting

import (
	"math/big"

	"github.com/xirang-grid/xirang/internal/domain"
)

func denomination(currency string) string {
	if currency == "" {
		return "CNY"
	}
	return currency
}

func mergeCharge(costs *domain.CurrencyCosts, currency string, delta domain.UsageCost) error {
	if *costs == nil {
		*costs = make(domain.CurrencyCosts)
	}
	currency = denomination(currency)
	c := (*costs)[currency]
	for _, p := range []struct {
		target *int64
		delta  int64
	}{
		{&c.CPUCostMicros, delta.CPUCostMicros}, {&c.MemoryCostMicros, delta.MemoryCostMicros},
		{&c.GPUCostMicros, delta.GPUCostMicros}, {&c.StorageCostMicros, delta.StorageCostMicros},
		{&c.SharedStorageCostMicros, delta.SharedStorageCostMicros}, {&c.TotalCostMicros, delta.TotalCostMicros},
	} {
		if err := addCostChecked(p.target, p.delta); err != nil {
			return err
		}
	}
	(*costs)[currency] = c
	return nil
}

func scalarCharge(costs domain.CurrencyCosts, fallback string) (string, domain.UsageCost) {
	if len(costs) == 1 {
		for currency, amount := range costs {
			return currency, amount
		}
	}
	if len(costs) == 0 {
		return denomination(fallback), domain.UsageCost{}
	}
	return "", domain.UsageCost{}
}

func addDailyCharge(summary *domain.UsageSummary, day *domain.DailyUsageCost, currency string, delta domain.UsageCost) error {
	if err := mergeCharge(&day.CostsByCurrency, currency, delta); err != nil {
		return err
	}
	if err := mergeCharge(&summary.CostsByCurrency, currency, delta); err != nil {
		return err
	}
	day.Currency, day.Cost = scalarCharge(day.CostsByCurrency, "")
	summary.Currency, summary.Cost = scalarCharge(summary.CostsByCurrency, "")
	return nil
}

// Exact resource prices are rounded cumulatively per source, UTC day and currency.
// Differences between successive rounded prefixes reconcile hourly and daily bills.
type resourcePrices [4]big.Rat
type currencyPrices map[string]*resourcePrices

func (p currencyPrices) forCurrency(currency string) *resourcePrices {
	c := denomination(currency)
	if p[c] == nil {
		p[c] = new(resourcePrices)
	}
	return p[c]
}

func (p currencyPrices) accrue(add currencyPrices, charged domain.CurrencyCosts) (domain.CurrencyCosts, error) {
	var deltas domain.CurrencyCosts
	for currency, values := range add {
		sums := p.forCurrency(currency)
		var cost domain.UsageCost
		before := charged[currency]
		for i, c := range []*int64{&cost.CPUCostMicros, &cost.MemoryCostMicros, &cost.GPUCostMicros, &cost.StorageCostMicros} {
			sums[i].Add(&sums[i], &values[i])
			rounded, err := roundedCost(&sums[i])
			if err != nil {
				return nil, err
			}
			*c = rounded - [4]int64{before.CPUCostMicros, before.MemoryCostMicros, before.GPUCostMicros, before.StorageCostMicros}[i]
			if err := addCostChecked(&cost.TotalCostMicros, *c); err != nil {
				return nil, err
			}
		}
		if err := mergeCharge(&charged, currency, cost); err != nil {
			return nil, err
		}
		if err := mergeCharge(&deltas, currency, cost); err != nil {
			return nil, err
		}
	}
	return deltas, nil
}
