package clusterops

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/mountcontrol"
	"github.com/xirang-grid/xirang/internal/networkhealth"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
)

var ErrInvalid = errors.New("invalid shared-space request")
var ErrForbidden = errors.New("shared-space operation forbidden")
var ErrNotFound = errors.New("shared-space entry not found")
var ErrSourceFileAccessUnavailable = errors.New("shared storage source file access unavailable")

type Repository interface {
	PutSharedSpace(context.Context, domain.SharedSpace) error
	GetSharedSpace(context.Context, string) (domain.SharedSpace, error)
	ListSharedSpaces(context.Context) ([]domain.SharedSpace, error)
	DeleteSharedSpace(context.Context, string) error
}

type Nodes interface {
	GetNode(context.Context, string) (domain.Node, error)
	ListNodes(context.Context) ([]domain.Node, error)
}

type Runner interface {
	Run(context.Context, domain.Node, ...string) ([]byte, error)
}

type Service struct {
	repository            Repository
	nodes                 Nodes
	runner                Runner
	now                   func() time.Time
	mu                    sync.RWMutex
	volumes               fileLocks
	legacyFiles           fileLocks
	legacyWriters         fileLocks
	personalUsage         atomic.Pointer[map[string]domain.PersonalSharedUsage]
	ownerDirectoryUsage   atomic.Pointer[map[string]ownerDirectoryObservation]
	capacityMu            sync.Mutex
	capacityCache         map[string]capacityObservation
	capacityProbes        map[string]*capacityProbe
	capacityRefresh       chan struct{}
	defaultSourcePath     string
	defaultMountPath      string
	storageQuotaFor       func(context.Context, domain.Principal) (int64, error)
	paths                 *networkhealth.Resolver
	verifyClient          clientAddressVerifier
	verifyLocalBuildMount func(string, string, string) bool
	ownerExports          map[string]exportObservation
	startedAt             time.Time
}

func (service *Service) EnableNetworkPaths(paths *networkhealth.Resolver) { service.paths = paths }

type capacityObservation struct {
	source                 capacitySource
	usedBytes              uint64
	directoryUsageMeasured bool
	backingFilesystem      *domain.SharedBackingFilesystem
	availableBytes         uint64
	totalBytes             uint64
	observedAt             time.Time
	quotaStatus            string
	quotaEnforcedBytes     uint64
	quotaAllocatedBytes    uint64
	quotaSharedWith        string
	quotaError             string
	failure                string
}

const capacityCacheTTL = 30 * time.Second

func New(repository Repository, nodes Nodes, runner Runner) *Service {
	return &Service{
		repository: repository, nodes: nodes, runner: runner, now: time.Now,
		capacityCache: map[string]capacityObservation{}, capacityProbes: map[string]*capacityProbe{},
		capacityRefresh: make(chan struct{}, 1), ownerExports: map[string]exportObservation{}, startedAt: time.Now(),
	}
}

func (service *Service) EnableDefault(sourcePath, mountPath string) error {
	if !safePath(sourcePath) || filepath.Clean(sourcePath) != sourcePath || !safePath(mountPath) || filepath.Clean(mountPath) != mountPath {
		return ErrInvalid
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	service.defaultSourcePath = filepath.Clean(sourcePath)
	service.defaultMountPath = mountPath
	return nil
}

func (service *Service) EnableStorageQuotas(resolver func(context.Context, domain.Principal) (int64, error)) {
	service.mu.Lock()
	defer service.mu.Unlock()
	service.storageQuotaFor = resolver
}

// ResolveSharedPath returns a clean controller-visible path within an active
// shared-space mount. The caller performs operation-specific existence checks.
func (service *Service) ResolveSharedPath(ctx context.Context, spaceID, relative string) (string, error) {
	if spaceID == "" || relative == "" || filepath.IsAbs(relative) || !safeRelativeSharedPath(relative) {
		return "", ErrInvalid
	}
	space, err := service.repository.GetSharedSpace(ctx, spaceID)
	if err != nil {
		return "", err
	}
	if (space.Status != "active" && space.Status != "degraded") || !safePath(space.MountPath) {
		return "", fmt.Errorf("%w: shared space is not active", ErrInvalid)
	}
	if usesFileWorker(space) {
		return "", fmt.Errorf("%w: managed user and Build paths require the authenticated file worker", ErrInvalid)
	}
	base := filepath.Clean(space.MountPath)
	resolved := filepath.Join(base, filepath.FromSlash(relative))
	if resolved == base || !strings.HasPrefix(resolved, base+string(filepath.Separator)) {
		return "", ErrInvalid
	}
	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", fmt.Errorf("%w: shared-space mount is unavailable", ErrInvalid)
	}
	existing := resolved
	for {
		if _, statErr := os.Lstat(existing); statErr == nil {
			break
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return "", fmt.Errorf("%w: shared path is unavailable", ErrInvalid)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", ErrInvalid
		}
		existing = parent
	}
	resolvedExisting, err := filepath.EvalSymlinks(existing)
	if err != nil || (resolvedExisting != resolvedBase && !strings.HasPrefix(resolvedExisting, resolvedBase+string(filepath.Separator))) {
		return "", fmt.Errorf("%w: shared path escapes its mount", ErrInvalid)
	}
	return resolved, nil
}

