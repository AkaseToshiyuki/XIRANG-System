package clusterops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

// PersonalUsage returns the immutable last complete scan. HTTP polling and
// account selection never trigger a filesystem walk.
func (s *Service) PersonalUsage() map[string]domain.PersonalSharedUsage {
	if snapshot := s.personalUsage.Load(); snapshot != nil {
		return *snapshot
	}
	return nil
}

func (s *Service) RunPersonalUsage(ctx context.Context, report func(error)) {
	for ctx.Err() == nil {
		delay := 5 * time.Minute
		if err := s.refreshPersonalUsage(ctx); err != nil && ctx.Err() == nil {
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

func (s *Service) refreshPersonalUsage(ctx context.Context) error {
	spaces, err := s.repository.ListSharedSpaces(ctx)
	if err != nil {
		return err
	}
	users, ok := s.repository.(ownerDirectoryUsers)
	if !ok {
		return errorsUnavailable("owner directories")
	}
	accounts, err := users.ListUsers(ctx)
	if err != nil {
		return err
	}
	totals := make(map[string]uint64)
	missing := make(map[string]bool)
	for _, space := range spaces {
		if space.Purpose == domain.SharedSpacePurposeBuild {
			continue
		}
		owners, err := s.spacePersonalBytes(ctx, space)
		if err != nil {
			return fmt.Errorf("shared storage %s: %w", space.ID, err)
		}
		for id, size := range owners {
			if size == nil || math.MaxUint64-totals[id] < *size {
				missing[id] = true
				continue
			}
			totals[id] += *size
		}
	}
	now := s.now().UTC()
	snapshot := make(map[string]domain.PersonalSharedUsage)
	for _, u := range accounts {
		if size, found := totals[u.ID]; found && !missing[u.ID] {
			name := u.DisplayName
			if name == "" {
				name = u.Username
			}
			snapshot[u.ID] = domain.PersonalSharedUsage{Bytes: size, ObservedAt: now, OwnerName: name}
		}
	}
	if ledger, ok := s.repository.(interface {
		RecordSharedStorage(context.Context, time.Time, map[string]domain.PersonalSharedUsage) error
	}); ok {
		if err := ledger.RecordSharedStorage(ctx, now, snapshot); err != nil {
			return err
		}
	}
	s.personalUsage.Store(&snapshot)
	return nil
}

func (s *Service) spacePersonalBytes(ctx context.Context, space domain.SharedSpace) (map[string]*uint64, error) {
	if space.OwnerGeneration == "" {
		owners := make(map[string]*uint64)
		for _, file := range space.FileOwners {
			if file.ID == "" {
				continue
			}
			used := owners[file.ID]
			if used == nil {
				used = new(uint64)
				owners[file.ID] = used
			}
			if !file.Directory {
				if math.MaxUint64-*used < file.SizeBytes {
					return nil, errors.New("tracked file size overflow")
				}
				*used += file.SizeBytes
			}
		}
		return owners, nil
	}
	source, err := s.nodes.GetNode(ctx, space.SourceNodeID)
	if err != nil {
		return nil, err
	}
	if nodeUnavailable(source) || nodeNotOnline(source) {
		return nil, errors.New("storage source offline")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	raw, err := s.runner.Run(ctx, source, "stats", space.ID, space.SourcePath, "personal-usage", space.OwnerGeneration)
	if err != nil {
		return nil, err
	}
	var result struct {
		Owners map[string]*uint64 `json:"owners"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	if result.Owners == nil {
		return nil, errors.New("personal directory measurements unavailable")
	}
	return result.Owners, nil
}
