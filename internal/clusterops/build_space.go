package clusterops

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/mountcontrol"
)

func conflictsWithBuild(space, build domain.SharedSpace) bool {
	overlap := func(a, b string) bool {
		return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
	}
	return overlap(space.MountPath, build.MountPath) ||
		(space.SourceNodeID == build.SourceNodeID && (overlap(space.SourcePath, build.SourcePath) || overlap(space.MountPath, build.SourcePath)))
}

func (s *Service) ensureBuildSpace(ctx context.Context, nodes []domain.Node, spaces []domain.SharedSpace) (domain.SharedSpace, bool, error) {
	var existing, parent, primary *domain.SharedSpace
	nativeCount := 0
	for i := range spaces {
		space := &spaces[i]
		if space.ID == domain.BuildSpaceID {
			if space.Purpose != domain.SharedSpacePurposeBuild || space.BuildParentID == "" {
				return domain.SharedSpace{}, false, errors.New("shared Build identity is already occupied")
			}
			existing = space
		} else if space.Purpose == domain.SharedSpacePurposeBuild || strings.EqualFold(space.Name, "Build") {
			return domain.SharedSpace{}, false, errors.New("shared Build name is already occupied")
		} else if space.ID == domain.DefaultSpaceID {
			parent = space
		} else if space.OwnerGeneration != "" {
			nativeCount++
			primary = space
		}
	}
	if existing != nil {
		// The first accepted parent is durable, even when more personal
		// volumes are configured later. Never switch an existing data source.
		parent = nil
		for i := range spaces {
			if spaces[i].ID == existing.BuildParentID {
				parent = &spaces[i]
				break
			}
		}
		if parent == nil || existing.SourceNodeID != parent.SourceNodeID {
			return domain.SharedSpace{}, false, errors.New("managed Build parent or storage source has changed")
		}
	} else if parent == nil && nativeCount == 1 && primary.ID == domain.PrimarySharedSpaceID(spaces) {
		parent = primary
	}
	if parent == nil {
		return domain.SharedSpace{}, false, nil
	}
	source, ok := nodeByID(nodes, parent.SourceNodeID)
	if !ok || !slices.Contains(source.Capabilities, mountcontrol.BuildExportCapability) {
		return domain.SharedSpace{}, false, nil
	}
	path := filepath.Join(filepath.Dir(parent.SourcePath), "Build")
	build := domain.SharedSpace{ID: domain.BuildSpaceID, Name: "Build", Purpose: domain.SharedSpacePurposeBuild, BuildParentID: parent.ID,
		SourceNodeID: source.ID, SourcePath: path, MountPath: path, Status: "applying", CreatedAt: s.now().UTC()}
	for _, space := range spaces {
		if space.ID != build.ID && conflictsWithBuild(space, build) {
			return domain.SharedSpace{}, false, errors.New("configured shared path overlaps the managed Build volume")
		}
	}
	if existing != nil {
		if existing.SourcePath != path || existing.MountPath != path || existing.OwnerGeneration != "" {
			return domain.SharedSpace{}, false, errors.New("managed Build volume identity differs from its parent")
		}
		if existing.Target == parent.Target && existing.TargetGroup == parent.TargetGroup && slices.Equal(existing.TargetNodeIDs, parent.TargetNodeIDs) {
			return domain.SharedSpace{}, false, nil
		}
		build = *existing
	}
	build.Target, build.TargetGroup, build.TargetNodeIDs = parent.Target, parent.TargetGroup, slices.Clone(parent.TargetNodeIDs)
	build.UpdatedAt = s.now().UTC()
	err := s.repository.PutSharedSpace(ctx, build)
	return build, err == nil, err
}
