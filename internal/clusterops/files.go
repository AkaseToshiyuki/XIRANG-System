package clusterops

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/filearchive"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
)

type StreamRunner interface {
	RunStream(context.Context, domain.Node, io.Reader, io.Writer, ...string) error
}

var ErrSourceExportUnavailable = errors.New("shared storage source export unavailable")

func (service *Service) ListFiles(ctx context.Context, spaceID, path string, principal domain.Principal) ([]domain.SharedFile, error) {
	space, source, relative, release, err := service.fileOperation(ctx, spaceID, path, principal, false, "")
	defer release()
	if err != nil {
		return nil, err
	}
	if usesFileWorker(space) {
		return service.ownerFileRequest(ctx, space, source, principal, "file-list", relative, "", nil, nil)
	}
	return service.listLegacyFiles(ctx, space, source, relative, principal)
}

func (service *Service) listLegacyFiles(ctx context.Context, space domain.SharedSpace, source domain.Node, relative string, principal domain.Principal) ([]domain.SharedFile, error) {
	if principal.Role != "admin" && relative != "" && !service.canManageFile(space, relative, principal) {
		return nil, ErrForbidden
	}
	output, err := service.runner.Run(ctx, source, "file-list", space.ID, space.SourcePath, encodeRelativePath(relative))
	if err != nil {
		return nil, err
	}
	var files []domain.SharedFile
	if err := json.Unmarshal(output, &files); err != nil {
		return nil, fmt.Errorf("decode shared-space file list: %w", err)
	}
	filtered := filterLegacyPage(space, principal, files)
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Directory != filtered[j].Directory {
			return filtered[i].Directory
		}
		return strings.ToLower(filtered[i].Name) < strings.ToLower(filtered[j].Name)
	})
	return filtered, nil
}

func filterLegacyPage(space domain.SharedSpace, principal domain.Principal, files []domain.SharedFile) []domain.SharedFile {
	identity := principalIdentity(principal)
	admin := principal.Role == "admin"
	filtered := make([]domain.SharedFile, 0, len(files))
	for _, file := range files {
		owner, tracked := space.FileOwners[file.Path]
		file.OwnedByUser = tracked && owner.ID == identity.ID
		if tracked {
			file.Owner = owner.Name
		}
		if admin || file.OwnedByUser {
			filtered = append(filtered, file)
		}
	}
	return filtered
}

func usesFileWorker(space domain.SharedSpace) bool {
	return space.OwnerGeneration != "" || space.ID == domain.BuildSpaceID
}

// StreamFileList keeps a single authorized directory descriptor open across batches.
func (s *Service) StreamFileList(ctx context.Context, id, path string, p domain.Principal, emit func([]domain.SharedFile) error) error {
	space, node, rel, release, err := s.fileOperation(ctx, id, path, p, false, "")
	defer release()
	if err != nil {
		return err
	}
	if usesFileWorker(space) {
		// The virtual root is a projected catalog. Preserve its name mapping.
		if space.OwnerGeneration != "" && (rel == "/" || rel == "") {
			items, e := s.ownerFileRequest(ctx, space, node, p, "file-list", rel, "", nil, nil)
			if e != nil {
				return e
			}
			return emit(items)
		}
		_, err = s.ownerFile(ctx, space, node, p, "file-list", rel, "", nil, nil, nil, emit)
		return err
	}
	if p.Role != "admin" && rel != "" && !s.canManageFile(space, rel, p) {
		return ErrForbidden
	}
	return s.streamDirectory(ctx, node, []string{"file-list", space.ID, space.SourcePath, encodeRelativePath(rel), "pages"}, func(page []domain.SharedFile) error { return emit(filterLegacyPage(space, p, page)) })
}

func (s *Service) streamDirectory(ctx context.Context, node domain.Node, args []string, emit func([]domain.SharedFile) error) error {
	runner, ok := s.runner.(StreamRunner)
	if !ok {
		return errorsUnavailable("streaming shared files")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan struct{})
	go func() { defer close(done); writer.CloseWithError(runner.RunStream(ctx, node, nil, writer, args...)) }()
	defer func() { cancel(); reader.Close(); <-done }()
	dec := json.NewDecoder(reader)
	for {
		var page []domain.SharedFile
		err := dec.Decode(&page)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err = emit(page); err != nil {
			return err
		}
	}
}

