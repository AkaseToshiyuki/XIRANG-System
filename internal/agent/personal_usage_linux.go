package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

// Only the storage source has the root-owned guards. Read each private data
// tree once, irrespective of how many clients have the volume mounted.
func writePersonalUsage(root *os.File, out io.Writer) error {
	entries, err := root.ReadDir(-1)
	if err != nil {
		return err
	}
	owners := make(map[string]*uint64)
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || id == "Build" || !domain.ValidInteractiveID(id) {
			continue
		}
		owners[id] = nil
		path := filepath.Join(id, "data")
		fd, err := unix.Openat2(int(root.Fd()), path, &unix.OpenHow{
			Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
			Resolve: sharedPathResolveFlags | unix.RESOLVE_NO_XDEV,
		})
		if err != nil {
			continue
		}
		dir := os.NewFile(uintptr(fd), path)
		used, err := directoryFileBytes(context.Background(), dir, "")
		dir.Close()
		if err == nil {
			owners[id] = &used
		}
	}
	return json.NewEncoder(out).Encode(map[string]any{"owners": owners})
}

// Resolve children against an open directory descriptor. A terminal can rename
// entries during sampling; this walk never follows a replaced directory symlink.
func directoryFileBytes(ctx context.Context, dir *os.File, excluded string) (uint64, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &stat); err != nil {
		return 0, err
	}
	var used uint64
	err := sumDirectoryFiles(ctx, dir, uint64(stat.Dev), make(map[uint64]bool), &used, excluded)
	return used, err
}

func sumDirectoryFiles(ctx context.Context, dir *os.File, dev uint64, links map[uint64]bool, used *uint64, excluded string) error {
	parent := int(dir.Fd())
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := dir.Readdirnames(256)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			if name == excluded {
				continue
			}
			var st unix.Stat_t
			if err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				return err
			}
			if uint64(st.Dev) != dev {
				continue
			}
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFDIR:
				fd, err := unix.Openat2(parent, name, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_SYMLINKS})
				if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOENT) {
					continue
				}
				if err != nil {
					return err
				}
				child := os.NewFile(uintptr(fd), name)
				err = sumDirectoryFiles(ctx, child, dev, links, used, "")
				child.Close()
				if err != nil {
					return err
				}
			case unix.S_IFREG:
				if st.Nlink > 1 {
					if links[st.Ino] {
						continue
					}
					links[st.Ino] = true
				}
				if st.Size < 0 || math.MaxUint64-*used < uint64(st.Size) {
					return errors.New("directory file size overflow")
				}
				*used += uint64(st.Size)
			}
		}
	}
}
