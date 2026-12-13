// Package statearchive schedules cold retention for the local controller state.
package statearchive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
)

type Repository interface {
	StateArchivePolicy(context.Context) (domain.StateArchivePolicy, error)
	SaveStateArchivePolicy(context.Context, domain.StateArchivePolicy, domain.Principal) error
	StateArchiveSizes(context.Context) (int64, int64, error)
	ListSharedSpaces(context.Context) ([]domain.SharedSpace, error)
	RunStateArchive(context.Context, string, *os.File, time.Time, bool) (int, error)
}

type latest struct {
	policy       domain.StateArchivePolicy
	at, archived *time.Time
	records      int
	running      bool
	message      string
}

type Service struct {
	store   Repository
	localID func(context.Context) (string, error)
	open    func(domain.OwnerVolume, string, bool) (string, *os.File, error)
	hold    func() bool
	wake    chan struct{}
	mu      sync.Mutex
	last    latest
}

func upgradeHeld() bool {
	info, err := os.Lstat("/run/xirang-state-archive-upgrade-hold")
	return err == nil && info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Uid == 0 && info.Mode().Perm()&0022 == 0
}

func New(store Repository, localID func(context.Context) (string, error)) *Service {
	return &Service{store: store, localID: localID, open: ownerstorage.ArchiveDirectory, hold: upgradeHeld, wake: make(chan struct{}, 1)}
}

func (s *Service) volumes(ctx context.Context) ([]domain.SharedSpace, error) {
	id, err := s.localID(ctx)
	if err != nil {
		return nil, err
	}
	spaces, err := s.store.ListSharedSpaces(ctx)
	if err != nil {
		return nil, err
	}
	var local []domain.SharedSpace
	for _, space := range spaces {
		if space.SourceNodeID == id && ownerstorage.ValidGeneration(space.OwnerGeneration) && domain.ValidInteractiveID(space.ID) {
			local = append(local, space)
		}
	}
	return local, nil
}

func selected(spaces []domain.SharedSpace, id string) (domain.OwnerVolume, bool) {
	for _, v := range spaces {
		if v.ID == id || (id == "" && len(spaces) == 1) {
			return domain.OwnerVolume{SpaceID: v.ID, Generation: v.OwnerGeneration, Source: true}, true
		}
	}
	return domain.OwnerVolume{}, false
}

func (s *Service) Status(ctx context.Context) (domain.StateArchiveStatus, error) {
	out := domain.StateArchiveStatus{StateArchivePolicy: domain.StateArchivePolicy{LimitBytes: domain.DefaultStateLimit}, RetentionDays: domain.StateArchiveDays, Spaces: []domain.StateArchiveSpace{}}
	if s.store == nil {
		out.Status = "unsupported"
		out.Message = "Shared archive is unavailable with external control state"
		return out, nil
	}
	p, err := s.store.StateArchivePolicy(ctx)
	if err != nil {
		return out, err
	}
	out.StateArchivePolicy = p
	out.UsedBytes, out.FileBytes, err = s.store.StateArchiveSizes(ctx)
	if err != nil {
		return out, err
	}
	spaces, err := s.volumes(ctx)
	if err != nil {
		out.Status = "unavailable"
		out.Message = err.Error()
		return out, nil
	}
	for _, space := range spaces {
		out.Spaces = append(out.Spaces, domain.StateArchiveSpace{ID: space.ID, Name: space.Name})
	}
	s.mu.Lock()
	l := s.last
	s.mu.Unlock()
	out.LastRunAt, out.LastArchivedAt, out.LastBatchRecords = l.at, l.archived, l.records
	v, ok := selected(spaces, p.SpaceID)
	if !ok {
		out.Status = "unconfigured"
		out.Message = "Select a local native shared volume"
		return out, nil
	}
	out.EffectiveSpaceID = v.SpaceID
	_, dir, err := s.open(v, p.Directory, false)
	if err != nil {
		out.Status = "unavailable"
		out.Message = err.Error()
		return out, nil
	}
	dir.Close()
	out.Status = "ready"
	if s.hold() {
		out.Status = "held"
		return out, nil
	}
	if l.policy == p {
		if l.running {
			out.Status = "archiving"
		} else if l.message != "" {
			out.Status = "unavailable"
			out.Message = l.message
		}
	}
	return out, nil
}

