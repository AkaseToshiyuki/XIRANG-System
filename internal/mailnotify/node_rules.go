package mailnotify

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/telemetry"
)

type Observations interface {
	ListObservations(context.Context, string, int) ([]domain.NodeResourceObservation, error)
}

func (s *Service) SetTemperatureSource(observations Observations, cadence func() time.Duration) {
	s.observations = observations
	s.cadence = cadence
}

func (s *Service) collectNodes(ctx context.Context, c domain.MailSettings, now time.Time) error {
	thermal := c.EnabledFor(domain.MailTemperature) && s.observations != nil
	if !thermal && !c.EnabledFor(domain.MailOffline) {
		return nil
	}
	nodes, err := s.store.ListNodes(ctx)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		if node.LastSeenAt.IsZero() || node.RemovedAt != nil {
			continue
		}
		if node.Status == domain.NodeStatusOffline || node.Status == domain.NodeStatusUnreachable {
			if c.EnabledFor(domain.MailOffline) {
				if _, err := s.store.QueueOfflineMail(ctx, node.ID, now, c.Revision); err != nil {
					return err
				}
			}
			continue
		}
		if !thermal {
			continue
		}
		// At the fastest supported cadence (2 s) this covers two polling intervals.
		samples, err := s.observations.ListObservations(ctx, node.ID, 64)
		if errors.Is(err, telemetry.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		slices.SortStableFunc(samples, func(a, b domain.NodeResourceObservation) int { return a.ObservedAt.Compare(b.ObservedAt) })
		if _, err = s.store.EvaluateMailTemperatures(ctx, node, samples, now, s.cadence()*2+5*time.Second, c.Revision); err != nil {
			return err
		}
	}
	return nil
}
