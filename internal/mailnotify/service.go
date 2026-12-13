// Package mailnotify delivers controller mail using the protected, durable outbox.
package mailnotify

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
)

type Repository interface {
	QueueOfflineMail(context.Context, string, time.Time, uint64) (bool, error)
	EvaluateMailTemperatures(context.Context, domain.Node, []domain.NodeResourceObservation, time.Time, time.Duration, uint64) (bool, error)
	MailStatus(context.Context) (domain.MailStatus, error)
	MailSettings(context.Context) (domain.MailSettings, error)
	SaveMailSettings(context.Context, domain.MailSettings, *string, domain.Principal) error
	Announce(context.Context, string, string, string, domain.Principal) error
	QueueMail(context.Context, string, string, domain.User, string, string, time.Time, ...domain.MailEventData) (bool, error)
	DueMail(context.Context, time.Time, int) ([]string, error)
	PrepareMail(context.Context, string, time.Time) (domain.MailDelivery, domain.MailSettings, string, error)
	CompleteMail(context.Context, string, int, time.Time, *domain.MailFailure) error
	PruneMail(context.Context, time.Time) error
	ListNodes(context.Context) ([]domain.Node, error)
	ListSharedSpaces(context.Context) ([]domain.SharedSpace, error)
	ListUsers(context.Context) ([]domain.User, error)
}
type Alerts interface {
	List(context.Context, bool) ([]domain.Alert, error)
}
type Billing interface {
	UserSummaries(context.Context, string, string) ([]domain.UsageSummary, error)
}
type Service struct {
	store                 Repository
	alerts                Alerts
	billing               Billing
	send                  func(context.Context, domain.MailSettings, string, domain.MailDelivery) error
	lastDigest, lastMonth string
	lastRevision          uint64
	observations          Observations
	cadence               func() time.Duration
}