func (service *Service) DownloadFile(ctx context.Context, spaceID, path string, principal domain.Principal, output io.Writer) error {
	space, source, relative, release, err := service.fileOperation(ctx, spaceID, path, principal, false, "")
	defer release()
	if err != nil {
		return err
	}
	if usesFileWorker(space) {
		_, err := service.ownerFileRequest(ctx, space, source, principal, "file-read", relative, "", nil, output)
		return err
	}
	if relative == "" || !service.canManageFile(space, relative, principal) {
		return ErrForbidden
	}
	runner, ok := service.runner.(StreamRunner)
	if !ok {
		return errorsUnavailable("streaming shared files")
	}
	return runner.RunStream(ctx, source, nil, output, "file-read", space.ID, space.SourcePath, encodeRelativePath(relative))
}

// DownloadDirectory holds the same space snapshot and read lock as DownloadFile.
func (service *Service) DownloadDirectory(ctx context.Context, spaceID, path string, principal domain.Principal, output io.Writer) error {
	return service.downloadDirectory(ctx, spaceID, path, principal, output, false)
}

func (service *Service) downloadDirectory(ctx context.Context, spaceID, path string, principal domain.Principal, output io.Writer, buildSource bool) error {
	space, source, relative, release, err := service.fileOperation(ctx, spaceID, path, principal, false, "")
	defer release()
	if err != nil {
		return err
	}
	if relative == "" && space.ID != domain.BuildSpaceID {
		return ErrInvalid
	}
	if usesFileWorker(space) {
		action := "file-archive"
		if buildSource {
			action = "file-build-archive"
		}
		_, err = service.ownerFileRequest(ctx, space, source, principal, action, relative, "", nil, output)
		return err
	}
	stream, ok := service.runner.(StreamRunner)
	if !ok {
		return errorsUnavailable("streaming shared files")
	}
	// Legacy ownership is recorded per path. List and read only entries visible
	// to this principal, including when a folder contains mixed ownership.
	list := func(dir string, visit func(filearchive.Entry) error) error {
		parent := filepath.Join(relative, dir)
		files, err := service.listLegacyFiles(ctx, space, source, parent, principal)
		if err != nil {
			return err
		}
		for _, f := range files {
			if f.Path != filepath.Join(parent, f.Name) {
				return ErrInvalid
			}
			entry := filearchive.Entry{Name: f.Name, Directory: f.Directory, Modified: f.ModifiedAt, Mode: 0644}
			if f.Directory || f.Executable {
				entry.Mode = 0755
			}
			if err := visit(entry); err != nil {
				return err
			}
		}
		return nil
	}
	read := func(name string, out io.Writer) error {
		child := filepath.Join(relative, name)
		if !service.canManageFile(space, child, principal) {
			return ErrForbidden
		}
		return stream.RunStream(ctx, source, nil, out, "file-read", space.ID, space.SourcePath, encodeRelativePath(child))
	}
	return filearchive.Write(ctx, output, list, read)
}

func (service *Service) UploadFile(ctx context.Context, spaceID, path string, principal domain.Principal, input io.Reader) error {
	return service.uploadFile(ctx, spaceID, path, principal, input, false, "")
}

func (service *Service) CreateFile(ctx context.Context, spaceID, path string, principal domain.Principal, input io.Reader) error {
	return service.uploadFile(ctx, spaceID, path, principal, input, true, "")
}

