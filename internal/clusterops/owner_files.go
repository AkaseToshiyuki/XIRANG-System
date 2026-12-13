package clusterops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/mountcontrol"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
)

type ownerDirectoryUsers interface {
	GetUser(context.Context, string) (domain.User, string, error)
	ListUsers(context.Context) ([]domain.User, error)
}

// Absolute browser paths name virtual folders. Relative paths retain the
// existing per-user API used by job builders and existing clients.
func ownerNamespace(path string) (space, relative string) {
	switch {
	case path == "/Build" || strings.HasPrefix(path, "/Build/"):
		return "build", strings.TrimPrefix(strings.TrimPrefix(path, "/Build"), "/")
	case path == "/~" || strings.HasPrefix(path, "/~/"):
		return "personal", strings.TrimPrefix(strings.TrimPrefix(path, "/~"), "/")
	case strings.HasPrefix(path, "/+"):
		return "public", path[2:]
	}
	return "", path
}

func (s *Service) ownerFileRequest(ctx context.Context, space domain.SharedSpace, node domain.Node, principal domain.Principal, action, path, destination string, input io.Reader, output io.Writer) ([]domain.SharedFile, error) {
	return s.ownerFile(ctx, space, node, principal, action, path, destination, input, output, nil, nil)
}

// plan, when supplied, returns the authorized worker invocation without starting it.
func (s *Service) ownerFile(ctx context.Context, space domain.SharedSpace, node domain.Node, principal domain.Principal, action, path, destination string, input io.Reader, output io.Writer, plan *[]string, emit func([]domain.SharedFile) error) ([]domain.SharedFile, error) {
	users, ok := s.repository.(ownerDirectoryUsers)
	if !ok {
		return nil, errorsUnavailable("owner directories")
	}
	id := principal.UserID
	admin := principal.Role == "admin"
	buildVolume := space.ID == domain.BuildSpaceID
	virtualRoot := path == "/"
	listRoot := !buildVolume && action == "file-list" && (virtualRoot || path == "")
	if virtualRoot && !listRoot {
		return nil, ErrForbidden
	}
	namespace, relative := ownerNamespace(path)
	if buildVolume {
		namespace, relative = "build", path
	}
	common := namespace == "build" || namespace == "public"
	showBuild := false
	if !buildVolume && (namespace == "build" || listRoot) {
		spaces, err := s.repository.ListSharedSpaces(ctx)
		if err != nil {
			return nil, err
		}
		showBuild = len(spaces) == 1 && spaces[0].ID == space.ID
	}
	archive := action == "file-archive" || action == "file-build-archive"
	readOnly := action == "file-list" || action == "file-read" || archive
	if common && !admin && !readOnly || namespace == "build" && !buildVolume && !showBuild {
		return nil, ErrForbidden
	}
	hasDestination := action == "file-rename" || action == "file-copy"
	if hasDestination && !buildVolume {
		toSpace, toPath := ownerNamespace(destination)
		if toSpace != namespace {
			return nil, ErrForbidden
		}
		destination = toPath
	}
	buildEntry := domain.SharedFile{Path: "/Build", Name: "Build", Directory: true}
	if listRoot && (virtualRoot || admin || showBuild) {
		args := []string{"file-list", space.ID, space.SourcePath, "owners", space.OwnerGeneration}
		if !admin {
			if !domain.ValidInteractiveID(id) {
				return nil, ErrForbidden
			}
			args[3] = "visible"
			args = append(args, id)
		}
		raw, err := s.runner.Run(ctx, node, args...)
		if err != nil {
			return nil, err
		}
		var ids []string
		if err := json.Unmarshal(raw, &ids); err != nil {
			return nil, err
		}
		showBuild = showBuild && slices.Contains(ids, "Build")
		if admin || virtualRoot {
			var all []domain.User
			if admin {
				all, err = users.ListUsers(ctx)
			} else {
				var u domain.User
				u, _, err = users.GetUser(ctx, id)
				if err == nil && (u.ID != id || u.Status != domain.UserStatusActive || u.ComputeUID <= domain.ComputeGID || u.ComputeUID > domain.MaxComputeUID) {
					return nil, ErrForbidden
				}
				all = []domain.User{u}
			}
			if err != nil {
				return nil, err
			}
			present := make(map[string]bool, len(ids))
			files := make([]domain.SharedFile, 0, len(all)+1)
			for _, key := range ids {
				present[key] = true
				if virtualRoot && strings.HasPrefix(key, "/+") && ownerstorage.ValidPublicFolder(key[2:]) {
					files = append(files, domain.SharedFile{Path: key, Name: key[2:], Directory: true})
				}
			}
			for _, u := range all {
				if !present[u.ID] {
					continue
				}
				key := u.ID
				if !admin {
					key = "/~"
				}
				files = append(files, domain.SharedFile{Path: key, Name: u.Username, Owner: u.Username, Directory: true, OwnedByUser: u.ID == id})
			}
			if showBuild {
				files = append(files, buildEntry)
			}
			return files, nil
		}
	}
	path = relative
	if namespace == "" && admin {
		id, path, _ = strings.Cut(path, "/")
		if hasDestination {
			target, rest, _ := strings.Cut(destination, "/")
			if target != id {
				return nil, ErrForbidden
			}
			destination = rest
		}
	}
	if !domain.ValidInteractiveID(id) || (path == "" && action != "file-list" && !archive) ||
		(namespace == "public" && !strings.Contains(path, "/") && (action == "file-write" || action == "file-create" || action == "file-publish-executable")) {
		return nil, ErrForbidden
	}
	if action == "file-copy" && namespace == "public" && !strings.Contains(destination, "/") {
		return nil, ErrForbidden
	}
	if namespace == "public" && (action == "file-mkdir" && !strings.Contains(path, "/") || action == "file-rename" && !strings.Contains(destination, "/")) {
		candidate := path
		if action == "file-rename" {
			if strings.Contains(path, "/") {
				return nil, ErrForbidden
			}
			candidate = destination
		}
		all, err := users.ListUsers(ctx)
		if err != nil {
			return nil, err
		}
		for _, u := range all {
			if strings.EqualFold(u.Username, candidate) {
				return nil, ErrInvalid
			}
		}
	}
	user, _, err := users.GetUser(ctx, id)
	if err != nil {
		return nil, err
	}
	if user.ComputeUID <= domain.ComputeGID || user.ComputeUID > domain.MaxComputeUID || (!admin || buildVolume) && user.Status != domain.UserStatusActive {
		return nil, ErrForbidden
	}
	args := []string{action, space.ID, space.SourcePath, encodeRelativePath(path)}
	switch action {
	case "file-stage":
		args[0] = "file-mkdir"
		args = append(args, "exclusive")
	case "file-archive", "file-build-archive":
		args[0] = "file-read"
		format := "zip"
		if action == "file-build-archive" {
			format = "build-zip"
		}
		args = append(args, format)
	case "file-copy":
		if destination == "" {
			return nil, ErrForbidden
		}
		args[0], args[3] = "file-write", encodeRelativePath(destination)
		args = append(args, "copy-from", encodeRelativePath(path))
		output = io.Discard
	case "file-rename":
		if destination == "" {
			return nil, ErrForbidden
		}
		args = append(args, encodeRelativePath(destination))
	case "file-write", "file-create", "file-publish-executable":
		args[0] = "file-write"
		args = append(args, strconv.FormatUint(maximumSharedFileBytes, 10))
	}
	if action == "file-create" {
		args = append(args, "create")
	} else if action == "file-publish-executable" {
		args = append(args, "executable")
	}
	worker := "owner"
	if common {
		worker = namespace + "-read"
		if admin {
			worker = namespace + "-write"
		}
	}
	generation := space.OwnerGeneration
	if buildVolume {
		generation = "_" // The source verifies its Build registration instead of a personal volume generation.
	}
	args = append(args, worker, generation, id, strconv.FormatUint(uint64(user.ComputeUID), 10))
	decorate := func(files []domain.SharedFile) error {
		for i := range files {
			e := &files[i]
			if e.Name == "" || e.Name == "." || e.Name == ".." || filepath.Base(e.Name) != e.Name || e.Path != filepath.Join(path, e.Name) {
				return errors.New("invalid owner directory entry")
			}
			if namespace == "public" {
				e.Path = "/+" + e.Path
			} else if namespace == "personal" {
				e.Path = filepath.Join("/~", e.Path)
			} else if namespace == "build" && !buildVolume {
				e.Path = filepath.Join("/Build", e.Path)
			} else if !buildVolume && admin {
				e.Path = filepath.Join(id, e.Path)
			}
			if !common {
				e.Owner = user.Username
				e.OwnedByUser = id == principal.UserID
			}
		}
		return nil
	}
	if emit != nil && action == "file-list" {
		args = append(args[:4:4], append([]string{"pages"}, args[4:]...)...)
		return nil, s.streamDirectory(ctx, node, args, func(page []domain.SharedFile) error {
			if err := decorate(page); err != nil {
				return err
			}
			return emit(page)
		})
	}
	if plan != nil {
		*plan = args
		return nil, nil
	}
	if args[0] == "file-read" || args[0] == "file-write" {
		stream, ok := s.runner.(StreamRunner)
		if !ok {
			return nil, errorsUnavailable("streaming shared files")
		}
		err = stream.RunStream(ctx, node, input, output, args...)
	} else {
		var data []byte
		data, err = s.runner.Run(ctx, node, args...)
		if err == nil && action == "file-list" {
			var files []domain.SharedFile
			if err := json.Unmarshal(data, &files); err != nil {
				return nil, err
			}
			if err := decorate(files); err != nil {
				return nil, err
			}
			if listRoot && showBuild {
				files = append(files, buildEntry)
			}
			sort.Slice(files, func(i, j int) bool {
				if files[i].Directory != files[j].Directory {
					return files[i].Directory
				}
				return strings.ToLower(files[i].Name) < strings.ToLower(files[j].Name)
			})
			return files, nil
		}
	}
	if err == nil && args[0] != "file-read" {
		s.invalidateCapacity(space.ID)
	}
	return nil, err
}

