// Package filearchive writes folder downloads without staging a second copy on disk.
package filearchive

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"
)

// Entry describes one visible child of the requested directory.
type Entry struct {
	Name      string
	Directory bool
	Modified  time.Time
	Mode      fs.FileMode
}

// Write stores directory contents with relative names. Only publish a ZIP
// central directory after every source read and downstream write succeeds.
func Write(ctx context.Context, out io.Writer, list func(string, func(Entry) error) error, copyFile func(string, io.Writer) error) error {
	z := zip.NewWriter(out)
	var count, nameBytes int
	var walk func(string, int) error
	walk = func(dir string, depth int) error {
		if depth > 256 {
			return errors.New("folder nesting exceeds archive limit")
		}
		return list(dir, func(item Entry) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !fs.ValidPath(item.Name) || item.Name == "." || strings.ContainsAny(item.Name, "/\\:\x00") {
				return errors.New("folder contains a name that is unsafe in a ZIP archive")
			}
			name := path.Join(dir, item.Name)
			count++
			nameBytes += len(name)
			if count > 1000000 || nameBytes > 64<<20 {
				return errors.New("folder exceeds ZIP entry limit")
			}
			h := zip.FileHeader{Name: name, Method: zip.Store, Modified: item.Modified}
			h.SetMode(item.Mode.Perm())
			if item.Directory {
				h.Name += "/"
				h.SetMode(fs.ModeDir | item.Mode.Perm())
			}
			w, err := z.CreateHeader(&h)
			if err != nil {
				return err
			}
			if item.Directory {
				return walk(name, depth+1)
			}
			return copyFile(name, w)
		})
	}
	if err := walk("", 0); err != nil {
		return err
	}
	return z.Close()
}