func (service *Service) uploadFile(ctx context.Context, spaceID, path string, principal domain.Principal, input io.Reader, exclusive bool, artifactMode string) error {
	space, source, relative, release, err := service.fileOperation(ctx, spaceID, path, principal, true, "")
	defer release()
	if err != nil {
		return err
	}
	if usesFileWorker(space) {
		action := "file-write"
		if artifactMode == "executable" {
			action = "file-publish-executable"
		} else if exclusive {
			action = "file-create"
		}
		_, err := service.ownerFileRequest(ctx, space, source, principal, action, relative, "", input, io.Discard)
		return err
	}
	if relative == "" || !service.canCreateOrManageFile(space, relative, principal) {
		return ErrForbidden
	}
	mode := "upsert"
	if exclusive {
		mode = "create"
	} else if principal.Role != "admin" {
		if _, exists := space.FileOwners[relative]; exists {
			mode = "replace"
		} else {
			mode = "create"
		}
	}
	runner, ok := service.runner.(StreamRunner)
	if !ok {
		return errorsUnavailable("streaming shared files")
	}
	maximumBytes, err := service.maximumUploadBytesLocked(ctx, space, relative, principal)
	if err != nil {
		return err
	}
	counted := &countingReader{reader: input}
	args := []string{"file-write", space.ID, space.SourcePath, encodeRelativePath(relative), mode, fmt.Sprintf("%d", maximumBytes)}
	if artifactMode != "" {
		args = append(args, artifactMode)
	}
	if err := runner.RunStream(ctx, source, counted, io.Discard, args...); err != nil {
		return err
	}
	service.invalidateCapacity(space.ID)
	owner := principalIdentity(principal)
	owner.SizeBytes = counted.bytes
	return service.editOwners(ctx, space.ID, func(owners map[string]domain.SharedFileOwner) { owners[relative] = owner })
}

func (service *Service) CreateDirectory(ctx context.Context, spaceID, path string, principal domain.Principal) error {
	space, source, relative, release, err := service.fileOperation(ctx, spaceID, path, principal, true, "")
	defer release()
	if err != nil {
		return err
	}
	if usesFileWorker(space) {
		_, err := service.ownerFileRequest(ctx, space, source, principal, "file-mkdir", relative, "", nil, nil)
		return err
	}
	if relative == "" || !service.canCreateOrManageFile(space, relative, principal) {
		return ErrForbidden
	}
	// Folder uploads may revisit a directory that this user already created.
	// Treat the tracked directory as idempotent without claiming an untracked
	// filesystem entry that happens to have the same name.
	if _, exists := space.FileOwners[relative]; exists {
		return nil
	}
	if _, err := service.runner.Run(ctx, source, "file-mkdir", space.ID, space.SourcePath, encodeRelativePath(relative)); err != nil {
		return err
	}
	service.invalidateCapacity(space.ID)
	owner := principalIdentity(principal)
	owner.Directory = true
	return service.editOwners(ctx, space.ID, func(owners map[string]domain.SharedFileOwner) { owners[relative] = owner })
}

// CopyFile checks both namespaces before asking the source node to copy the data.
func (service *Service) CopyFile(ctx context.Context, spaceID, path, to string, principal domain.Principal) error {
	space, node, relative, release, err := service.fileOperation(ctx, spaceID, path, principal, true, to)
	defer release()
	if err != nil {
		return err
	}
	destination, err := sharedRelativePath(space, to)
	if err != nil || relative == "" || destination == "" {
		return ErrInvalid
	}
	if !usesFileWorker(space) {
		if !service.canManageFile(space, relative, principal) || !service.canCreateOrManageFile(space, destination, principal) {
			return ErrForbidden
		}
		maximum, err := service.maximumUploadBytesLocked(ctx, space, destination, principal)
		if err != nil {
			return err
		}
		stream, ok := service.runner.(StreamRunner)
		if !ok {
			return errorsUnavailable("copying shared files")
		}
		var receipt bytes.Buffer
		if err = stream.RunStream(ctx, node, nil, &receipt, "file-write", space.ID, space.SourcePath, encodeRelativePath(destination), "copy-from", fmt.Sprint(maximum), encodeRelativePath(relative)); err != nil {
			return err
		}
		var size uint64
		if err = json.Unmarshal(receipt.Bytes(), &size); err != nil {
			return err
		}
		owner := principalIdentity(principal)
		owner.SizeBytes = size
		service.invalidateCapacity(space.ID)
		return service.editOwners(ctx, space.ID, func(owners map[string]domain.SharedFileOwner) { owners[destination] = owner })
	}
	return service.copyOwnedFile(ctx, space, node, principal, relative, destination)
}

