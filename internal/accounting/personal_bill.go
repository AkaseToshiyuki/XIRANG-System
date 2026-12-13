package accounting

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

type batchBillReader interface {
	BatchBillDay(context.Context, string, string) (domain.DailyUsage, map[string]domain.DailyUsage, error)
}

func (service *Service) PersonalBill(ctx context.Context, date, owner string) (domain.PersonalBill, error) {
	var bill domain.PersonalBill
	start, err := time.Parse(time.DateOnly, date)
	if err != nil || owner == "" {
		return bill, ErrInvalid
	}
	repo, ok := service.repository.(batchBillReader)
	if !ok {
		return bill, errors.New("hourly billing unavailable")
	}
	day, hours, err := repo.BatchBillDay(ctx, date, owner)
	if err != nil {
		return bill, err
	}
	rates, err := service.repository.ListBillingRates(ctx)
	if err != nil {
		return bill, err
	}
	bill, err = priceBatchDay(start, day, hours, rates)
	if err != nil {
		return bill, err
	}
	samples, err := service.billingIntervals(ctx, start, start.Add(24*time.Hour), owner, rates)
	if err != nil {
		return bill, err
	}
	var flags domain.UsageSummary
	prices := collectInteractivePrices(&flags, samples, rates, start, start.Add(24*time.Hour), time.Hour, "15:04")
	bill.AccountingGap, bill.TimeSplitEstimated = flags.AccountingGap, flags.TimeSplitEstimated
	running, charged := currencyPrices{}, domain.CurrencyCosts{}
	for i := range 24 {
		hour := start.Add(time.Duration(i) * time.Hour).Format("15:04")
		if day := prices[hour+"\x00"+owner]; day != nil {
			delta, err := running.accrue(day.prices, charged)
			if err != nil {
				return bill, err
			}
			if err := addHourCharges(&bill, hour, delta); err != nil {
				return bill, err
			}
		}
	}
	shared, err := service.storageCharges(ctx, start, start.Add(24*time.Hour), owner, rates)
	if err != nil {
		return bill, err
	}
	if err := shared[owner][date].applyBill(&bill); err != nil {
		return bill, err
	}
	sort.Slice(bill.Hours, func(i, j int) bool { return bill.Hours[i].Hour < bill.Hours[j].Hour })
	return bill, nil
}

func addHourCharges(b *domain.PersonalBill, hour string, charges domain.CurrencyCosts) error {
	var row *domain.HourlyCharge
	for i := range b.Hours {
		if b.Hours[i].Hour == hour {
			row = &b.Hours[i]
			break
		}
	}
	if row == nil {
		b.Hours = append(b.Hours, domain.HourlyCharge{Hour: hour})
		row = &b.Hours[len(b.Hours)-1]
	}
	for c, amount := range charges {
		if err := mergeCharge(&row.CostsByCurrency, c, amount); err != nil {
			return err
		}
		if err := mergeCharge(&b.CostsByCurrency, c, amount); err != nil {
			return err
		}
	}
	row.Currency, row.Cost = scalarCharge(row.CostsByCurrency, b.Currency)
	b.Currency, b.Total = scalarCharge(b.CostsByCurrency, b.Currency)
	return nil
}
