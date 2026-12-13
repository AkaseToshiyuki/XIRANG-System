package webupdate

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xirang-grid/xirang/internal/nativeupdate"
	"github.com/xirang-grid/xirang/internal/safefile"
)

const (
	Installed      = "installed"
	maxReleases    = 4
	stateFile      = "state.json"
	maxStateSize   = 4096
	ActionActivate = "activate"
	ActionRollback = "rollback"
)

var (
	ErrConflict = errors.New("the Web console release changed; refresh and confirm again")
	ErrInvalid  = errors.New("invalid Web console update request")
)

type Status struct {
	Enabled         bool     `json:"enabled"`
	Revision        uint64   `json:"revision"`
	Active          Release  `json:"active"`
	Previous        *Release `json:"previous,omitempty"`
	Candidate       *Release `json:"candidate,omitempty"`
	CandidateStatus string   `json:"candidateStatus"`
}

type receipt struct {
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	At     time.Time `json:"at"`
}

type record struct {
	Revision uint64   `json:"revision"`
	Active   string   `json:"active"`
	Previous string   `json:"previous"`
	Releases []string `json:"releases"`
	Change   receipt  `json:"change"`
}

type snapshot struct {
	record
	bundles map[string]*bundle
	assets  map[string][]byte
}

type Service struct {
	source   string
	stateDir string
	webRoot  string
	original Release
	key      ed25519.PublicKey
	log      *slog.Logger
	mu       sync.Mutex
	current  atomic.Pointer[snapshot]
	preview  candidatePreview
}

// Cache only display metadata. Activation always verifies the signed bytes again.
type candidatePreview struct {
	file   os.FileInfo
	until  time.Time
	status Status
}

func Open(source, stateRoot, webRoot, version, controllerCommit string, logger *slog.Logger) (*Service, error) {
	key, err := nativeupdate.ReleaseKey()
	if err != nil {
		return nil, err
	}
	return open(source, stateRoot, webRoot, version, controllerCommit, key, logger)
}

func open(source, stateRoot, webRoot, version, controllerCommit string, key ed25519.PublicKey, logger *slog.Logger) (*Service, error) {
	if !filepath.IsAbs(source) || webRoot == "" || !commitPattern.MatchString(controllerCommit) {
		return nil, errors.New("web console updates require a local absolute staging directory, an installed console, and a controller build commit")
	}
	root, err := filepath.EvalSymlinks(webRoot)
	if err != nil {
		return nil, err
	}
	index, err := readRegular(root, "index.html", maxEntry)
	if err != nil || len(index) == 0 {
		return nil, errors.New("the installed Web console index is unavailable")
	}
	if logger == nil {
		logger = slog.Default()
	}
	stateDir := filepath.Join(stateRoot, controllerCommit)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	service := &Service{source: source, stateDir: stateDir, webRoot: root, key: key, log: logger,
		original: Release{ID: Installed, Version: version, Commit: controllerCommit}}
	current := &snapshot{
		record:  record{Active: Installed},
		bundles: make(map[string]*bundle),
		assets:  make(map[string][]byte),
	}
	data, err := readRegular(stateDir, stateFile, maxStateSize)
	if err == nil {
		if err := service.restore(current, data); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	service.current.Store(current)
	return service, nil
}

func (s *Service) restore(current *snapshot, data []byte) error {
	if decodeRecord(data, &current.record) != nil || current.Revision == 0 ||
		len(current.Releases) == 0 || len(current.Releases) > maxReleases ||
		current.Active == current.Previous {
		return errors.New("invalid Web console update state")
	}
	for _, id := range current.Releases {
		if !digestPattern.MatchString(id) || current.bundles[id] != nil {
			return errors.New("invalid retained Web console bundle ID")
		}
		archive, err := readRegular(s.stateDir, id+".zip", maxArchive)
		if err != nil {
			return err
		}
		release, err := verifyBundle(archive, s.key, s.original.Commit)
		if err != nil || release.ID != id || s.checkAssets(current, release) != nil {
			return errors.New("retained Web console bundle failed verification")
		}
		current.remember(release)
	}
	for _, id := range []string{current.Active, current.Previous} {
		if id != Installed && current.bundles[id] == nil {
			return errors.New("web console update state refers to a missing release")
		}
	}
	return nil
}

func (s *Service) checkAssets(current *snapshot, update *bundle) error {
	for name, data := range update.files {
		if !strings.HasPrefix(name, "assets/") {
			continue
		}
		if old := current.assets[name]; old != nil {
			if !bytes.Equal(data, old) {
				return errInvalid
			}
			continue
		}
		base, err := baselineAsset(s.webRoot, name)
		if err != nil || (base != nil && !bytes.Equal(data, base)) {
			return errInvalid
		}
	}
	return nil
}

// remember runs before publication. Shared immutable files take one memory slot.
func (current *snapshot) remember(release *bundle) {
	for name, data := range release.files {
		if strings.HasPrefix(name, "assets/") {
			if old := current.assets[name]; old != nil {
				release.files[name] = old
			} else {
				current.assets[name] = data
			}
		}
	}
	current.bundles[release.ID] = release
}

func (s *Service) candidate(current *snapshot) ([]byte, *bundle, string) {
	archive, err := readRegular(s.source, candidateFile, maxArchive)
	return s.verifyCandidate(current, archive, err)
}

func (s *Service) verifyCandidate(current *snapshot, archive []byte, err error) ([]byte, *bundle, string) {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil, "missing"
	case err != nil:
		return nil, nil, "invalid"
	}
	release, err := verifyBundle(archive, s.key, s.original.Commit)
	switch {
	case errors.Is(err, errTarget):
		return nil, nil, "incompatible"
	case err != nil:
		return nil, nil, "invalid"
	case s.checkAssets(current, release) != nil:
		return nil, nil, "asset_conflict"
	case release.ID == current.Active:
		return nil, release, "active"
	case current.bundles[release.ID] == nil && len(current.Releases) >= maxReleases:
		return nil, release, "retention_full"
	default:
		return archive, release, "ready"
	}
}