func (service *Service) copyOwnedFile(ctx context.Context, space domain.SharedSpace, node domain.Node, principal domain.Principal, relative, destination string) error {
	var err error
	var src, dst []string
	if _, err = service.ownerFile(ctx, space, node, principal, "file-read", relative, "", nil, nil, &src, nil); err != nil {
		return err
	}
	if _, err = service.ownerFile(ctx, space, node, principal, "file-create", destination, "", nil, nil, &dst, nil); err != nil {
		return err
	}
	from, target := src[len(src)-4:], dst[len(dst)-4:]
	args := append([]string(nil), dst[:4]...)
	if from[0] == target[0] && from[2] == target[2] {
		args = append(args, "copy-from", src[3])
	} else {
		args = append(args, "copy-owner", src[3], from[0], from[2], from[3])
	}
	args = append(args, target...)
	stream, ok := service.runner.(StreamRunner)
	if !ok {
		return errorsUnavailable("copying shared files")
	}
	err = stream.RunStream(ctx, node, nil, io.Discard, args...)
	if err == nil {
		service.invalidateCapacity(space.ID)
	}
	return err
}

// CopyDirectory stages in the destination namespace and publishes with a no-replace rename.
func (s *Service) CopyDirectory(ctx context.Context, id, path, to string, p domain.Principal) (err error) {
	space, node, source, release, err := s.fileOperation(ctx, id, path, p, true, to)
	defer release()
	if err != nil {
		return err
	}
	destination, err := sharedRelativePath(space, to)
	if err != nil || !usesFileWorker(space) {
		return ErrInvalid
	}
	var src, dst []string
	// Requiring a readable and creatable interior path also excludes virtual namespace roots.
	_, err = s.ownerFile(ctx, space, node, p, "file-read", source, "", nil, nil, &src, nil)
	if err != nil {
		return err
	}
	_, err = s.ownerFile(ctx, space, node, p, "file-create", destination, "", nil, nil, &dst, nil)
	if err != nil {
		return err
	}
	from, target := src[len(src)-4:], dst[len(dst)-4:]
	normalize := func(mode string) string { return strings.TrimSuffix(strings.TrimSuffix(mode, "-read"), "-write") }
	if normalize(from[0]) == normalize(target[0]) && (from[0] != "owner" || from[2] == target[2]) {
		// These encodings have already passed sharedRelativePath and ownerFile validation.
		srcPath, _ := base64.RawURLEncoding.DecodeString(src[3])
		dstPath, _ := base64.RawURLEncoding.DecodeString(dst[3])
		if string(srcPath) == string(dstPath) || strings.HasPrefix(string(dstPath), string(srcPath)+"/") {
			return ErrInvalid
		}
	}
	stageName := ".xirang-copy-" + rand.Text()
	stage := filepath.Join(filepath.Dir(destination), stageName)
	request := func(c context.Context, action, name, to string) ([]domain.SharedFile, error) {
		return s.ownerFileRequest(c, space, node, p, action, name, to, nil, nil)
	}
	if _, err = request(ctx, "file-stage", stage, ""); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_, removeErr := request(cleanup, "file-delete", stage, "")
			err = errors.Join(err, removeErr)
		}
	}()
	type directory struct{ src, dst string }
	pending := []directory{{source, stage}}
	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		entries, e := request(ctx, "file-list", dir.src, "")
		if e != nil {
			return e
		}
		for _, entry := range entries {
			if entry.Name == stageName {
				return ErrInvalid
			}
			name := filepath.Join(dir.dst, entry.Name)
			if entry.Directory {
				if _, e = request(ctx, "file-stage", name, ""); e != nil {
					return e
				}
				pending = append(pending, directory{entry.Path, name})
			} else if e = s.copyOwnedFile(ctx, space, node, p, entry.Path, name); e != nil {
				return e
			}
		}
	}
	_, err = request(ctx, "file-rename", stage, destination)
	return err
}

