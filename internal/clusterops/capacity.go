package clusterops

import (
	"context"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sync/errgroup"
)

type capacityProbe struct {
	done        chan struct{}
	source      capacitySource
	observation capacityObservation
}

type capacitySource struct{ nodeID, path, ownerGeneration, buildParentID string }

func sourceForCapacity(space domain.SharedSpace) capacitySource {
	return capacitySource{space.SourceNodeID, space.SourcePath, space.OwnerGeneration, space.BuildParentID}
}

// RunCapacityRefresh services coalesced console requests. It owns probes even
// if the browser leaves the page and does not probe idle consoles on a timer.
func (service *Service) RunCapacityRefresh(ctx context.Context, report func(error)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-service.capacityRefresh:
		}
		spaces, err := service.repository.ListSharedSpaces(ctx)
		if err != nil {
			if ctx.Err() == nil {
				report(err)
			}
			continue
		}
		var probes errgroup.Group
		probes.SetLimit(4)
		for _, space := range spaces {
			if ctx.Err() != nil {
				break
			}
			probes.Go(func() error {
				current, err := service.repository.GetSharedSpace(ctx, space.ID)
				if err == nil && current.ID == space.ID {
					service.refreshCapacity(ctx, current, true)
				}
				return nil
			})
		}
		_ = probes.Wait()
	}
}

func (service *Service) refreshCapacity(ctx context.Context, space domain.SharedSpace, cacheFailures bool) capacityObservation {
	source := sourceForCapacity(space)
	service.capacityMu.Lock()
	if observation, ok := service.capacityCache[space.ID]; ok && observation.source == source && service.now().Sub(observation.observedAt) < capacityCacheTTL &&
		(cacheFailures || observation.failure == "") {
		service.capacityMu.Unlock()
		return observation
	}
	if running := service.capacityProbes[space.ID]; running != nil && running.source == source {
		service.capacityMu.Unlock()
		select {
		case <-running.done:
			return running.observation
		case <-ctx.Done():
			return capacityObservation{failure: ctx.Err().Error()}
		}
	}
	probe := &capacityProbe{done: make(chan struct{}), source: source}
	service.capacityProbes[space.ID] = probe
	service.capacityMu.Unlock()

	observation := service.measureCapacity(ctx, space)
	observation.source = source
	service.capacityMu.Lock()
	probe.observation = observation
	if service.capacityProbes[space.ID] == probe {
		delete(service.capacityProbes, space.ID)
		if ctx.Err() == nil {
			service.capacityCache[space.ID] = observation
		}
	}
	close(probe.done)
	service.capacityMu.Unlock()
	return observation
}

func (service *Service) measureCapacity(ctx context.Context, space domain.SharedSpace) capacityObservation {
	fail := func(reason string) capacityObservation {
		return capacityObservation{observedAt: service.now().UTC(), failure: reason}
	}
	if ctx.Err() != nil {
		return fail(ctx.Err().Error())
	}
	source, err := service.nodes.GetNode(ctx, space.SourceNodeID)
	if err != nil {
		return fail("source node unavailable")
	}
	if nodeUnavailable(source) {
		return fail("source node has been removed or rejected")
	}
	statsCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	output, err := service.runner.Run(statsCtx, source, spaceStatsArgs(space)...)
	if err != nil {
		return fail(err.Error())
	}
	observation, err := decodeSharedCapacity(output, service.now().UTC())
	if err != nil {
		return fail("invalid capacity response")
	}
	return observation
}