// AuthorizeSharedPath applies the embedded file manager's ownership rules
// before another subsystem reads from or publishes into a shared space.
func (service *Service) AuthorizeSharedPath(ctx context.Context, spaceID, relative string, principal domain.Principal, write bool) error {
	if relative == "" || relative != strings.TrimSpace(relative) || filepath.Clean(relative) != relative {
		return ErrInvalid
	}
	service.mu.RLock()
	defer service.mu.RUnlock()
	space, err := service.repository.GetSharedSpace(ctx, spaceID)
	if err != nil {
		return err
	}
	clean, err := sharedRelativePath(space, relative)
	if err != nil {
		return err
	}
	if usesFileWorker(space) {
		if space.ID == domain.BuildSpaceID && (space.Purpose != domain.SharedSpacePurposeBuild || write && principal.Role != "admin") {
			return ErrForbidden
		}
		if err := service.verifyBuildPrincipal(ctx, principal, true); err != nil {
			return err
		}
		var plan []string
		action := "file-archive"
		if write {
			action = "file-write"
		}
		_, err := service.ownerFile(ctx, space, domain.Node{}, principal, action, clean, "", nil, nil, &plan, nil)
		return err
	}
	if _, ok := service.repository.(ownerDirectoryUsers); ok && principal.UserID != "" {
		if err := service.verifyBuildPrincipal(ctx, principal, false); err != nil {
			return err
		}
	}
	if clean == "" || principal.UserID == "" && principal.Role != "admin" {
		return ErrForbidden
	}
	allowed := service.canManageFile(space, clean, principal)
	if write {
		allowed = service.canCreateOrManageFile(space, clean, principal)
	}
	if !allowed {
		return ErrForbidden
	}
	return nil
}

func safeRelativeSharedPath(value string) bool {
	clean := filepath.Clean(filepath.FromSlash(value))
	return clean != "." && clean != ".." && !filepath.IsAbs(clean) &&
		!strings.HasPrefix(clean, ".."+string(filepath.Separator)) && !strings.ContainsRune(value, '\x00')
}

func (service *Service) List(ctx context.Context) ([]domain.SharedSpace, error) {
	spaces, _, err := service.listSharedSpaces(ctx, false)
	return spaces, err
}

// ListCached returns the volume inventory without waiting for source-node I/O.
// Pending IDs identify missing or aging observations queued for refresh.
func (service *Service) ListCached(ctx context.Context) ([]domain.SharedSpace, []string, error) {
	spaces, pending, err := service.listSharedSpaces(ctx, true)
	if len(pending) > 0 {
		select {
		case service.capacityRefresh <- struct{}{}:
		default:
		}
	}
	return spaces, pending, err
}

func (service *Service) listSharedSpaces(ctx context.Context, cachedOnly bool) ([]domain.SharedSpace, []string, error) {
	spaces, err := service.repository.ListSharedSpaces(ctx)
	if err != nil {
		return nil, nil, err
	}
	primaryID := domain.PrimarySharedSpaceID(spaces)
	var pending []string
	for index := range spaces {
		space := &spaces[index]
		space.Primary = space.ID == primaryID
		space.FileOwners = nil
		space.CapacityObservedAt, space.DirectoryUsageObservedAt, space.BackingFilesystem = nil, nil, nil
		space.UsedBytes, space.AvailableBytes, space.TotalBytes = 0, 0, 0
		space.CapacityError, space.QuotaStatus, space.QuotaError, space.QuotaSharedWith = "", "unknown", "", ""
		space.QuotaEnforcedBytes, space.QuotaAllocatedBytes = 0, 0
		// Retirement keeps an identity for audit, but not an operational mount
		// target. Also hide old persisted results before the next reconcile.
		service.pruneRetiredTargets(ctx, space)
		var observation capacityObservation
		if cachedOnly {
			cached, found := service.lastCapacity(space.ID)
			observation = cached
			matchesSource := found && observation.source == sourceForCapacity(*space)
			age := service.now().Sub(observation.observedAt)
			if !matchesSource || age >= capacityCacheTTL {
				pending = append(pending, space.ID)
				if !matchesSource || age >= 2*capacityCacheTTL {
					continue
				}
			}
		} else {
			observation = service.refreshCapacity(ctx, *space, false)
		}
		if observation.failure != "" {
			space.CapacityError = observation.failure
		} else {
			applyCapacity(space, observation)
		}
	}
	if observations := service.ownerDirectoryUsage.Load(); observations != nil {
		for index := range spaces {
			space := &spaces[index]
			obs, ok := (*observations)[space.ID]
			if ok && space.OwnerGeneration == obs.generation && service.now().Sub(obs.at) < ownerDirectoryUsageMaxAge {
				space.UsedBytes, space.DirectoryUsageObservedAt = obs.bytes, &obs.at
			}
		}
	}
	return spaces, pending, nil
}

func (service *Service) lastCapacity(spaceID string) (capacityObservation, bool) {
	service.capacityMu.Lock()
	defer service.capacityMu.Unlock()
	observation, ok := service.capacityCache[spaceID]
	return observation, ok
}

func (service *Service) storeCapacity(space domain.SharedSpace, observation capacityObservation) {
	service.capacityMu.Lock()
	defer service.capacityMu.Unlock()
	delete(service.capacityProbes, space.ID)
	observation.source = sourceForCapacity(space)
	service.capacityCache[space.ID] = observation
}

func (service *Service) invalidateCapacity(spaceID string) {
	service.capacityMu.Lock()
	defer service.capacityMu.Unlock()
	delete(service.capacityCache, spaceID)
	delete(service.capacityProbes, spaceID)
	if build, ok := service.capacityCache[domain.BuildSpaceID]; ok && build.quotaSharedWith == spaceID {
		delete(service.capacityCache, domain.BuildSpaceID)
	}
	if build := service.capacityProbes[domain.BuildSpaceID]; build != nil && build.source.buildParentID == spaceID {
		delete(service.capacityProbes, domain.BuildSpaceID)
	}
}

func applyCapacity(space *domain.SharedSpace, observation capacityObservation) {
	observedAt := observation.observedAt
	space.UsedBytes, space.AvailableBytes, space.TotalBytes =
		observation.usedBytes, observation.availableBytes, observation.totalBytes
	if observation.directoryUsageMeasured {
		space.DirectoryUsageObservedAt = &observedAt
	}
	space.BackingFilesystem = observation.backingFilesystem
	space.CapacityObservedAt = &observedAt
	space.CapacityError = ""
	if observation.quotaStatus == "shared" && (space.ID != domain.BuildSpaceID || space.Purpose != domain.SharedSpacePurposeBuild ||
		space.BuildParentID == "" || space.BuildParentID != observation.quotaSharedWith) {
		observation.quotaStatus, observation.quotaError = "unknown", "Shared quota project does not match the registered Build parent"
		observation.quotaSharedWith, observation.quotaEnforcedBytes, observation.quotaAllocatedBytes = "", 0, 0
	}
	space.QuotaSharedWith = observation.quotaSharedWith
	space.QuotaStatus, space.QuotaEnforcedBytes, space.QuotaAllocatedBytes, space.QuotaError =
		observation.quotaStatus, observation.quotaEnforcedBytes, observation.quotaAllocatedBytes, observation.quotaError
}