func (s *Service) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status(s.current.Load())
}

func (s *Service) status(current *snapshot) Status {
	active := s.release(current, current.Active)
	result := Status{Enabled: true, Revision: current.Revision, Active: *active, Previous: s.release(current, current.Previous)}
	file, err := safefile.OpenRegular(s.source, candidateFile)
	if err != nil {
		result.CandidateStatus = "invalid"
		if errors.Is(err, os.ErrNotExist) {
			result.CandidateStatus = "missing"
		}
		s.preview = candidatePreview{}
		return result
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		result.CandidateStatus = "invalid"
		return result
	}
	p := &s.preview
	if p.file != nil && p.status.Revision == current.Revision && time.Now().Before(p.until) &&
		os.SameFile(p.file, info) && p.file.Size() == info.Size() && p.file.ModTime().Equal(info.ModTime()) {
		return p.status
	}
	archive, err := readLimited(file, maxArchive)
	_, candidate, state := s.verifyCandidate(current, archive, err)
	if candidate != nil {
		metadata := candidate.Release
		result.Candidate = &metadata
	}
	result.CandidateStatus = state
	s.preview = candidatePreview{file: info, until: time.Now().Add(5 * time.Second), status: result}
	return result
}

func (s *Service) release(current *snapshot, id string) *Release {
	if id == Installed {
		return &s.original
	}
	if release := current.bundles[id]; release != nil {
		return &release.Release
	}
	return nil
}

func (s *Service) Change(action, id, actor string, revision uint64) (Status, error) {
	if (id != Installed && !digestPattern.MatchString(id)) || actor == "" || len(actor) > 256 {
		return Status{}, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.current.Load()
	if revision != current.Revision || id == current.Active {
		return Status{}, ErrConflict
	}
	next := &snapshot{record: current.record, bundles: current.bundles, assets: current.assets}
	switch action {
	case ActionActivate:
		data, release, state := s.candidate(current)
		if state != "ready" || id != release.ID {
			return Status{}, ErrConflict
		}
		if current.bundles[id] == nil {
			if _, err := writeAtomic(s.stateDir, id+".zip", data); err != nil {
				return Status{}, err
			}
			next.Releases = append(slices.Clone(current.Releases), id)
			next.bundles = maps.Clone(current.bundles)
			next.assets = maps.Clone(current.assets)
			next.remember(release)
		}
	case ActionRollback:
		if id != current.Previous {
			return Status{}, ErrConflict
		}
	default:
		return Status{}, ErrInvalid
	}
	next.Previous, next.Active = current.Active, id
	next.Revision++
	next.Change = receipt{Actor: actor, Action: action, At: time.Now().UTC()}
	data, err := json.Marshal(next.record)
	if err != nil {
		return Status{}, err
	}
	committed, err := writeAtomic(s.stateDir, stateFile, data)
	if committed {
		s.current.Store(next)
		s.log.Info("Web console release switched", "actor", actor, "action", action, "from", current.Active, "to", id, "revision", next.Revision)
	}
	if err != nil {
		return Status{}, fmt.Errorf("persist Web console switch (active on disk: %t): %w", committed, err)
	}
	return s.status(next), nil
}

// Content resolves a single request from one immutable snapshot. Both active
// and past imports are served, including an import first made after rollback.
func (s *Service) Content(name string) (data []byte, resolvedName, releaseID string) {
	current := s.current.Load()
	if strings.HasPrefix(name, "assets/") {
		return current.assets[name], name, current.Active
	}
	release := current.bundles[current.Active]
	if release == nil {
		return nil, name, Installed
	}
	if data := release.files[name]; data != nil {
		return data, name, current.Active
	}
	if strings.HasPrefix(name, "brand/") {
		return nil, name, current.Active
	}
	return release.files["index.html"], "index.html", current.Active
}

func writeAtomic(directory, name string, data []byte) (bool, error) {
	dir, err := os.Open(directory)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	file, err := os.CreateTemp(directory, ".pending-")
	if err != nil {
		return false, err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return false, err
	}
	if err := file.Sync(); err != nil {
		return false, err
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(file.Name(), filepath.Join(directory, name)); err != nil {
		return false, err
	}
	return true, dir.Sync()
}
