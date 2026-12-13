package build

import (
	"archive/zip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/safefile"
	"golang.org/x/sys/unix"
)

type buildSource struct {
	tree    fs.FS
	release func()
}

func (s *buildSource) close() {
	if s.release != nil {
		s.release()
		s.release = nil
	}
}

func (s *buildSource) copyTo(ctx context.Context, destination string, shared bool, uid, gid int) error {
	defer s.close()
	return copyTreeOwnedContext(ctx, s.tree, destination, shared, uid, gid)
}

func openBuildSource(path string) (buildSource, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return buildSource{}, fmt.Errorf("%w: source directory unavailable", ErrInvalidRequest)
	}
	return buildSource{root.FS(), func() { _ = root.Close() }}, nil
}

func validSharedBuildPath(p string) bool {
	return p != "" && p == strings.TrimSpace(p) && len(p) <= 1024 && filepath.Clean(p) == p && !strings.ContainsRune(p, 0) &&
		(p == "/" || fs.ValidPath(strings.TrimPrefix(p, "/")) && p != ".")
}

func buildPublishPath(recipe domain.BuildRecipe) string {
	if recipe.PublishPath != "" {
		return recipe.PublishPath
	}
	return recipe.OutputPath
}

// Explicit local-path adapters are trusted administrator integrations. Member
// builds always need the storage worker and its per-entry access checks.
func (s *Service) localSharedBuildPath(ctx context.Context, id, path string, actor domain.Principal, write bool) (string, error) {
	if actor.Role != "admin" || s.resolveSharedPath == nil || filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: shared builds require an authenticated storage worker", ErrForbidden)
	}
	if s.authorizeSharedPath != nil {
		if err := s.authorizeSharedPath(ctx, id, path, actor, write); err != nil {
			return "", err
		}
	}
	return s.resolveSharedPath(ctx, id, path)
}

const (
	maxBuildSourceBytes          int64 = 1 << 30
	maxSharedBuildStagingBytes   int64 = 64 << 30
	maxBuildSourceEntries              = 32768
	maxBuildSourceDirectoryBytes       = 4 << 20
)

type sourceSpool struct {
	file     *os.File
	reserved *atomic.Int64
	size     int64
	limit    int64
}

func (s *sourceSpool) Write(p []byte) (int, error) {
	n := int64(len(p))
	if n > maxBuildSourceBytes-s.size {
		return 0, fmt.Errorf("%w: shared source exceeds the 1 GiB snapshot limit", ErrInvalidRequest)
	}
	if s.reserved.Add(n) > s.limit {
		s.reserved.Add(-n)
		return 0, fmt.Errorf("%w: shared build source staging limit exceeded", ErrInvalidRequest)
	}
	written, err := s.file.Write(p)
	s.size += int64(written)
	s.reserved.Add(int64(written) - n)
	return written, err
}

func (s *sourceSpool) close() {
	_ = s.file.Close()
	s.reserved.Add(-s.size)
}

// ZIP is the existing file-worker directory transport. Keep a single unlinked
// snapshot and extract directly into the isolated workspace. No access to the
// user's guard, its Unix identity, or a client NFS mount is needed here.
func (s *Service) sharedBuildSource(ctx context.Context, recipe domain.BuildRecipe, actor domain.Principal) (buildSource, error) {
	mount, err := s.sharedFiles.LocalBuildRoot(ctx, recipe.SourceSpaceID, actor)
	if err != nil {
		return buildSource{}, err
	}
	if mount != nil {
		defer mount.Close()
		if !fs.ValidPath(recipe.SourcePath) || recipe.SourcePath == "." {
			return buildSource{}, ErrInvalidRequest
		}
		root, err := mount.OpenRoot(recipe.SourcePath)
		if err != nil {
			return buildSource{}, fmt.Errorf("%w: shared source directory unavailable", ErrInvalidRequest)
		}
		return buildSource{root.FS(), func() { _ = root.Close() }}, nil
	}
	spool, err := s.newSourceSpool()
	if err != nil {
		return buildSource{}, err
	}
	f := spool.file
	if err := s.sharedFiles.DownloadBuildSource(ctx, recipe.SourceSpaceID, recipe.SourcePath, actor, spool); err != nil {
		spool.close()
		return buildSource{}, err
	}
	if err := checkBuildArchiveDirectory(f, spool.size); err != nil {
		spool.close()
		return buildSource{}, err
	}
	reader, err := zip.NewReader(f, spool.size)
	if err != nil {
		spool.close()
		return buildSource{}, fmt.Errorf("%w: incomplete shared source archive", ErrInvalidRequest)
	}
	var total uint64
	for _, entry := range reader.File {
		name := strings.TrimSuffix(entry.Name, "/")
		mode := entry.Mode()
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00") || entry.Method != zip.Store ||
			(!mode.IsDir() && !mode.IsRegular()) || entry.UncompressedSize64 != entry.CompressedSize64 ||
			entry.UncompressedSize64 > uint64(spool.size)-total {
			spool.close()
			return buildSource{}, fmt.Errorf("%w: invalid shared source archive entry", ErrInvalidRequest)
		}
		total += entry.UncompressedSize64
	}
	return buildSource{reader, spool.close}, nil
}