func (s *Service) Update(ctx context.Context, p domain.StateArchivePolicy, actor domain.Principal) (domain.StateArchiveStatus, error) {
	var empty domain.StateArchiveStatus
	if actor.Role != "admin" || actor.Subject == "" {
		return empty, identity.ErrForbidden
	}
	if s.store == nil {
		return empty, fmt.Errorf("%w: external control state", identity.ErrInvalid)
	}
	if !p.Valid() {
		return empty, identity.ErrInvalid
	}
	current, err := s.store.StateArchivePolicy(ctx)
	if err != nil {
		return empty, err
	}
	// Allow capacity recovery even if the previously selected archive is offline.
	if current.SpaceID != p.SpaceID || current.Directory != p.Directory {
		spaces, err := s.volumes(ctx)
		if err != nil {
			return empty, err
		}
		v, ok := selected(spaces, p.SpaceID)
		if p.SpaceID != "" && !ok {
			return empty, fmt.Errorf("%w: select a local native shared volume", identity.ErrInvalid)
		}
		if ok {
			_, dir, err := s.open(v, p.Directory, true)
			if err != nil {
				return empty, fmt.Errorf("%w: archive target: %v", identity.ErrInvalid, err)
			}
			dir.Close()
		}
	}
	if err := s.store.SaveStateArchivePolicy(ctx, p, actor); err != nil {
		return empty, err
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return s.Status(ctx)
}

func (s *Service) batch(ctx context.Context, now time.Time, pressure bool) (bool, bool, error) {
	if s.hold() {
		return false, false, nil
	}
	p, err := s.store.StateArchivePolicy(ctx)
	if err != nil {
		return false, false, err
	}
	spaces, err := s.volumes(ctx)
	if err != nil {
		return false, false, err
	}
	v, ok := selected(spaces, p.SpaceID)
	if !ok {
		used, _, err := s.store.StateArchiveSizes(ctx)
		if err == nil && used >= p.LimitBytes-p.LimitBytes/10 {
			err = errors.New("controller state is approaching its limit; select a local archive volume")
		}
		return false, false, err
	}
	s.mu.Lock()
	s.last.policy = p
	s.last.at = &now
	s.last.running = true
	s.mu.Unlock()
	result := 0
	var outcome error
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.last.running = false
		s.last.message = ""
		if outcome != nil {
			s.last.message = outcome.Error()
		}
		if result > 0 {
			s.last.archived = &now
			s.last.records = result
		}
	}()
	var path string
	var dir *os.File
	path, dir, outcome = s.open(v, p.Directory, true)
	if outcome != nil {
		return false, false, outcome
	}
	defer dir.Close()
	var used int64
	used, _, outcome = s.store.StateArchiveSizes(ctx)
	if outcome != nil {
		return false, false, outcome
	}
	// Hysteresis preserves room for new writes while archived pages become reusable.
	if pressure {
		pressure = used >= p.LimitBytes-p.LimitBytes/5
	} else {
		pressure = used >= p.LimitBytes-p.LimitBytes/10
	}
	result, outcome = s.store.RunStateArchive(ctx, path, dir, now.AddDate(0, 0, -domain.StateArchiveDays), pressure)
	if outcome == nil && result == 0 && used >= p.LimitBytes-p.LimitBytes/10 {
		outcome = errors.New("controller state is approaching its limit and no eligible history can be archived")
	}
	return result > 0, pressure, outcome
}

func (s *Service) Run(ctx context.Context, warn func(error)) {
	if s.store == nil {
		return
	}
	delay := time.Duration(0)
	var pressure bool
	var lastError string
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
			timer.Stop()
		case <-timer.C:
		}
		more, p, err := s.batch(ctx, time.Now().UTC(), pressure)
		if ctx.Err() != nil {
			return
		}
		pressure = p
		switch {
		case err != nil:
			if err.Error() != lastError && !errors.Is(err, context.Canceled) {
				warn(err)
			}
			lastError = err.Error()
			delay = time.Minute
		case more:
			lastError = ""
			delay = 250 * time.Millisecond
		default:
			lastError = ""
			delay = time.Minute
		}
	}
}