func (service *Service) RenameFile(ctx context.Context, spaceID, oldPath, newPath string, principal domain.Principal) error {
	space, source, oldRelative, release, err := service.fileOperation(ctx, spaceID, oldPath, principal, true, newPath)
	defer release()
	if err != nil {
		return err
	}
	newRelative, err := sharedRelativePath(space, newPath)
	if err != nil || oldRelative == "" || newRelative == "" {
		return ErrInvalid
	}
	if usesFileWorker(space) {
		_, err := service.ownerFileRequest(ctx, space, source, principal, "file-rename", oldRelative, newRelative, nil, nil)
		return err
	}
	if err := service.checkProtectedFileRoots(ctx, space, oldRelative, newRelative); err != nil {
		return err
	}
	if !service.canManageFile(space, oldRelative, principal) || !service.canCreateOrManageFile(space, newRelative, principal) {
		return ErrForbidden
	}
	if principal.Role != "admin" {
		if _, err := ownedSubtreeManifest(space, oldRelative, principalIdentity(principal).ID); err != nil {
			return err
		}
	}
	if _, err := service.runner.Run(ctx, source, "file-rename", space.ID, space.SourcePath, encodeRelativePath(oldRelative), encodeRelativePath(newRelative)); err != nil {
		return err
	}
	service.invalidateCapacity(space.ID)
	return service.editOwners(ctx, space.ID, func(owners map[string]domain.SharedFileOwner) {
		moved := make(map[string]domain.SharedFileOwner)
		for path, owner := range owners {
			if path == oldRelative || strings.HasPrefix(path, oldRelative+"/") {
				suffix := strings.TrimPrefix(path, oldRelative)
				moved[newRelative+suffix] = owner
				delete(owners, path)
			}
		}
		for path, owner := range moved {
			owners[path] = owner
		}
	})
}

// A legacy share can expose the parent of another volume as a directory.
// Protect the registered root from a recursive delete or rename through it.
func (service *Service) checkProtectedFileRoots(ctx context.Context, source domain.SharedSpace, relatives ...string) error {
	spaces, err := service.repository.ListSharedSpaces(ctx)
	if err != nil {
		return err
	}
	primaryID := domain.PrimarySharedSpaceID(spaces)
	for _, protected := range spaces {
		if protected.ID == source.ID || (!protected.Primary && !domain.ProtectedSharedSpace(protected.ID, primaryID)) {
			continue
		}
		for _, relative := range relatives {
			target := filepath.Join(source.SourcePath, relative)
			if containsSharedRoot(target, protected.MountPath) ||
				(source.SourceNodeID == protected.SourceNodeID && containsSharedRoot(target, protected.SourcePath)) {
				return fmt.Errorf("%w: the operation includes a protected shared volume", ErrInvalid)
			}
		}
	}
	return nil
}

func containsSharedRoot(directory, root string) bool {
	return filepath.IsAbs(root) && (root == directory || strings.HasPrefix(root, directory+"/"))
}

func (service *Service) DeleteFile(ctx context.Context, spaceID, path string, principal domain.Principal) error {
	space, source, relative, release, err := service.fileOperation(ctx, spaceID, path, principal, true, "")
	defer release()
	if err != nil {
		return err
	}
	if usesFileWorker(space) {
		_, err := service.ownerFileRequest(ctx, space, source, principal, "file-delete", relative, "", nil, nil)
		return err
	}
	if relative == "" || !service.canManageFile(space, relative, principal) {
		return ErrForbidden
	}
	if err := service.checkProtectedFileRoots(ctx, space, relative); err != nil {
		return err
	}
	arguments := []string{"file-delete", space.ID, space.SourcePath, encodeRelativePath(relative), "recursive"}
	if principal.Role != "admin" {
		allowed, allowedErr := ownedSubtreeManifest(space, relative, principalIdentity(principal).ID)
		if allowedErr != nil {
			return allowedErr
		}
		manifest, marshalErr := json.Marshal(allowed)
		if marshalErr != nil {
			return marshalErr
		}
		arguments[4] = "owned-recursive"
		arguments = append(arguments, base64.RawURLEncoding.EncodeToString(manifest))
	}
	if _, err := service.runner.Run(ctx, source, arguments...); err != nil {
		return err
	}
	service.invalidateCapacity(space.ID)
	return service.editOwners(ctx, space.ID, func(owners map[string]domain.SharedFileOwner) {
		for path := range owners {
			if path == relative || strings.HasPrefix(path, relative+"/") {
				delete(owners, path)
			}
		}
	})
}

func ownedSubtreeManifest(space domain.SharedSpace, root, ownerID string) ([]string, error) {
	paths := make([]string, 0)
	for path, owner := range space.FileOwners {
		if path != root && !strings.HasPrefix(path, root+"/") {
			continue
		}
		if owner.ID != ownerID {
			return nil, ErrForbidden
		}
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return nil, ErrForbidden
	}
	sort.Strings(paths)
	return paths, nil
}