func (service *Service) Apply(ctx context.Context, requested domain.SharedSpace) (domain.SharedSpace, error) {
	release := service.volumes.acquire(requested.ID, true)
	defer release()
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.applyLocked(ctx, requested)
}

func (service *Service) AttachOwnerVolume(ctx context.Context, id, generation string) (domain.SharedSpace, error) {
	if !ownerstorage.ValidGeneration(generation) {
		return domain.SharedSpace{}, ErrInvalid
	}
	release := service.volumes.acquire(id, true)
	defer release()
	service.mu.Lock()
	defer service.mu.Unlock()
	space, err := service.repository.GetSharedSpace(ctx, id)
	if err != nil {
		return domain.SharedSpace{}, err
	}
	space.OwnerGeneration = generation
	return service.applyLocked(ctx, space)
}

func (service *Service) applyLocked(ctx context.Context, requested domain.SharedSpace) (domain.SharedSpace, error) {
	requested.Primary = false // The controller assigns the primary role.
	requested.Name = strings.TrimSpace(requested.Name)
	requested.SourcePath = filepath.Clean(requested.SourcePath)
	requested.MountPath = filepath.Clean(requested.MountPath)
	requested.TargetGroup = strings.TrimSpace(requested.TargetGroup)
	if requested.Name == "" || len(requested.Name) > 128 || !safePath(requested.SourcePath) || !safePath(requested.MountPath) {
		return domain.SharedSpace{}, ErrInvalid
	}
	switch requested.Target {
	case domain.SharedSpaceAll:
	case domain.SharedSpaceGroup:
		if requested.TargetGroup == "" {
			return domain.SharedSpace{}, ErrInvalid
		}
	case domain.SharedSpaceNodes:
		if len(requested.TargetNodeIDs) == 0 {
			return domain.SharedSpace{}, ErrInvalid
		}
	default:
		return domain.SharedSpace{}, ErrInvalid
	}
	source, err := service.nodes.GetNode(ctx, requested.SourceNodeID)
	if err != nil {
		return domain.SharedSpace{}, err
	}
	if nodeUnavailable(source) || !source.HasRole(domain.NodeRoleStorage) || source.ManagementAddress == "" || !hasStorageControl(source) {
		return domain.SharedSpace{}, fmt.Errorf("%w: source must be a storage node with shared-space control access", ErrInvalid)
	}
	nodes, err := service.nodes.ListNodes(ctx)
	if err != nil {
		return domain.SharedSpace{}, err
	}
	targets := selectTargets(nodes, requested)
	if len(targets) == 0 && requested.Target != domain.SharedSpaceGroup {
		return domain.SharedSpace{}, fmt.Errorf("%w: target selection is empty", ErrInvalid)
	}
	if requested.OwnerGeneration != "" && !ownerstorage.ValidGeneration(requested.OwnerGeneration) {
		return domain.SharedSpace{}, ErrInvalid
	}
	attachingOwnerVolume := false
	if requested.ID == "" {
		if requested.Purpose != "" || requested.BuildParentID != "" || strings.EqualFold(requested.Name, "Build") || !domain.ValidHomeShareName(requested.Name) {
			return domain.SharedSpace{}, fmt.Errorf("%w: share name must be a visible home directory name", ErrInvalid)
		}
		spaces, err := service.repository.ListSharedSpaces(ctx)
		if err != nil {
			return domain.SharedSpace{}, err
		}
		for _, space := range spaces {
			if space.Purpose == domain.SharedSpacePurposeBuild && conflictsWithBuild(requested, space) {
				return domain.SharedSpace{}, fmt.Errorf("%w: path overlaps the managed Build volume", ErrInvalid)
			}
			if space.Name == requested.Name {
				return domain.SharedSpace{}, fmt.Errorf("%w: shared space name already exists", ErrInvalid)
			}
		}
		if requested.OwnerGeneration != "" {
			return domain.SharedSpace{}, fmt.Errorf("%w: register the shared space before attaching its owner volume", ErrInvalid)
		}
		if requested.QuotaBytes != 0 {
			return domain.SharedSpace{}, fmt.Errorf("%w: create the shared space before setting its capacity limit", ErrInvalid)
		}
		requested.Primary = len(spaces) == 0
		requested.ID = "share_" + randomID()
		requested.CreatedAt = service.now().UTC()
		requested.FileOwners = map[string]domain.SharedFileOwner{}
	} else {
		current, getErr := service.repository.GetSharedSpace(ctx, requested.ID)
		if getErr != nil {
			return domain.SharedSpace{}, getErr
		}
		if current.Purpose == domain.SharedSpacePurposeBuild || requested.Purpose != current.Purpose || requested.BuildParentID != current.BuildParentID {
			return domain.SharedSpace{}, fmt.Errorf("%w: the Build volume is managed with its personal share", ErrInvalid)
		}
		if current.Name != requested.Name || current.SourceNodeID != requested.SourceNodeID ||
			current.SourcePath != requested.SourcePath || current.MountPath != requested.MountPath {
			return domain.SharedSpace{}, fmt.Errorf("%w: name, source, and mount paths are immutable", ErrInvalid)
		}
		if current.ID == domain.DefaultSpaceID && requested.Target != domain.SharedSpaceAll {
			return domain.SharedSpace{}, fmt.Errorf("%w: the default shared space always targets all nodes", ErrInvalid)
		}
		if requested.OwnerGeneration == "" {
			requested.OwnerGeneration = current.OwnerGeneration
		}
		if requested.OwnerGeneration != current.OwnerGeneration {
			if current.OwnerGeneration != "" {
				return domain.SharedSpace{}, fmt.Errorf("%w: owner volume already attached", ErrInvalid)
			}
			// The owner root and its quota must exist before the controller can
			// authorize clients and publish their separate UID-preserving mounts.
			if _, err := service.runner.Run(ctx, source, "stats", current.ID, current.SourcePath, "owner-attach", requested.OwnerGeneration, ownerstorage.LegacyOwnersDigest(current.FileOwners)); err != nil {
				if errors.Is(err, ErrSourceFileAccessUnavailable) {
					return domain.SharedSpace{}, err
				}
				return domain.SharedSpace{}, fmt.Errorf("%w: verify prepared owner volume: %s", ErrInvalid, err)
			}
			attachingOwnerVolume = true
		}
		requested.Primary = current.Primary
		requested.CreatedAt = current.CreatedAt
		requested.Results = current.Results
		requested.Status = current.Status
		requested.FileOwners = current.FileOwners
		requested.QuotaBytes = current.QuotaBytes
	}
	// Capacity and enforcement are observations, never client-authored state.
	requested.CapacityError, requested.CapacityObservedAt = "", nil
	requested.UsedBytes, requested.AvailableBytes, requested.TotalBytes = 0, 0, 0
	requested.DirectoryUsageObservedAt, requested.BackingFilesystem = nil, nil
	requested.QuotaStatus, requested.QuotaError, requested.QuotaSharedWith = "", "", ""
	requested.QuotaEnforcedBytes, requested.QuotaAllocatedBytes = 0, 0
	requested.UpdatedAt = service.now().UTC()
	if err := service.repository.PutSharedSpace(ctx, requested); err != nil {
		return domain.SharedSpace{}, err
	}
	if attachingOwnerVolume {
		service.invalidateCapacity(requested.ID)
	}
	reconciled, err := service.reconcileSpaceLocked(ctx, requested, nodes)
	service.describeSpace(ctx, &reconciled)
	return reconciled, err
}