func New(store Repository, alerts Alerts, billing Billing) *Service {
	return &Service{store: store, alerts: alerts, billing: billing, send: sendSMTP}
}
func (s *Service) Status(ctx context.Context) (domain.MailStatus, error) {
	return s.store.MailStatus(ctx)
}
func (s *Service) Settings(ctx context.Context) (domain.MailSettings, error) {
	return s.store.MailSettings(ctx)
}
func (s *Service) Configure(ctx context.Context, c domain.MailSettings, password *string, actor domain.Principal) error {
	if actor.Role != "admin" {
		return identity.ErrForbidden
	}
	if c.TLSMode != "starttls" && c.TLSMode != "tls" || c.Port < 1 || c.Port > 65535 || c.StorageFreePercent < 1 || c.StorageFreePercent > 99 || len(c.Host) > 253 || len(c.Username) > 256 || (password != nil && len(*password) > 1024) {
		return identity.ErrInvalid
	}
	for _, r := range c.Host {
		if r > 127 || unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune("/@?#[]", r) {
			return identity.ErrInvalid
		}
	}
	if strings.Contains(c.Host, ":") && net.ParseIP(c.Host) == nil {
		return identity.ErrInvalid
	}
	for _, p := range []*string{&c.From, &c.AdminEmail} {
		v, err := domain.Mailbox(*p)
		if err != nil {
			return identity.ErrInvalid
		}
		*p = v
	}
	if c.Enabled && (c.From == "" || c.Host == "") {
		return identity.ErrInvalid
	}
	if err := validateRules(c); err != nil {
		return err
	}
	return s.store.SaveMailSettings(ctx, c, password, actor)
}
func (s *Service) Announce(ctx context.Context, id, title, body string, actor domain.Principal) error {
	if actor.Role != "admin" {
		return identity.ErrForbidden
	}
	if len(id) < 12 || len(id) > 100 || strings.TrimSpace(title) == "" || utf8.RuneCountInString(title) > 200 || strings.ContainsAny(title, "\r\n") || strings.TrimSpace(body) == "" || utf8.RuneCountInString(body) > 8000 {
		return identity.ErrInvalid
	}
	return s.store.Announce(ctx, id, title, body, actor)
}
func (s *Service) collect(ctx context.Context, c domain.MailSettings, now time.Time) error {
	if s.lastRevision != c.Revision {
		s.lastDigest = ""
		s.lastMonth = ""
		s.lastRevision = c.Revision
	}
	if err := s.collectNodes(ctx, c, now); err != nil {
		return err
	}
	date := now.Format("2006-01-02")
	if c.EnabledFor(domain.MailDigest) && s.lastDigest != date {
		nodes, err := s.store.ListNodes(ctx)
		if err != nil {
			return err
		}
		ready, total := 0, 0
		for _, n := range nodes {
			if n.RemovedAt != nil {
				continue
			}
			total++
			if n.Status == domain.NodeStatusReady {
				ready++
			}
		}
		title := "集群状态简报 / Cluster status"
		message := fmt.Sprintf("%s UTC\n就绪节点 / Ready nodes: %d/%d", now.Format(time.DateTime), ready, total)
		if _, err = s.store.QueueMail(ctx, domain.MailDigest, date, domain.User{}, title, message, now, domain.MailEventData{Fields: map[string]string{"date": date, "nodes": fmt.Sprint(total), "ready": fmt.Sprint(ready)}}); err != nil {
			return err
		}
		s.lastDigest = date
	}
	if c.EnabledFor(domain.MailStorage) {
		spaces, err := s.store.ListSharedSpaces(ctx)
		if err != nil {
			return err
		}
		for _, v := range spaces {
			if v.CapacityObservedAt == nil || now.Sub(*v.CapacityObservedAt) > 15*time.Minute || v.CapacityObservedAt.After(now.Add(time.Minute)) || v.CapacityError != "" || v.TotalBytes == 0 {
				continue
			}
			fraction := float64(v.AvailableBytes) / float64(v.TotalBytes) * 100
			for id, r := range c.Templates {
				if !r.Enabled || r.Event(id) != domain.MailStorage {
					continue
				}
				threshold := r.FreePercent
				if threshold == 0 {
					threshold = c.StorageFreePercent
				}
				if fraction > float64(threshold) {
					continue
				}
				msg := fmt.Sprintf("剩余 / free: %.1f%% (%d bytes), 阈值 / threshold: %d%%, %s", fraction, v.AvailableBytes, threshold, v.CapacityObservedAt.UTC().Format(time.RFC3339))
				if _, err = s.store.QueueMail(ctx, domain.MailStorage, date+"/"+v.ID, domain.User{}, "共享存储空间将尽 / Shared storage running low", msg, now, domain.MailEventData{RuleID: id, Fields: map[string]string{"space": v.Name}, Revision: c.Revision}); err != nil {
					return err
				}
			}
		}
		if s.alerts != nil {
			alerts, err := s.alerts.List(ctx, false)
			if err != nil {
				return err
			}
			for _, a := range alerts {
				if a.Status != domain.AlertStatusFiring || (a.Kind != "node_storage" && a.Kind != "job_storage" && a.Kind != "group_storage") {
					continue
				}
				space := a.SourceNodeID
				if target, ok := strings.CutPrefix(a.Fingerprint, a.Kind+"_"); ok && target != "" {
					space = target
				}
				if space == "" {
					space = a.ID
				}
				if _, err = s.store.QueueMail(ctx, domain.MailStorage, date+"/"+a.ID, domain.User{}, "存储告警 / Storage alert", a.Summary, now, domain.MailEventData{Fields: map[string]string{"space": space}}); err != nil {
					return err
				}
			}
		}
	}
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	month := first.AddDate(0, -1, 0).Format("2006-01")
	if c.EnabledFor(domain.MailBilling) && s.lastMonth != month && s.billing != nil {
		bills, err := s.billing.UserSummaries(ctx, month+"-01", first.AddDate(0, 0, -1).Format(time.DateOnly))
		if err != nil {
			return err
		}
		users, err := s.store.ListUsers(ctx)
		if err != nil {
			return err
		}
		accounts := map[string]domain.User{}
		for _, u := range users {
			if u.Status == domain.UserStatusActive && u.EmailVerified {
				accounts[u.ID] = u
			}
		}
		for _, b := range bills {
			u, ok := accounts[b.OwnerID]
			if !ok {
				continue
			}
			amount, currency := statementAmount(b)
			msg := fmt.Sprintf("%s · %s\n已记录用量费用 / Recorded usage cost: %s\n详情见用量核算。 See Usage accounting for details.", u.Username, month, strings.TrimSpace(amount+" "+currency))
			note := "请在用量核算中查看明细。"
			if b.AccountingGap {
				note = "本期用量记录有缺口，请在用量核算中核对明细。"
				msg += "\n用量记录不完整 / Incomplete usage records."
			}
			if _, err = s.store.QueueMail(ctx, domain.MailBilling, month, u, "月度账单 / Monthly usage statement", msg, now, domain.MailEventData{Fields: map[string]string{"month": month, "amount": amount, "currency": currency, "note": note}}); err != nil {
				return err
			}
		}
		s.lastMonth = month
	}
	return nil
}
func statementAmount(b domain.UsageSummary) (amount, currency string) {
	format := func(v int64) string { return fmt.Sprintf("%d.%06d", v/1_000_000, v%1_000_000) }
	if len(b.CostsByCurrency) < 2 {
		return format(b.Cost.TotalCostMicros), b.Currency
	}
	parts := make([]string, 0, len(b.CostsByCurrency))
	for c, v := range b.CostsByCurrency {
		parts = append(parts, c+" "+format(v.TotalCostMicros))
	}
	sort.Strings(parts)
	return strings.Join(parts, " · "), ""
}

func (s *Service) Deliver(ctx context.Context) error {
	now := time.Now().UTC()
	ids, err := s.store.DueMail(ctx, now, 32)
	if err != nil {
		return err
	}
	var deliveryErr error
	for i, id := range ids {
		if i > 0 && time.Since(now) > time.Minute {
			break
		}
		m, c, pass, err := s.store.PrepareMail(ctx, id, time.Now().UTC())
		if err != nil {
			return err
		}
		if m.ID == "" {
			continue
		}
		var failure *domain.MailFailure
		if sendErr := s.send(ctx, c, pass, m); sendErr != nil {
			if !errors.As(sendErr, &failure) {
				failure = &domain.MailFailure{Stage: "delivery"}
			}
			deliveryErr = fmt.Errorf("%w: scheduled for retry", failure)
		}
		if err = s.store.CompleteMail(ctx, id, m.Attempts, time.Now().UTC(), failure); err != nil {
			return err
		}
	}
	return deliveryErr
}
func (s *Service) Run(ctx context.Context, report func(error)) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	var nextCollect, nextPrune time.Time
	for {
		now := time.Now().UTC()
		if !now.Before(nextCollect) {
			c, err := s.Settings(ctx)
			if err == nil && c.Enabled {
				err = s.collect(ctx, c, now)
			}
			if err != nil {
				report(err)
			}
			nextCollect = now.Add(time.Minute)
		}
		if err := s.Deliver(ctx); err != nil && ctx.Err() == nil {
			report(err)
		}
		if !now.Before(nextPrune) {
			if err := s.store.PruneMail(ctx, now); err != nil {
				report(err)
			}
			nextPrune = now.Add(24 * time.Hour)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