// Pin only this volume against administrative replacement. Routine mount
// reconciliation does not own this gate. Native workers independently verify
// the generation and perform atomic operations as the authenticated Unix UID.
func (service *Service) fileOperation(ctx context.Context, spaceID, path string, principal domain.Principal, write bool, destination string) (domain.SharedSpace, domain.Node, string, func(), error) {
	unpin := service.volumes.acquire(spaceID, false)
	space, node, relative, err := service.fileContextLocked(ctx, spaceID, path)
	if err == nil && space.ID == domain.BuildSpaceID && (space.Purpose != domain.SharedSpacePurposeBuild || (write && principal.Role != "admin")) {
		err = ErrForbidden
	}
	if err == nil && write && space.ID == domain.BuildSpaceID {
		to, toErr := sharedRelativePath(space, destination)
		if toErr != nil {
			err = toErr
		} else if softwareSnapshotPath(relative) || softwareSnapshotPath(to) {
			err = fmt.Errorf("%w: software snapshots are read-only", ErrForbidden)
		}
	}
	if err != nil || usesFileWorker(space) {
		return space, node, relative, unpin, err
	}
	to, err := sharedRelativePath(space, destination)
	if err != nil {
		return space, node, relative, unpin, err
	}
	unlock := service.legacyPaths(spaceID, write, relative, to)
	var ownerDone func()
	if write {
		// The legacy quota covers all of this owner's spaces.
		ownerDone = service.legacyWriters.acquire(principalIdentity(principal).ID, true)
	}
	release := func() {
		if ownerDone != nil {
			ownerDone()
		}
		unlock()
		unpin()
	}
	space, err = service.repository.GetSharedSpace(ctx, spaceID)
	return space, node, relative, release, err
}

// Apply only this operation's ownership changes to the latest catalog. File
// data never travels through this critical section; reconciliation and other
// owners may already have committed changes since the original check.
func (service *Service) editOwners(ctx context.Context, id string, edit func(map[string]domain.SharedFileOwner)) error {
	service.mu.Lock()
	defer service.mu.Unlock()
	latest, err := service.repository.GetSharedSpace(ctx, id)
	if err != nil {
		return err
	}
	owners := maps.Clone(latest.FileOwners)
	if owners == nil {
		owners = make(map[string]domain.SharedFileOwner)
	}
	edit(owners)
	latest.FileOwners, latest.UpdatedAt = owners, service.now().UTC()
	return service.repository.PutSharedSpace(ctx, latest)
}

func (service *Service) fileContextLocked(ctx context.Context, spaceID, path string) (domain.SharedSpace, domain.Node, string, error) {
	space, err := service.repository.GetSharedSpace(ctx, spaceID)
	if err != nil {
		return domain.SharedSpace{}, domain.Node{}, "", err
	}
	source, err := service.nodes.GetNode(ctx, space.SourceNodeID)
	if err != nil {
		return domain.SharedSpace{}, domain.Node{}, "", err
	}
	relative, err := sharedRelativePath(space, path)
	if err != nil {
		return domain.SharedSpace{}, domain.Node{}, "", err
	}
	if sourceExportFailed(space) {
		return domain.SharedSpace{}, domain.Node{}, "", ErrSourceExportUnavailable
	}
	return space, source, relative, nil
}

// The source can also be a mount target. An exported source still serves files
// over SSH even if that target or another client failed to mount the volume.
func sourceExportFailed(space domain.SharedSpace) bool {
	if space.Status != "failed" {
		return false
	}
	failed := false
	for _, result := range space.Results {
		if result.NodeID != space.SourceNodeID {
			continue
		}
		switch result.Status {
		case "exported":
			return false
		case "failed":
			failed = true
		}
	}
	return failed
}

func (service *Service) canManageFile(space domain.SharedSpace, path string, principal domain.Principal) bool {
	if principal.Role == "admin" {
		return true
	}
	owner, ok := space.FileOwners[path]
	return ok && owner.ID == principalIdentity(principal).ID
}

func (service *Service) canCreateOrManageFile(space domain.SharedSpace, path string, principal domain.Principal) bool {
	if principal.Role == "admin" {
		return true
	}
	if owner, exists := space.FileOwners[path]; exists {
		return owner.ID == principalIdentity(principal).ID
	}
	parent := filepath.ToSlash(filepath.Dir(path))
	if parent == "." || parent == "" {
		return true
	}
	return service.canManageFile(space, parent, principal)
}

