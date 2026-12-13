package external

import (
	"context"
	"github.com/xirang-grid/xirang/internal/domain"
	"time"
)

func (s *Store) SaveMailSettings(ctx context.Context, c domain.MailSettings, password *string, actor domain.Principal) error {
	if err := s.Store.SaveMailSettings(ctx, c, password, actor); err != nil {
		return err
	}
	return s.persist(ctx)
}
func (s *Store) SetAccountEmail(ctx context.Context, id, email string, generation uint64) error {
	if err := s.Store.SetAccountEmail(ctx, id, email, generation); err != nil {
		return err
	}
	return s.persist(ctx)
}
func (s *Store) SetManagedAccountEmail(ctx context.Context, id, expectedEmail, email string, actor domain.Principal) (domain.User, error) {
	return afterCall(func() (domain.User, error) {
		return s.Store.SetManagedAccountEmail(ctx, id, expectedEmail, email, actor)
	}, func() error { return s.persist(ctx) })
}
func (s *Store) Announce(ctx context.Context, id, title, message string, actor domain.Principal) error {
	if err := s.Store.Announce(ctx, id, title, message, actor); err != nil {
		return err
	}
	return s.persist(ctx)
}
func (s *Store) QueueMail(ctx context.Context, kind, event string, u domain.User, title, message string, now time.Time, data ...domain.MailEventData) (bool, error) {
	changed, err := s.Store.QueueMail(ctx, kind, event, u, title, message, now, data...)
	if !changed || err != nil {
		return false, err
	}
	return true, s.persist(ctx)
}
func (s *Store) CompleteMail(ctx context.Context, id string, attempt int, now time.Time, failure *domain.MailFailure) error {
	if err := s.Store.CompleteMail(ctx, id, attempt, now, failure); err != nil {
		return err
	}
	return s.persist(ctx)
}
func (s *Store) PruneMail(ctx context.Context, now time.Time) error {
	if err := s.Store.PruneMail(ctx, now); err != nil {
		return err
	}
	return s.persist(ctx)
}
func (s *Store) ForgotPassword(ctx context.Context, username, email string) (bool, error) {
	changed, err := s.Store.ForgotPassword(ctx, username, email)
	if !changed || err != nil {
		return false, err
	}
	return true, s.persist(ctx)
}
func (s *Store) ConsumeMailCode(ctx context.Context, kind, username, code, hash string) (string, error) {
	id, err := s.Store.ConsumeMailCode(ctx, kind, username, code, hash)
	if err != nil {
		return "", err
	}
	return id, s.persist(ctx)
}
func (s *Store) PrepareMail(ctx context.Context, id string, now time.Time) (domain.MailDelivery, domain.MailSettings, string, error) {
	m, c, p, err := s.Store.PrepareMail(ctx, id, now)
	if err != nil {
		return m, c, p, err
	}
	return m, c, p, s.persist(ctx)
}

func (s *Store) EvaluateMailTemperatures(ctx context.Context, n domain.Node, samples []domain.NodeResourceObservation, now time.Time, gap time.Duration, revision uint64) (bool, error) {
	changed, err := s.Store.EvaluateMailTemperatures(ctx, n, samples, now, gap, revision)
	if err != nil || !changed {
		return changed, err
	}
	return true, s.persist(ctx)
}

func (s *Store) QueueOfflineMail(ctx context.Context, nodeID string, now time.Time, revision uint64) (bool, error) {
	changed, err := s.Store.QueueOfflineMail(ctx, nodeID, now, revision)
	if err != nil || !changed {
		return changed, err
	}
	return true, s.persist(ctx)
}
