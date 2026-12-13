package clusterops

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/xirang-grid/xirang/internal/domain"
)

func (s *Service) verifyBuildPrincipal(ctx context.Context, p domain.Principal, needUID bool) error {
	users, ok := s.repository.(ownerDirectoryUsers)
	if !ok || !domain.ValidInteractiveID(p.UserID) {
		return fmt.Errorf("%w: a mapped cluster account is required for this shared build path", ErrForbidden)
	}
	u, _, err := users.GetUser(ctx, p.UserID)
	if err != nil {
		return err
	}
	if u.ID != p.UserID || u.Status != domain.UserStatusActive || (needUID && (u.ComputeUID <= domain.ComputeGID || u.ComputeUID > domain.MaxComputeUID)) ||
		(p.Role == "admin" && u.Role != "admin") || p.CredentialGeneration != u.CredentialGeneration {
		return ErrForbidden
	}
	return nil
}

func (s *Service) EnableLocalBuildMounts(verify func(string, string, string) bool) {
	s.verifyLocalBuildMount = verify
}

// LocalBuildRoot preserves direct reads and publication for a legacy shared space
// when the administrator and the live controller mount authorize the whole tree.
// Native or per-entry ownership always goes through the storage worker.
func (s *Service) LocalBuildRoot(ctx context.Context, id string, actor domain.Principal) (*os.Root, error) {
	if actor.Role != "admin" || s.verifyLocalBuildMount == nil {
		return nil, nil
	}
	space, err := s.repository.GetSharedSpace(ctx, id)
	if err != nil {
		return nil, err
	}
	if usesFileWorker(space) || space.ID != id || (space.Status != "active" && space.Status != "degraded") {
		return nil, nil
	}
	if actor.UserID != "" {
		if err := s.verifyBuildPrincipal(ctx, actor, false); err != nil {
			return nil, err
		}
	}
	mount, err := os.OpenRoot(space.MountPath)
	if err != nil {
		return nil, nil // The controller may access the storage node through its file worker.
	}
	if !s.verifyLocalBuildMount(id, space.SourcePath, space.MountPath) {
		_ = mount.Close()
		return nil, nil
	}
	pinned, err := mount.Stat(".")
	current, currentErr := os.Stat(space.MountPath)
	if err != nil || currentErr != nil || !os.SameFile(pinned, current) {
		_ = mount.Close()
		return nil, nil
	}
	return mount, nil
}

func (s *Service) DownloadBuildSource(ctx context.Context, id, path string, p domain.Principal, dst io.Writer) error {
	if err := s.AuthorizeSharedPath(ctx, id, path, p, false); err != nil {
		return err
	}
	return s.downloadDirectory(ctx, id, path, p, dst, true)
}

// A file:// URI is only published for a globally routed application when its
// target nodes actually have the shared output mounted at the recorded path.
func (s *Service) PlanBuildPublication(ctx context.Context, id, path string, p domain.Principal, nodes []string) (string, error) {
	if err := s.AuthorizeSharedPath(ctx, id, path, p, true); err != nil {
		return "", err
	}
	if len(nodes) == 0 {
		return "", nil
	}
	if p.Role != "admin" {
		return "", ErrForbidden
	}
	space, err := s.repository.GetSharedSpace(ctx, id)
	if err != nil {
		return "", err
	}
	if space.OwnerGeneration != "" {
		return "", fmt.Errorf("%w: choose the shared Build volume for a routed application", ErrInvalid)
	}
	if !safePath(space.MountPath) || !safeRelativeSharedPath(path) {
		return "", ErrInvalid
	}
	visible := make(map[string]bool, len(space.Results))
	for _, result := range space.Results {
		if result.Status == "mounted" || result.Status == "available" && result.NodeID == space.SourceNodeID && space.MountPath == space.SourcePath {
			visible[result.NodeID] = true
		}
	}
	for _, node := range nodes {
		if !visible[node] {
			return "", fmt.Errorf("%w: shared output is not mounted on all selected runtime nodes", ErrInvalid)
		}
	}
	return filepath.Join(space.MountPath, path), nil
}

func (s *Service) PublishBuildFile(ctx context.Context, id, path string, p domain.Principal, src io.Reader, executable bool) error {
	if err := s.AuthorizeSharedPath(ctx, id, path, p, true); err != nil {
		return err
	}
	mode := "artifact"
	if executable {
		mode = "executable"
	}
	return s.uploadFile(ctx, id, path, p, src, false, mode)
}

// CreateSoftwareSnapshot is the only controller writer for the catalog tree.
// Use the authenticated worker's exclusive create so an existing snapshot
// cannot be replaced. The Agent stages a private executable from these bytes.
func (s *Service) CreateSoftwareSnapshot(ctx context.Context, path string, actor domain.Principal, input io.Reader) error {
	if actor.Role != "admin" || filepath.Dir(path) != domain.SoftwareSnapshotDirectory || filepath.Clean(path) != path {
		return ErrForbidden
	}
	if err := s.AuthorizeSharedPath(ctx, domain.BuildSpaceID, path, actor, true); err != nil {
		return err
	}
	unpin := s.volumes.acquire(domain.BuildSpaceID, false)
	defer unpin()
	space, node, relative, err := s.fileContextLocked(ctx, domain.BuildSpaceID, path)
	if err != nil {
		return err
	}
	if space.ID != domain.BuildSpaceID || space.Purpose != domain.SharedSpacePurposeBuild || relative != path {
		return ErrForbidden
	}
	_, err = s.ownerFileRequest(ctx, space, node, actor, "file-create", relative, "", input, io.Discard)
	return err
}