// Single-volume mutation responses carry the same role as the collection.
func (service *Service) describeSpace(ctx context.Context, space *domain.SharedSpace) {
	space.FileOwners = nil
	if spaces, err := service.repository.ListSharedSpaces(ctx); err == nil {
		space.Primary = space.ID != "" && space.ID == domain.PrimarySharedSpaceID(spaces)
	}
}

func (service *Service) Reconcile(ctx context.Context) error {
	service.mu.Lock()
	defer service.mu.Unlock()
	nodes, err := service.nodes.ListNodes(ctx)
	if err != nil {
		return err
	}
	spaces, err := service.repository.ListSharedSpaces(ctx)
	if err != nil {
		return err
	}
	if ensured, changed, ensureErr := service.ensureDefaultLocked(ctx, nodes, spaces); ensureErr != nil {
		return ensureErr
	} else if changed {
		replaced := false
		for index := range spaces {
			if spaces[index].ID == ensured.ID {
				spaces[index] = ensured
				replaced = true
				break
			}
		}
		if !replaced {
			spaces = append(spaces, ensured)
		}
	}
	// Pin the role on upgraded databases before reconciling new owner volumes.
	// This also protects the same primary while its Build source is offline.
	primaryID := domain.PrimarySharedSpaceID(spaces)
	for i := range spaces {
		if spaces[i].ID == primaryID && !spaces[i].Primary {
			spaces[i].Primary = true
			if err := service.repository.PutSharedSpace(ctx, spaces[i]); err != nil {
				return err
			}
			break
		}
	}
	var failures []error
	build, changed, buildErr := service.ensureBuildSpace(ctx, nodes, spaces)
	if buildErr != nil {
		failures = append(failures, buildErr)
	} else if changed {
		updated := false
		for i := range spaces {
			if spaces[i].ID == build.ID {
				spaces[i], updated = build, true
				break
			}
		}
		if !updated {
			spaces = append(spaces, build)
		}
	}
	for _, space := range spaces {
		if space.ID == domain.BuildSpaceID && buildErr != nil {
			message := buildErr.Error()
			if space.Status == "failed" && len(space.Results) > 0 && space.Results[0].Message == message {
				continue
			}
			space.Status = "failed"
			for i := range space.Results {
				space.Results[i].Status, space.Results[i].Message = "path_pending", message
			}
			if len(space.Results) == 0 {
				space.Results = []domain.SharedSpaceNodeResult{{NodeID: space.SourceNodeID, Status: "failed", Message: message}}
			}
			space.UpdatedAt = service.now().UTC()
			if err := service.repository.PutSharedSpace(ctx, space); err != nil {
				failures = append(failures, err)
			}
			continue
		}
		if _, reconcileErr := service.reconcileSpaceLocked(ctx, space, nodes); reconcileErr != nil {
			failures = append(failures, reconcileErr)
		}
	}
	return errors.Join(failures...)
}

func (service *Service) ensureDefaultLocked(ctx context.Context, nodes []domain.Node, spaces []domain.SharedSpace) (domain.SharedSpace, bool, error) {
	if !safePath(service.defaultSourcePath) || !safePath(service.defaultMountPath) {
		return domain.SharedSpace{}, false, nil
	}
	for _, space := range spaces {
		if space.ID == domain.DefaultSpaceID {
			currentSource, sourceErr := service.nodes.GetNode(ctx, space.SourceNodeID)
			if sourceErr == nil && defaultSourceEligible(currentSource) && nodeListed(nodes, currentSource.ID) {
				return domain.SharedSpace{}, false, nil
			}
			preferredAddress := ""
			if sourceErr == nil {
				preferredAddress = currentSource.ManagementAddress
			}
			replacement, ok := selectDefaultSource(nodes, preferredAddress)
			if !ok {
				return domain.SharedSpace{}, false, nil
			}
			// Keep an in-flight operation on its verified source. A later
			// reconciliation retries failover after the last transfer finishes.
			gate, done := service.volumes.reference(space.ID)
			defer done()
			if !gate.TryLock() {
				return domain.SharedSpace{}, false, nil
			}
			defer gate.Unlock()
			space.SourceNodeID = replacement.ID
			space.Status = "applying"
			space.Results = nil
			space.UpdatedAt = service.now().UTC()
			if err := service.repository.PutSharedSpace(ctx, space); err != nil {
				return domain.SharedSpace{}, false, err
			}
			service.invalidateCapacity(space.ID)
			return space, true, nil
		}
	}
	if len(spaces) != 0 {
		return domain.SharedSpace{}, false, nil
	}
	source, ok := selectDefaultSource(nodes, "")
	if !ok {
		return domain.SharedSpace{}, false, nil
	}
	now := service.now().UTC()
	space := domain.SharedSpace{
		ID: domain.DefaultSpaceID, Primary: true, Name: "XirangShare", SourceNodeID: source.ID,
		SourcePath: service.defaultSourcePath, MountPath: service.defaultMountPath,
		Target: domain.SharedSpaceAll, Status: "applying",
		FileOwners: map[string]domain.SharedFileOwner{}, CreatedAt: now, UpdatedAt: now,
	}
	if err := service.repository.PutSharedSpace(ctx, space); err != nil {
		return domain.SharedSpace{}, false, err
	}
	return space, true, nil
}