func principalIdentity(principal domain.Principal) domain.SharedFileOwner {
	id := strings.TrimSpace(principal.UserID)
	if id == "" {
		id = strings.TrimSpace(principal.Subject)
	}
	name := strings.TrimSpace(principal.DisplayName)
	if name == "" {
		name = strings.TrimSpace(principal.Subject)
	}
	return domain.SharedFileOwner{ID: id, Name: name}
}

const maximumSharedFileBytes = uint64(64 << 30)

type countingReader struct {
	reader io.Reader
	bytes  uint64
}

func (reader *countingReader) Read(buffer []byte) (int, error) {
	count, err := reader.reader.Read(buffer)
	reader.bytes += uint64(count)
	return count, err
}

func (service *Service) maximumUploadBytesLocked(ctx context.Context, current domain.SharedSpace, relative string, principal domain.Principal) (uint64, error) {
	service.mu.RLock()
	resolver := service.storageQuotaFor
	service.mu.RUnlock()
	if principal.Role == "admin" || resolver == nil {
		return maximumSharedFileBytes, nil
	}
	quota, err := resolver(ctx, principal)
	if err != nil {
		return 0, err
	}
	if quota <= 0 {
		return maximumSharedFileBytes, nil
	}
	spaces, err := service.repository.ListSharedSpaces(ctx)
	if err != nil {
		return 0, err
	}
	identity := principalIdentity(principal)
	var used uint64
	var native, dataVolumes int64
	for _, space := range spaces {
		if space.ID == domain.BuildSpaceID {
			continue
		}
		dataVolumes++
		if space.OwnerGeneration != "" {
			native++
			continue
		}
		for _, owner := range space.FileOwners {
			if owner.ID == identity.ID && !owner.Directory {
				if ^uint64(0)-used < owner.SizeBytes {
					return 0, ErrInvalid
				}
				used += owner.SizeBytes
			}
		}
	}
	if old, ok := current.FileOwners[relative]; ok && old.ID == identity.ID && !old.Directory && used >= old.SizeBytes {
		used -= old.SizeBytes
	}
	limit := uint64(quota)
	if native > 0 {
		limit -= uint64(quota/dataVolumes) * uint64(native)
	}
	if used >= limit {
		return 0, fmt.Errorf("%w: storage quota is exhausted", ErrForbidden)
	}
	remaining := limit - used
	if remaining > maximumSharedFileBytes {
		remaining = maximumSharedFileBytes
	}
	return remaining, nil
}

// The absolute virtual /Build namespace cannot collide with a private relative
// filename. Only its relative suffix is ever sent to a storage worker.
func sharedRelativePath(space domain.SharedSpace, path string) (string, error) {
	if space.ID == domain.BuildSpaceID && path == "/" {
		return "", nil
	}
	if space.OwnerGeneration != "" && strings.HasPrefix(path, "/") {
		namespace, relative := ownerNamespace(path)
		if path != "/" && namespace == "" {
			return "", ErrInvalid
		}
		if namespace == "public" {
			first, _, _ := strings.Cut(relative, "/")
			if !ownerstorage.ValidPublicFolder(first) {
				return "", ErrInvalid
			}
		}
		if filepath.Clean(path) != path || len(path) > 1024 || strings.ContainsRune(path, 0) {
			return "", ErrInvalid
		}
		return path, nil
	}
	return cleanRelativePath(path)
}

func cleanRelativePath(value string) (string, error) {
	value = filepath.ToSlash(strings.TrimSpace(value))
	if value == "" || value == "." {
		return "", nil
	}
	if strings.ContainsRune(value, 0) || filepath.IsAbs(value) || len(value) > 1024 {
		return "", ErrInvalid
	}
	cleaned := filepath.ToSlash(filepath.Clean(value))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", ErrInvalid
	}
	return cleaned, nil
}

func encodeRelativePath(path string) string {
	if path == "" {
		return "_"
	}
	return base64.RawURLEncoding.EncodeToString([]byte(path))
}

func errorsUnavailable(feature string) error {
	return fmt.Errorf("%w: %s is unavailable", ErrInvalid, feature)
}

func softwareSnapshotPath(path string) bool {
	return path == domain.SoftwareSnapshotDirectory || strings.HasPrefix(path, domain.SoftwareSnapshotDirectory+"/")
}
