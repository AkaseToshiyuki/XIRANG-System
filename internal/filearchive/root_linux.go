package filearchive

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"

	"github.com/xirang-grid/xirang/internal/safefile"
)

// WriteRoot traverses below a pinned directory. Symlinks and special files
// are omitted. The owner worker supplies its existing visibility predicate.
func WriteRoot(ctx context.Context, out io.Writer, root *os.Root, visible func(fs.FileInfo) bool) error {
	return writeRoot(ctx, out, root, visible, false)
}

// WriteBuildRoot rejects unsupported objects instead of silently omitting part
// of a build source tree.
func WriteBuildRoot(ctx context.Context, out io.Writer, root *os.Root, visible func(fs.FileInfo) bool) error {
	return writeRoot(ctx, out, root, visible, true)
}

func writeRoot(ctx context.Context, out io.Writer, root *os.Root, visible func(fs.FileInfo) bool, strict bool) error {
	list := func(path string, visit func(Entry) error) error {
		if path == "" {
			path = "."
		}
		dir, err := root.OpenRoot(path)
		if err != nil {
			return err
		}
		defer dir.Close()
		info, err := dir.Stat(".")
		if err != nil {
			return err
		}
		if visible != nil && !visible(info) {
			return fs.ErrPermission
		}
		f, err := dir.Open(".")
		if err != nil {
			return err
		}
		defer f.Close()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			batch, err := f.ReadDir(256)
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			for _, item := range batch {
				info, err := dir.Lstat(item.Name())
				if err != nil {
					return err
				}
				if !info.IsDir() && !info.Mode().IsRegular() {
					if strict {
						return errors.New("build source contains a symbolic link or special file")
					}
					continue
				}
				if visible != nil && !visible(info) {
					continue
				}
				if err := visit(Entry{Name: item.Name(), Directory: info.IsDir(), Modified: info.ModTime(), Mode: info.Mode()}); err != nil {
					return err
				}
			}
		}
		return nil
	}
	copyFile := func(path string, w io.Writer) error {
		f, info, err := safefile.OpenSharedRegular(root, path)
		if err != nil {
			return err
		}
		defer f.Close()
		if visible != nil && !visible(info) {
			return fs.ErrPermission
		}
		_, err = io.CopyN(w, f, info.Size())
		if err == io.EOF {
			// A shrinking source is a failed archive, not the end of the pipe.
			return io.ErrUnexpectedEOF
		}
		return err
	}
	return Write(ctx, out, list, copyFile)
}
