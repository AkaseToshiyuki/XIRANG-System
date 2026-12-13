// Package accounting turns cumulative Agent usage counters into reproducible
// daily usage and cost summaries.
package accounting

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

var ErrInvalid = errors.New("invalid accounting request")

type Repository interface {
	ListDailyUsage(context.Context, string, string, string) ([]domain.DailyUsage, error)
	PutBillingRate(context.Context, domain.BillingRate, domain.AuditEvent) error
	ListBillingRates(context.Context) ([]domain.BillingRate, error)
}

type Service struct {
	repository  Repository
	sharedUsage func() map[string]domain.PersonalSharedUsage
	now         func() time.Time
}

func New(repository Repository) *Service {
	return &Service{repository: repository, now: time.Now}
}

// WithPersonalSharedUsage adds current directory sizes to dashboard responses.
// Invoice consumers continue to use the period-only service.
func (service *Service) WithPersonalSharedUsage(read func() map[string]domain.PersonalSharedUsage) *Service {
	dashboard := *service
	dashboard.sharedUsage = read
	return &dashboard
}

func (service *Service) Summary(ctx context.Context, from, to, ownerID string) (domain.UsageSummary, error) {
	start, end, err := validateRange(from, to)
	if err != nil {
		return domain.UsageSummary{}, err
	}
	usage, err := service.repository.ListDailyUsage(ctx, from, to, strings.TrimSpace(ownerID))
	if err != nil {
		return domain.UsageSummary{}, err
	}
	rates, err := service.repository.ListBillingRates(ctx)
	if err != nil {
		return domain.UsageSummary{}, err
	}
	result, err := service.summarize(ctx, from, to, strings.TrimSpace(ownerID), usage, rates)
	if err != nil {
		return domain.UsageSummary{}, err
	}
	intervals, err := service.billingIntervals(ctx, start, end.Add(24*time.Hour), strings.TrimSpace(ownerID), rates)
	if err != nil {
		return domain.UsageSummary{}, err
	}
	if err := mergeInteractiveUsage(&result, intervals, rates, start, end.Add(24*time.Hour)); err != nil {
		return domain.UsageSummary{}, err
	}
	shared, err := service.storageCharges(ctx, start, end.Add(24*time.Hour), result.OwnerID, rates)
	if err != nil {
		return domain.UsageSummary{}, err
	}
	for owner, days := range shared {
		if err := days.apply(&result, owner); err != nil {
			return domain.UsageSummary{}, err
		}
	}
	if service.sharedUsage != nil {
		if sample, ok := service.sharedUsage()[result.OwnerID]; ok {
			result.PersonalSharedUsage = &sample
			if result.OwnerName == "" {
				result.OwnerName = sample.OwnerName
			}
		}
	}
	return result, nil
}

func (service *Service) UserSummaries(ctx context.Context, from, to string) ([]domain.UsageSummary, error) {
	start, end, err := validateRange(from, to)
	if err != nil {
		return nil, err
	}
	usage, err := service.repository.ListDailyUsage(ctx, from, to, "")
	if err != nil {
		return nil, err
	}
	rates, err := service.repository.ListBillingRates(ctx)
	if err != nil {
		return nil, err
	}
	grouped := map[string][]domain.DailyUsage{}
	for _, item := range usage {
		grouped[item.OwnerID] = append(grouped[item.OwnerID], item)
	}
	interactive := map[string][]domain.InteractiveUsageInterval{}
	intervals, err := service.billingIntervals(ctx, start, end.Add(24*time.Hour), "", rates)
	if err != nil {
		return nil, err
	}
	for _, interval := range intervals {
		interactive[interval.OwnerID] = append(interactive[interval.OwnerID], interval)
		if _, ok := grouped[interval.OwnerID]; !ok {
			grouped[interval.OwnerID] = nil
		}
	}
	shared, err := service.storageCharges(ctx, start, end.Add(24*time.Hour), "", rates)
	if err != nil {
		return nil, err
	}
	for id := range shared {
		if _, ok := grouped[id]; !ok {
			grouped[id] = nil
		}
	}
	var samples map[string]domain.PersonalSharedUsage
	if service.sharedUsage != nil {
		samples = service.sharedUsage()
		for id := range samples {
			if _, ok := grouped[id]; !ok {
				grouped[id] = nil
			}
		}
	}
	summaries := make([]domain.UsageSummary, 0, len(grouped))
	for ownerID, items := range grouped {
		summary, err := service.summarize(ctx, from, to, ownerID, items, rates)
		if err != nil {
			return nil, err
		}
		if err := mergeInteractiveUsage(&summary, interactive[ownerID], rates, start, end.Add(24*time.Hour)); err != nil {
			return nil, err
		}
		if err := shared[ownerID].apply(&summary, ownerID); err != nil {
			return nil, err
		}
		if sample, ok := samples[ownerID]; ok {
			summary.PersonalSharedUsage = &sample
			if summary.OwnerName == "" {
				summary.OwnerName = sample.OwnerName
			}
		}
		summaries = append(summaries, summary)
	}
	// Costs in different denominations have no common ordering.
	currency := ""
	comparable := true
	for _, s := range summaries {
		if s.Currency == "" || (currency != "" && currency != s.Currency) {
			comparable = false
			break
		}
		currency = s.Currency
	}
	sort.Slice(summaries, func(i, j int) bool {
		if comparable && summaries[i].Cost.TotalCostMicros != summaries[j].Cost.TotalCostMicros {
			return summaries[i].Cost.TotalCostMicros > summaries[j].Cost.TotalCostMicros
		}
		return summaries[i].OwnerID < summaries[j].OwnerID
	})
	return summaries, nil
}