// DetachOwnerVolume switches only this space back to its retained legacy tree
// during a maintenance window. The source data and owner index survive.
func (s *Service) DetachOwnerVolume(ctx context.Context, id, generation string) error {
	if !ownerstorage.ValidGeneration(generation) {
		return ErrInvalid
	}
	release := s.volumes.acquire(id, true)
	defer release()
	s.mu.Lock()
	defer s.mu.Unlock()
	space, err := s.repository.GetSharedSpace(ctx, id)
	if err != nil {
		return err
	}
	if space.OwnerGeneration != generation {
		return ErrInvalid
	}
	if err := s.requireRemovable(ctx, space); err != nil {
		return err
	}
	source, err := s.nodes.GetNode(ctx, space.SourceNodeID)
	if err != nil {
		return err
	}
	canRevoke := slices.Contains(source.Capabilities, mountcontrol.OwnerExportCapability)
	if canRevoke && (nodeUnavailable(source) || nodeNotOnline(source)) {
		return fmt.Errorf("%w: owner export cleanup requires the source to be online", ErrInvalid)
	}
	if !canRevoke {
		// An older source can detach a local-only volume. A volume with
		// remote targets needs a source capable of confirming revocation.
		nodes, err := s.nodes.ListNodes(ctx)
		if err != nil {
			return err
		}
		remote := len(s.ownerExports[id].args) > 3
		for _, target := range selectTargets(nodes, space) {
			remote = remote || target.ID != source.ID
		}
		for _, result := range space.Results {
			remote = remote || result.NodeID != source.ID
		}
		if remote {
			return fmt.Errorf("%w: upgrade the source Agent to revoke owner export clients before detaching", ErrInvalid)
		}
	}
	for _, r := range space.Results {
		if r.NodeID == space.SourceNodeID || (r.OwnerGeneration == "" && r.OwnerClientAddress == "" && r.Status != "failed" && r.Status != "unmount_failed") {
			continue
		}
		node, err := s.nodes.GetNode(ctx, r.NodeID)
		if err != nil {
			return err
		}
		if nodeNotOnline(node) {
			return errors.New("owner mount cleanup requires the node to be online")
		}
		if _, err := s.runner.Run(ctx, node, "unmount", ownerstorage.MountID(id), ownerstorage.MountPath(id)); err != nil {
			return err
		}
	}
	delete(s.ownerExports, id)
	if canRevoke {
		if _, err := s.runner.Run(ctx, source, "owner-export-clients", id, generation); err != nil {
			return fmt.Errorf("revoke owner export clients: %w", err)
		}
	}
	space.Results = slices.Clone(space.Results)
	for i := range space.Results {
		space.Results[i].OwnerGeneration = ""
		space.Results[i].OwnerClientAddress = ""
	}
	space.OwnerGeneration = ""
	space.UpdatedAt = s.now().UTC()
	if err := s.repository.PutSharedSpace(ctx, space); err != nil {
		return err
	}
	s.invalidateCapacity(id)
	return nil
}