func (service *Service) reconcileSpaceLocked(ctx context.Context, space domain.SharedSpace, nodes []domain.Node) (domain.SharedSpace, error) {
	original := space
	service.pruneRetiredTargets(ctx, &space)
	source, err := service.nodes.GetNode(ctx, space.SourceNodeID)
	if err != nil {
		space.Status = "failed"
		space.UpdatedAt = service.now().UTC()
		_ = service.repository.PutSharedSpace(ctx, space)
		return space, err
	}
	if nodeUnavailable(source) {
		err = errors.New("shared-space source node has been removed or rejected")
		space.Status = "failed"
		space.UpdatedAt = service.now().UTC()
		_ = service.repository.PutSharedSpace(ctx, space)
		return space, err
	}
	nodeByID := make(map[string]domain.Node, len(nodes))
	for _, node := range nodes {
		nodeByID[node.ID] = node
	}
	previousTargets := map[string]domain.SharedSpaceNodeResult{}
	sourceExported := false
	for _, result := range space.Results {
		if result.NodeID == source.ID && result.Status == "exported" {
			sourceExported = true
			continue
		}
		previousTargets[result.NodeID] = result
	}
	desiredTargets := selectTargets(nodes, space)
	desiredIDs := make(map[string]bool, len(desiredTargets))
	for _, target := range desiredTargets {
		desiredIDs[target.ID] = true
	}

	results := make([]domain.SharedSpaceNodeResult, 0, len(desiredTargets)+1)
	status := "active"
	var ownerPlans map[string]ownerClientPaths
	var ownerExportErr error
	build := space.Purpose == domain.SharedSpacePurposeBuild
	if build {
		ownerPlans, ownerExportErr = service.reconcileOwnerExport(ctx, source, space, desiredTargets, previousTargets)
		sourceExported = ownerExportErr == nil
		if sourceExported {
			results = append(results, domain.SharedSpaceNodeResult{NodeID: source.ID, Status: "exported"})
		} else {
			results = append(results, domain.SharedSpaceNodeResult{NodeID: source.ID, Status: "failed", Message: ownerExportErr.Error()})
			status = "failed"
		}
	} else if !sourceExported {
		if _, exportErr := service.runner.Run(ctx, source, "export", space.ID, space.SourcePath); exportErr != nil {
			results = append(results, domain.SharedSpaceNodeResult{NodeID: source.ID, Status: "failed", Message: exportErr.Error()})
			status = "failed"
		} else {
			results = append(results, domain.SharedSpaceNodeResult{NodeID: source.ID, Status: "exported"})
			sourceExported = true
		}
	} else {
		results = append(results, domain.SharedSpaceNodeResult{NodeID: source.ID, Status: "exported"})
	}

	if sourceExported && !build {
		ownerPlans, ownerExportErr = service.reconcileOwnerExport(ctx, source, space, desiredTargets, previousTargets)
		if ownerExportErr != nil {
			results[0].Message = ownerExportErr.Error()
			status = "degraded"
		}
	}
	// Reuse the source verification across all clients that need a mount this
	// pass. A local-only target also checks its generation and live quota.
	checkRemoteOwner := sync.OnceValue(func() error {
		_, err := service.runner.Run(ctx, source, "stats", space.ID, space.SourcePath, "owner", space.OwnerGeneration)
		return err
	})

	for nodeID, previous := range previousTargets {
		if desiredIDs[nodeID] || previous.Status == "failed" && space.OwnerGeneration == "" {
			continue
		}
		target, exists := nodeByID[nodeID]
		if !exists {
			results = append(results, domain.SharedSpaceNodeResult{NodeID: nodeID, Status: "unmount_failed", Message: "node is unavailable"})
			status = "degraded"
			continue
		}
		if nodeNotOnline(target) {
			results = append(results, domain.SharedSpaceNodeResult{NodeID: nodeID, Status: "unmount_failed", Message: "node is offline or unreachable"})
			status = "degraded"
			continue
		}
		if target.ID != source.ID && space.OwnerGeneration != "" {
			if _, err := service.runner.Run(ctx, target, "unmount", ownerstorage.MountID(space.ID), ownerstorage.MountPath(space.ID)); err != nil {
				results = append(results, domain.SharedSpaceNodeResult{NodeID: nodeID, Status: "unmount_failed", Message: err.Error()})
				status = "degraded"
				continue
			}
		}
		if target.ID != source.ID || space.SourcePath != space.MountPath {
			if _, unmountErr := service.runner.Run(ctx, target, "unmount", space.ID, space.MountPath); unmountErr != nil {
				results = append(results, domain.SharedSpaceNodeResult{NodeID: nodeID, Status: "unmount_failed", Message: unmountErr.Error()})
				status = "degraded"
			}
		}
	}

	for _, target := range desiredTargets {
		// Rolling upgrades retain an older Agent's confirmed mount. It cannot
		// acknowledge the new path-change contract until its capability appears.
		if !build && target.ID != source.ID && service.paths != nil && ownerPlans == nil && !slices.Contains(target.Capabilities, mountcontrol.PathCapability) {
			if previous, ok := previousTargets[target.ID]; ok && (previous.Status == "mounted" || previous.Status == "available") {
				results = append(results, previous)
				continue
			}
		}
		var selected *networkhealth.Path
		var selectedPaths []networkhealth.Path
		if service.paths != nil && target.ID != source.ID {
			var paths []networkhealth.Path
			var pathErr error
			var pathMessage = "waiting for a fresh reciprocal network path"
			plan, managed := ownerPlans[target.ID]
			if managed {
				paths, pathMessage = plan.paths, plan.problem
			} else {
				paths, pathErr = service.paths.Paths(ctx, target.ID, source.ID)
			}
			if pathErr != nil || len(paths) == 0 {
				previous := previousTargets[target.ID]
				// Carry a recent confirmation through a reciprocal probe gap
				// only while the exact client is still authenticated and its
				// existing rule can be retained. This never mounts or grants.
				if managed && sourceExported && ownerExportErr == nil && source.CertificateRevokedAt == nil && !nodeNotOnline(source) &&
					plan.verifiedKeep && previous.Status == "mounted" && previous.OwnerGeneration == space.OwnerGeneration &&
					previous.ClientAddress == plan.keep && mountCheckFresh(previous, space.ID, service.now()) {
					results = append(results, previous)
					continue
				}
				previous.OwnerClientAddress = confirmedOwnerAddress(previous, space.OwnerGeneration)
				if managed && ownerExportErr == nil && plan.keep == "" {
					previous.OwnerClientAddress = ""
				}
				previous.NodeID, previous.Status, previous.Message = target.ID, "path_pending", pathMessage
				results = append(results, previous)
				if status != "failed" {
					status = "degraded"
				}
				continue
			}
			selected = &paths[0]
			selectedPaths = paths
		}
		if ownerPlans != nil && target.ID != source.ID && !slices.Contains(target.Capabilities, mountcontrol.PathCapability) {
			previous := previousTargets[target.ID]
			if previous.OwnerGeneration != space.OwnerGeneration || previous.Status != "mounted" || selected == nil || previous.ClientAddress != selected.SourceAddress {
				previous.OwnerClientAddress = confirmedOwnerAddress(previous, space.OwnerGeneration)
				previous.NodeID, previous.Status, previous.Message = target.ID, "path_pending", "waiting for worker path-selection capability"
				if status != "failed" {
					status = "degraded"
				}
			}
			results = append(results, previous)
			continue
		}
		localOwner := target.ID == source.ID && space.OwnerGeneration != ""
		if previous, exists := previousTargets[target.ID]; exists && (!build || sourceExported) &&
			(previous.Status == "mounted" || previous.Status == "available") &&
			(!localOwner || !nodeNotOnline(target) && mountCheckFresh(previous, space.ID, service.now())) &&
			previous.OwnerGeneration == space.OwnerGeneration && (selected == nil || ((previous.MountCheckedAt == 0 || mountCheckFresh(previous, space.ID, service.now())) && previous.SourceAddress == selected.TargetAddress && previous.ClientAddress == selected.SourceAddress && previous.NetworkInterface == selected.SourceInterface)) {
			if selected != nil && previous.MountCheckedAt == 0 {
				// Schedule old receipts for a staggered first check after upgrade.
				previous.MountCheckedAt = service.now().Unix()
			}
			results = append(results, previous)
			continue
		}
		result := domain.SharedSpaceNodeResult{NodeID: target.ID, Status: "mounted"}
		if ownerPlans != nil {
			result.OwnerClientAddress = confirmedOwnerAddress(previousTargets[target.ID], space.OwnerGeneration)
		}
		switch {
		case !sourceExported:
			result.Status, result.Message = "failed", "source export is unavailable"
		case nodeNotOnline(target):
			result.Status, result.Message = "failed", "node is offline or unreachable"
		case target.ID == source.ID && space.SourcePath == space.MountPath:
			result.Status = "available"
		default:
			// Mount commands address the authenticated Agent by node ID. A
			// compute node needs neither an SSH account nor an inbound address.
			mountHost := source.ManagementAddress
			if target.ID == source.ID {
				// The export and its alias are on the same host. An old
				// enrollment address can now identify a different machine.
				mountHost = "127.0.0.1"
				if slices.Contains(target.Capabilities, mountcontrol.PathCapability) {
					for _, address := range []string{"127.0.0.1", "::1"} {
						selectedPaths = append(selectedPaths, networkhealth.Path{TargetAddress: address, SourceAddress: address, SourceInterface: "lo"})
					}
					// Support servers bound to a specific address. Repath verifies
					// the route is local and probes nfsd before mounting.
					if ip := net.ParseIP(source.ManagementAddress); ip != nil && ip.IsGlobalUnicast() {
						address := ip.String()
						selectedPaths = append(selectedPaths, networkhealth.Path{TargetAddress: address, SourceAddress: address, SourceInterface: "lo"})
					}
					selected = &selectedPaths[0]
				}
			}
			var mountErr error
			if selected == nil {
				_, mountErr = service.runner.Run(ctx, target, "mount", space.ID, mountHost, space.SourcePath, space.MountPath)
			} else {
				for _, path := range selectedPaths {
					_, mountErr = service.runner.Run(ctx, target, "repath", space.ID, path.TargetAddress, space.SourcePath, space.MountPath, path.SourceAddress, path.SourceInterface)
					if mountErr == nil {
						result.SourceAddress, result.ClientAddress, result.NetworkInterface = path.TargetAddress, path.SourceAddress, path.SourceInterface
						break
					}
					// Only preflight failures permit trying another endpoint. Never
					// repeat an operation whose mutation outcome is uncertain.
					if !strings.Contains(mountErr.Error(), "selected shared path unavailable:") {
						break
					}
				}
			}
			if mountErr != nil {
				result.Status, result.Message = "failed", mountErr.Error()
				if errors.Is(mountErr, mountcontrol.ErrRepathDeferred) {
					result.Status = "path_pending"
				}
				if selected != nil {
					result.SourceAddress, result.ClientAddress, result.NetworkInterface = "", "", ""
				}
			}
		}
		if (result.Status == "mounted" || result.Status == "available") && space.OwnerGeneration != "" {
			var mountErr error
			if localOwner {
				_, mountErr = service.runner.Run(ctx, source, "stats", space.ID, space.SourcePath, "owner-local", space.OwnerGeneration)
			} else if ownerExportErr != nil {
				mountErr = ownerExportErr
			} else {
				mountErr = checkRemoteOwner()
			}
			if target.ID != source.ID && mountErr == nil {
				p := ownerstorage.MountPath(space.ID)
				if selected == nil {
					_, mountErr = service.runner.Run(ctx, target, "mount", ownerstorage.MountID(space.ID), source.ManagementAddress, p, p)
				} else {
					_, mountErr = service.runner.Run(ctx, target, "repath", ownerstorage.MountID(space.ID), result.SourceAddress, p, p, result.ClientAddress, result.NetworkInterface)
				}
			}
			if mountErr != nil {
				result.Status, result.Message = "failed", mountErr.Error()
				if errors.Is(mountErr, mountcontrol.ErrRepathDeferred) {
					result.Status = "path_pending"
				}
			} else {
				result.OwnerGeneration = space.OwnerGeneration
				if localOwner {
					result.MountCheckedAt = service.now().Unix()
				}
				if ownerPlans != nil {
					result.OwnerClientAddress = result.ClientAddress
				}
			}
		}
		if (result.Status == "failed" || result.Status == "path_pending") && status != "failed" {
			status = "degraded"
		}
		if selected != nil && result.Status == "mounted" {
			if build {
				result.OwnerClientAddress = result.ClientAddress
			}
			result.MountCheckedAt = service.now().Unix()
		}
		results = append(results, result)
	}
	if original.Status == status && sharedSpaceResultsEqual(original.Results, results) {
		return space, nil
	}
	space.Status, space.Results, space.UpdatedAt = status, results, service.now().UTC()
	return space, service.repository.PutSharedSpace(ctx, space)
}

