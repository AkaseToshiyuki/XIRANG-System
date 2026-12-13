package clusterops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

const ownerDirectoryUsageMaxAge = 5 * time.Minute

type ownerDirectoryObservation struct {
	bytes      uint64
	at         time.Time
	generation string
}

// RunOwnerDirectoryUsage samples the larger owner-managed trees independently
// of web polling and quota operations. Only one scan runs at a time.
func (s *Service) RunOwnerDirectoryUsage(ctx context.Context, report func(error)) {
	for ctx.Err() == nil {
		delay := 2 * time.Minute
		if err := s.refreshOwnerDirectoryUsage(ctx); err != nil && ctx.Err() == nil {
			report(err)
			delay = time.Minute
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Service) refreshOwnerDirectoryUsage(ctx context.Context) error {
	spaces, err := s.repository.ListSharedSpaces(ctx)
	if err != nil {
		return err
	}
	snapshot := make(map[string]ownerDirectoryObservation)
	var failures []error
	for _, space := range spaces {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if space.OwnerGeneration == "" || space.Purpose == domain.SharedSpacePurposeBuild {
			continue
		}
		used, err := s.measureOwnerDirectory(ctx, space)
		if err != nil {
			failures = append(failures, fmt.Errorf("shared storage %s: %w", space.ID, err))
			continue
		}
		snapshot[space.ID] = ownerDirectoryObservation{bytes: used, at: s.now().UTC(), generation: space.OwnerGeneration}
	}
	s.ownerDirectoryUsage.Store(&snapshot)
	return errors.Join(failures...)
}

func (s *Service) measureOwnerDirectory(ctx context.Context, space domain.SharedSpace) (uint64, error) {
	source, err := s.nodes.GetNode(ctx, space.SourceNodeID)
	if err != nil {
		return 0, err
	}
	if nodeUnavailable(source) || nodeNotOnline(source) {
		return 0, errors.New("storage source offline")
	}
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	raw, err := s.runner.Run(ctx, source, "stats", space.ID, space.SourcePath, "directory-usage", space.OwnerGeneration)
	if err != nil {
		return 0, err
	}
	var result struct {
		UsedBytes *uint64 `json:"usedBytes"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return 0, err
	}
	if result.UsedBytes == nil {
		return 0, errors.New("directory usage unavailable")
	}
	return *result.UsedBytes, nil
}
