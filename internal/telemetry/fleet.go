package telemetry

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/fleetrevision"
)

// FleetSample contains the same inventory and newest two observations as the
// per-node API. Raw records avoid decoding and re-encoding every sensor field.
type FleetSample struct {
	Observations []json.RawMessage `json:"observations"`
	Inventory    json.RawMessage   `json:"inventory,omitempty"`
}

const FleetBatchSize = 32

type fleetReader interface {
	ReadFleet(context.Context, []string, bool) (map[string]FleetSample, error)
}
type sampleReader interface {
	GetInventory(context.Context, string) (domain.NodeInventorySnapshot, error)
	ListObservations(context.Context, string, int) ([]domain.NodeResourceObservation, error)
}

func (service *Service) ReadFleet(ctx context.Context, ids []string, inventory bool) (map[string]FleetSample, error) {
	return ReadFleet(ctx, service.repository, ids, inventory)
}

func ReadFleet(ctx context.Context, reader sampleReader, ids []string, inventory bool) (map[string]FleetSample, error) {
	if len(ids) == 0 || len(ids) > FleetBatchSize {
		return nil, ErrInvalidReport
	}
	if batch, ok := reader.(fleetReader); ok {
		return batch.ReadFleet(ctx, ids, inventory)
	}
	samples := make(map[string]FleetSample, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		obs, err := reader.ListObservations(ctx, id, 2)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		sample := FleetSample{Observations: make([]json.RawMessage, 0, len(obs))}
		for i := range obs {
			raw, err := json.Marshal(obs[i])
			if err != nil {
				return nil, err
			}
			sample.Observations = append(sample.Observations, raw)
		}
		if inventory {
			item, err := reader.GetInventory(ctx, id)
			if err == nil {
				sample.Inventory, err = json.Marshal(item)
			}
			if err != nil && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
		}
		samples[id] = sample
	}
	return samples, nil
}

func (service *Service) FleetRevisions() fleetrevision.Source {
	return fleetrevision.From(service.repository)
}