// Spread positive mount rechecks across nodes. A successful receipt from a
// previous boot cannot indefinitely mask an unavailable owner submount.
func mountCheckFresh(r domain.SharedSpaceNodeResult, space string, now time.Time) bool {
	h := fnv.New32a()
	_, _ = h.Write([]byte(space + "/" + r.NodeID))
	age := now.Unix() - r.MountCheckedAt
	return r.MountCheckedAt > 0 && age >= 0 && age < 300+int64(h.Sum32()%180)
}

// Only a confirmed tombstone permits forgetting a mount result. An absent
// list entry, a lookup error, or an offline host must retain pending cleanup.
// This removes controller bookkeeping; it does not claim the retired host
// was physically unmounted or that its files were deleted.
func (service *Service) pruneRetiredTargets(ctx context.Context, space *domain.SharedSpace) {
	results := make([]domain.SharedSpaceNodeResult, 0, len(space.Results))
	removed := false
	for _, result := range space.Results {
		if result.NodeID != space.SourceNodeID {
			node, err := service.nodes.GetNode(ctx, result.NodeID)
			if err == nil && (node.RemovedAt != nil || node.Status == domain.NodeStatusRemoved) {
				removed = true
				continue
			}
		}
		results = append(results, result)
	}
	if !removed {
		return
	}
	space.Results = results
	if space.Status == "degraded" {
		for _, result := range results {
			if result.Status == "failed" || result.Status == "unmount_failed" {
				return
			}
		}
		space.Status = "active"
	}
}