func (s *Service) publishResult(ctx context.Context, b domain.Build, actor domain.Principal, destination, suffix string) error {
	name := filepath.Base(b.Recipe.OutputPath) + suffix
	dir := filepath.Join(s.artifactRoot, b.ID)
	if s.sharedFiles == nil {
		return s.publishBuildOutput(filepath.Join(dir, name), destination+suffix)
	}
	f, err := safefile.OpenRegular(dir, name)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	path := buildPublishPath(b.Recipe) + suffix
	if b.Recipe.Application != "" {
		current, err := s.sharedFiles.PlanBuildPublication(ctx, b.Recipe.OutputSpaceID, path, actor, b.Recipe.RuntimeNodeIDs)
		if err != nil {
			return err
		}
		if current != destination+suffix {
			return errors.New("shared application mount changed during the build")
		}
	}
	mount, err := s.sharedFiles.LocalBuildRoot(ctx, b.Recipe.OutputSpaceID, actor)
	if err != nil {
		return err
	}
	if mount != nil {
		defer mount.Close()
		return s.publishOpenFile(ctx, f, info, mount, path)
	}
	return s.sharedFiles.PublishBuildFile(ctx, b.Recipe.OutputSpaceID, path, actor, f, info.Mode().Perm()&0111 != 0)
}

// Our ZIP writer sends a single-disk archive without a comment. Bound the on-disk
// directory and its actual entry count before archive/zip allocates an index.
func checkBuildArchiveDirectory(f *os.File, size int64) error {
	invalid := fmt.Errorf("%w: invalid shared source ZIP directory or entry limit exceeded", ErrInvalidRequest)
	var end [22]byte
	if _, err := f.ReadAt(end[:], size-int64(len(end))); err != nil || string(end[:4]) != "PK\x05\x06" {
		return invalid
	}
	u16, u32 := binary.LittleEndian.Uint16, binary.LittleEndian.Uint32
	count := int(u16(end[10:]))
	length, start := int64(u32(end[12:])), int64(u32(end[16:]))
	if u32(end[4:]) != 0 || int(u16(end[8:])) != count || u16(end[20:]) != 0 || count > maxBuildSourceEntries ||
		length > maxBuildSourceDirectoryBytes || start+length+22 != size {
		return invalid
	}
	data := make([]byte, length)
	if _, err := f.ReadAt(data, start); err != nil {
		return invalid
	}
	for i := 0; i < count; i++ {
		if len(data) < 46 || string(data[:4]) != "PK\x01\x02" {
			return invalid
		}
		n := 46 + int(u16(data[28:])) + int(u16(data[30:])) + int(u16(data[32:]))
		if n > len(data) {
			return invalid
		}
		data = data[n:]
	}
	if len(data) != 0 {
		return invalid
	}
	return nil
}

func (s *Service) newSourceSpool() (*sourceSpool, error) {
	f, err := os.CreateTemp("", "xirang-build-source-")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, err
	}
	var disk unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &disk); err != nil {
		_ = f.Close()
		return nil, err
	}
	limit := min(maxSharedBuildStagingBytes, int64(disk.Bavail)*disk.Bsize/2)
	return &sourceSpool{file: f, reserved: &s.sharedSourceBytes, limit: limit}, nil
}
