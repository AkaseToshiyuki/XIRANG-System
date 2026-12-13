package accounting

import (
	"context"
	"math/big"
	"sort"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

type sharedStorageHour struct {
	byteNanos big.Int
	prices    currencyPrices
	duration  time.Duration
}
type sharedStorageDay struct {
	hours     [24]sharedStorageHour
	ownerName string
}
type sharedStorageDays map[string]*sharedStorageDay

// 1 GiB-day in byte-nanoseconds. Accumulate exactly and round once per user/day.
var storageDenominator = new(big.Int).Mul(big.NewInt((1<<30)*86400), big.NewInt(1e9))

func (service *Service) storageCharges(ctx context.Context, from, to time.Time, owner string, rates []domain.BillingRate) (map[string]sharedStorageDays, error) {
	repo, ok := service.repository.(interface {
		ListSharedStorageIntervals(context.Context, time.Time, time.Time, string) ([]domain.SharedStorageInterval, error)
	})
	if !ok {
		return nil, nil
	}
	intervals, err := repo.ListSharedStorageIntervals(ctx, from, to, owner)
	if err != nil {
		return nil, err
	}
	result := make(map[string]sharedStorageDays)
	for _, interval := range intervals {
		days := result[interval.OwnerID]
		if days == nil {
			days = sharedStorageDays{}
			result[interval.OwnerID] = days
		}
		at, end := interval.Start.UTC(), interval.End.UTC()
		if at.Before(from) {
			at = from
		}
		if end.After(to) {
			end = to
		}
		for at.Before(end) {
			next := at.Truncate(time.Hour).Add(time.Hour)
			if next.After(end) {
				next = end
			}
			i := sort.Search(len(rates), func(i int) bool { return rates[i].EffectiveAt.After(at) })
			if i < len(rates) && rates[i].EffectiveAt.Before(next) {
				next = rates[i].EffectiveAt
			}
			date := at.Format(time.DateOnly)
			day := days[date]
			if day == nil {
				day = &sharedStorageDay{ownerName: interval.OwnerName}
				days[date] = day
			}
			hour := &day.hours[at.Hour()]
			duration := next.Sub(at)
			hour.duration += duration
			amount := new(big.Int).Mul(new(big.Int).SetUint64(interval.Bytes), big.NewInt(int64(duration)))
			hour.byteNanos.Add(&hour.byteNanos, amount)
			var rate domain.BillingRate
			if i > 0 {
				rate = rates[i-1]
			}
			if hour.prices == nil {
				hour.prices = currencyPrices{}
			}
			prices := hour.prices.forCurrency(rate.Currency)
			addRationalCost(&prices[3], amount, rate.StorageGiBDayMicros, storageDenominator)
			at = next
		}
	}
	return result, nil
}

func (d *sharedStorageDay) charges() (domain.SharedStorageMeter, [24]domain.CurrencyCosts, domain.CurrencyCosts, error) {
	var meter domain.SharedStorageMeter
	var hours [24]domain.CurrencyCosts
	var totalBytes big.Int
	running, charged := currencyPrices{}, domain.CurrencyCosts{}
	for i, h := range d.hours {
		if h.duration == 0 {
			continue
		}
		totalBytes.Add(&totalBytes, &h.byteNanos)
		meter.SharedStorageMeteredSeconds += h.duration.Seconds()
		delta, err := running.accrue(h.prices, charged)
		if err != nil {
			return meter, hours, nil, err
		}
		for currency, amount := range delta {
			amount.SharedStorageCostMicros = amount.StorageCostMicros
			delta[currency] = amount
		}
		hours[i] = delta
	}
	for currency, amount := range charged {
		amount.SharedStorageCostMicros = amount.StorageCostMicros
		charged[currency] = amount
	}
	meter.SharedStorageGiBDays, _ = new(big.Rat).SetFrac(&totalBytes, storageDenominator).Float64()
	return meter, hours, charged, nil
}

func (days sharedStorageDays) apply(summary *domain.UsageSummary, owner string) error {
	if len(days) == 0 {
		return nil
	}
	indices := make(map[string]int, len(summary.Daily))
	for i, d := range summary.Daily {
		if d.OwnerID == owner {
			indices[d.Date] = i
		}
	}
	for date, day := range days {
		m, _, price, err := day.charges()
		if err != nil {
			return err
		}
		i, ok := indices[date]
		if !ok {
			i = len(summary.Daily)
			summary.Daily = append(summary.Daily, domain.DailyUsageCost{DailyUsage: domain.DailyUsage{Date: date, OwnerID: owner, OwnerName: day.ownerName}})
		}
		row := &summary.Daily[i]
		row.SharedStorageMeter = m
		if summary.OwnerID == owner && summary.OwnerName == "" {
			summary.OwnerName = day.ownerName
		}
		for currency, amount := range price {
			if err := addDailyCharge(summary, row, currency, amount); err != nil {
				return err
			}
		}
		summary.SharedStorageGiBDays += m.SharedStorageGiBDays
		summary.SharedStorageMeteredSeconds += m.SharedStorageMeteredSeconds
	}
	sort.SliceStable(summary.Daily, func(i, j int) bool {
		if summary.Daily[i].Date == summary.Daily[j].Date {
			return summary.Daily[i].OwnerID < summary.Daily[j].OwnerID
		}
		return summary.Daily[i].Date < summary.Daily[j].Date
	})
	return nil
}

func (day *sharedStorageDay) applyBill(bill *domain.PersonalBill) error {
	if day == nil {
		return nil
	}
	_, charges, _, err := day.charges()
	if err != nil {
		return err
	}
	for i, values := range charges {
		if len(values) == 0 {
			continue
		}
		hour := time.Date(2000, 1, 1, i, 0, 0, 0, time.UTC).Format("15:04")
		if err := addHourCharges(bill, hour, values); err != nil {
			return err
		}
	}
	return nil
}