func sharedSpaceResultsEqual(left, right []domain.SharedSpaceNodeResult) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// Run under service.mu before removing a share or detaching its user data.
func (service *Service) requireRemovable(ctx context.Context, space domain.SharedSpace) error {
	if space.Primary || domain.ProtectedSharedSpace(space.ID, "") {
		return fmt.Errorf("%w: the primary shared volume and managed Build cannot be removed", ErrInvalid)
	}
	spaces, err := service.repository.ListSharedSpaces(ctx)
	if err != nil {
		return err
	}
	if domain.ProtectedSharedSpace(space.ID, domain.PrimarySharedSpaceID(spaces)) {
		return fmt.Errorf("%w: the primary shared volume cannot be removed", ErrInvalid)
	}
	return nil
}

func (service *Service) Delete(ctx context.Context, id string) error {
	release := service.volumes.acquire(id, true)
	defer release()
	service.mu.Lock()
	defer service.mu.Unlock()
	if domain.ProtectedSharedSpace(id, "") {
		return fmt.Errorf("%w: the primary shared volume and managed Build cannot be removed", ErrInvalid)
	}
	space, err := service.repository.GetSharedSpace(ctx, id)
	if err != nil {
		return err
	}
	if err := service.requireRemovable(ctx, space); err != nil {
		return err
	}
	source, _ := service.nodes.GetNode(ctx, space.SourceNodeID)
	nodes, err := service.nodes.ListNodes(ctx)
	if err != nil {
		return err
	}
	var failures []error
	targets := selectTargets(nodes, space)
	seen := map[string]bool{}
	for _, target := range targets {
		seen[target.ID] = true
	}
	for _, result := range space.Results {
		if seen[result.NodeID] || result.NodeID == source.ID {
			continue
		}
		if target, ok := nodeByID(nodes, result.NodeID); ok {
			targets = append(targets, target)
			seen[target.ID] = true
		}
	}
	for _, target := range targets {
		if target.ID != source.ID && space.OwnerGeneration != "" {
			if _, err := service.runner.Run(ctx, target, "unmount", ownerstorage.MountID(space.ID), ownerstorage.MountPath(space.ID)); err != nil {
				failures = append(failures, err)
			}
		}
		if target.ID == source.ID && space.SourcePath == space.MountPath {
			continue
		}
		if _, err := service.runner.Run(ctx, target, "unmount", space.ID, space.MountPath); err != nil {
			failures = append(failures, err)
		}
	}
	if space.OwnerGeneration != "" && slices.Contains(source.Capabilities, mountcontrol.OwnerExportCapability) {
		if _, err := service.runner.Run(ctx, source, "owner-export-clients", space.ID, space.OwnerGeneration); err != nil {
			return errors.Join(append(failures, err)...)
		}
		delete(service.ownerExports, space.ID)
	}

	if _, err := service.runner.Run(ctx, source, "unexport", space.ID, space.SourcePath); err != nil {
		failures = append(failures, err)
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	if err := service.repository.DeleteSharedSpace(ctx, id); err != nil {
		return err
	}
	service.invalidateCapacity(id)
	return nil
}

func nodeByID(nodes []domain.Node, id string) (domain.Node, bool) {
	for _, node := range nodes {
		if node.ID == id {
			return node, true
		}
	}
	return domain.Node{}, false
}

type SSHRunner struct {
	KeyPath        string
	KnownHostsPath string
	Paths          *networkhealth.Resolver
}

func (runner SSHRunner) Run(ctx context.Context, node domain.Node, arguments ...string) ([]byte, error) {
	var output bytes.Buffer
	if err := runner.RunStream(ctx, node, nil, &output, arguments...); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func (runner SSHRunner) RunStream(ctx context.Context, node domain.Node, input io.Reader, output io.Writer, arguments ...string) error {
	if len(arguments) == 0 {
		return ErrInvalid
	}
	if node.ManagementAddress == "" || node.SSHUser == "" {
		return fmt.Errorf("%w: management address or SSH user missing", ErrSourceFileAccessUnavailable)
	}
	remote := []string{"sudo", "-n", "/usr/local/bin/xirang-agent", "mount-helper"}
	remote = append(remote, arguments...)
	address := node.ManagementAddress
	var routeArgs []string
	strictHostKeyChecking := "accept-new"
	if runner.Paths != nil {
		paths, err := runner.Paths.Paths(ctx, "", node.ID)
		if err != nil {
			return fmt.Errorf("%w: select file transfer network path: %w", ErrSourceFileAccessUnavailable, err)
		}
		for _, path := range paths {
			if networkhealth.CheckRoute(ctx, path) != nil {
				continue
			}
			dialer := net.Dialer{Timeout: 2 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(path.SourceAddress)}}
			connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(path.TargetAddress, "22"))
			if err != nil {
				continue
			}
			connection.Close()
			address = path.TargetAddress
			// Preserve the known host identity when its transport IP changes.
			strictHostKeyChecking = "yes"
			routeArgs = []string{"-b", path.SourceAddress, "-o", "HostKeyAlias=" + node.ManagementAddress}
			break
		}
		if len(paths) > 0 && len(routeArgs) == 0 {
			return fmt.Errorf("%w: no observed file transfer path is currently reachable", ErrSourceFileAccessUnavailable)
		}
	}
	commandArguments := []string{
		"-T", "-i", runner.KeyPath, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8",
		"-o", "StrictHostKeyChecking=" + strictHostKeyChecking, "-o", "UserKnownHostsFile=" + runner.KnownHostsPath,
	}
	commandArguments = append(routeArgs, commandArguments...)
	commandArguments = append(commandArguments, node.SSHUser+"@"+address)
	commandArguments = append(commandArguments, remote...)
	command := exec.CommandContext(ctx, "ssh", commandArguments...)
	command.Stdin = input
	command.Stdout = output
	var errorOutput bytes.Buffer
	command.Stderr = &errorOutput
	err := command.Run()
	if err != nil {
		message := strings.TrimSpace(errorOutput.String())
		if len(message) > 512 {
			message = message[len(message)-512:]
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && (exit.ExitCode() == 255 || strings.HasPrefix(message, "sudo:")) {
			return fmt.Errorf("%w on %s: %s", ErrSourceFileAccessUnavailable, node.Name, message)
		}
		return fmt.Errorf("mount command on %s failed: %s", node.Name, message)
	}
	return nil
}

func selectTargets(nodes []domain.Node, space domain.SharedSpace) []domain.Node {
	ids := make(map[string]bool, len(space.TargetNodeIDs))
	for _, id := range space.TargetNodeIDs {
		ids[id] = true
	}
	result := []domain.Node{}
	for _, node := range nodes {
		if nodeUnavailable(node) {
			continue
		}
		switch space.Target {
		case domain.SharedSpaceAll:
			result = append(result, node)
		case domain.SharedSpaceGroup:
			if node.Group == space.TargetGroup {
				result = append(result, node)
			}
		case domain.SharedSpaceNodes:
			if ids[node.ID] {
				result = append(result, node)
			}
		}
	}
	return result
}

func nodeUnavailable(node domain.Node) bool {
	return node.RemovedAt != nil || node.Status == domain.NodeStatusRemoved || node.Status == domain.NodeStatusRejected
}

func nodeNotOnline(node domain.Node) bool {
	return node.Status == domain.NodeStatusOffline || node.Status == domain.NodeStatusUnreachable
}

func nodeListed(nodes []domain.Node, id string) bool {
	_, ok := nodeByID(nodes, id)
	return ok
}

func defaultSourceEligible(node domain.Node) bool {
	return !nodeUnavailable(node) && node.HasRole(domain.NodeRoleManagement) && node.HasRole(domain.NodeRoleStorage) &&
		node.ManagementAddress != "" && hasStorageControl(node)
}

func hasStorageControl(node domain.Node) bool {
	return node.SSHUser != "" || slices.Contains(node.Capabilities, mountcontrol.Capability)
}

func selectDefaultSource(nodes []domain.Node, preferredAddress string) (domain.Node, bool) {
	var fallback domain.Node
	for _, node := range nodes {
		if !defaultSourceEligible(node) {
			continue
		}
		if preferredAddress != "" && node.ManagementAddress == preferredAddress {
			return node, true
		}
		if fallback.ID == "" || (fallback.Status != domain.NodeStatusReady && node.Status == domain.NodeStatusReady) {
			fallback = node
		}
	}
	return fallback, fallback.ID != ""
}

func safePath(value string) bool {
	if !filepath.IsAbs(value) || value == "/" || len(value) > 512 {
		return false
	}
	for _, character := range value {
		if !((character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || strings.ContainsRune("/._-", character)) {
			return false
		}
	}
	return true
}

func randomID() string {
	buffer := make([]byte, 12)
	if _, err := rand.Read(buffer); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return base64.RawURLEncoding.EncodeToString(buffer)
}