func (service *Service) Rates(ctx context.Context) ([]domain.BillingRate, error) {
	return service.repository.ListBillingRates(ctx)
}

func (service *Service) CreateRate(ctx context.Context, rate domain.BillingRate, actor domain.Principal) (domain.BillingRate, error) {
	rate.Currency = strings.ToUpper(strings.TrimSpace(rate.Currency))
	if len(rate.Currency) != 3 || rate.CPUCoreHourMicros < 0 || rate.MemoryGiBHourMicros < 0 ||
		rate.GPUDeviceHourMicros < 0 || rate.StorageGiBDayMicros < 0 {
		return domain.BillingRate{}, ErrInvalid
	}
	now := service.now().UTC()
	if rate.EffectiveAt.IsZero() {
		rate.EffectiveAt = now
	} else {
		rate.EffectiveAt = rate.EffectiveAt.UTC()
	}
	// Backdating a new tariff would silently rewrite already presented costs.
	if rate.EffectiveAt.Before(now.Add(-time.Minute)) || rate.EffectiveAt.After(now.Add(366*24*time.Hour)) {
		return domain.BillingRate{}, ErrInvalid
	}
	rates, err := service.repository.ListBillingRates(ctx)
	if err != nil {
		return domain.BillingRate{}, err
	}
	if len(rates) > 0 && rate.EffectiveAt.Before(rates[len(rates)-1].EffectiveAt) {
		return domain.BillingRate{}, ErrInvalid
	}
	rate.ID = "rate_" + randomID()
	rate.CreatedAt, rate.CreatedBy = now, actor.Subject
	audit := domain.AuditEvent{
		ID: "billing_rate_created_" + rate.ID, ActorType: actor.AuthMethod, ActorID: actor.Subject,
		Action: "billing_rate.created", TargetKind: "billing_rate", TargetID: rate.ID,
		Outcome: "succeeded", OccurredAt: now,
	}
	if err := service.repository.PutBillingRate(ctx, rate, audit); err != nil {
		return domain.BillingRate{}, err
	}
	return rate, nil
}

func (service *Service) summarize(ctx context.Context, from, to, ownerID string, usage []domain.DailyUsage, rates []domain.BillingRate) (domain.UsageSummary, error) {
	result := domain.UsageSummary{OwnerID: ownerID, From: from, To: to, Currency: "CNY", Daily: []domain.DailyUsageCost{}}
	reader, hasHours := service.repository.(batchBillReader)
	for _, day := range usage {
		start, err := time.Parse(time.DateOnly, day.Date)
		if err != nil {
			return result, err
		}
		var hours map[string]domain.DailyUsage
		i := sort.Search(len(rates), func(i int) bool { return rates[i].EffectiveAt.After(start) })
		if hasHours && i < len(rates) && rates[i].EffectiveAt.Before(start.Add(24*time.Hour)) {
			// Fetch both levels atomically when intra-day prices require detail.
			day, hours, err = reader.BatchBillDay(ctx, day.Date, day.OwnerID)
			if err != nil {
				return result, err
			}
		}
		if result.OwnerName == "" {
			result.OwnerName = day.OwnerName
		}
		priced, err := priceBatchDay(start, day, hours, rates)
		if err != nil {
			return result, err
		}
		row := domain.DailyUsageCost{DailyUsage: day}
		for currency, cost := range priced.CostsByCurrency {
			if err := addDailyCharge(&result, &row, currency, cost); err != nil {
				return result, err
			}
		}
		result.Daily = append(result.Daily, row)
		for _, counter := range []struct {
			name   string
			target *uint64
			amount uint64
		}{
			{"cpuUsageMicros", &result.CPUUsageMicros, day.CPUUsageMicros}, {"memoryByteSeconds", &result.MemoryByteSeconds, day.MemoryByteSeconds},
			{"gpuDeviceSeconds", &result.GPUDeviceSeconds, day.GPUDeviceSeconds}, {"wallTimeMillis", &result.WallTimeMillis, day.WallTimeMillis},
			{"workspaceByteSeconds", &result.WorkspaceByteSeconds, day.WorkspaceByteSeconds},
		} {
			if err := addCounterChecked(counter.target, counter.amount); err != nil {
				return result, fmt.Errorf("%w: %s", err, counter.name)
			}
		}
		result.PeakWorkspaceBytes = max(result.PeakWorkspaceBytes, day.PeakWorkspaceBytes)
	}
	return result, nil
}

func rateAt(at time.Time, rates []domain.BillingRate) domain.BillingRate {
	i := sort.Search(len(rates), func(i int) bool { return rates[i].EffectiveAt.After(at) })
	if i == 0 {
		return domain.BillingRate{}
	}
	return rates[i-1]
}

func validateRange(from, to string) (time.Time, time.Time, error) {
	start, startErr := time.Parse("2006-01-02", from)
	end, endErr := time.Parse("2006-01-02", to)
	if startErr != nil || endErr != nil || end.Before(start) || end.Sub(start) > 366*24*time.Hour {
		return time.Time{}, time.Time{}, ErrInvalid
	}
	return start, end, nil
}

func randomID() string {
	value := make([]byte, 12)
	if _, err := rand.Read(value); err != nil {
		return time.Now().UTC().Format("20060102150405.000000000")
	}
	return hex.EncodeToString(value)
}
