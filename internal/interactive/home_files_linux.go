package interactive

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/filearchive"
	"github.com/xirang-grid/xirang/internal/runtimeguard"
	"github.com/xirang-grid/xirang/internal/safefile"
	"golang.org/x/sys/unix"
)

const fileChunk = 24 << 10

// Leave room for the base64 data and both JSON envelopes in a 64 KiB request.
const maxWriteChunk = 45 << 10

type fileRequest struct {
	Op   string `json:"op"`
	Path string `json:"path"`
	To   string `json:"to"`
	Data []byte `json:"data"`
	Size int64  `json:"size"`
}
type homeEntry struct {
	Name      string    `json:"name"`
	Directory bool      `json:"directory"`
	Size      int64     `json:"sizeBytes"`
	Modified  time.Time `json:"modifiedAt"`
	Protected bool      `json:"protected,omitempty"`
}
type fileResponse struct {
	Entries       []homeEntry `json:"entries,omitempty"`
	Data          []byte      `json:"data,omitempty"`
	Done          bool        `json:"done,omitempty"`
	Writable      bool        `json:"writable,omitempty"`
	MaxWriteBytes int         `json:"maxWriteBytes,omitempty"`
	Error         string      `json:"error,omitempty"`
}
type homeFiles struct {
	home             *os.Root
	view             string
	stopArchive      context.CancelFunc
	download         io.ReadCloser
	stream           *os.File
	uploadBuffer     *bufio.Writer
	directory        *os.Root
	listing          string
	uploadParent     *os.Root
	temporary, final string
	remaining        int64
}

func RunHomeFiles(owner string) error {
	if os.Geteuid() == 0 || os.Getppid() != 1 || !domain.ValidInteractiveID(owner) {
		return ErrInvalid
	}
	if err := runtimeguard.ProtectQuotaMetadata(); err != nil {
		return err
	}
	home, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer home.Close()
	w := homeFiles{home: home, view: filepath.Join(DefaultStateDirectory, "shares", owner)}
	defer w.reset()
	input := bufio.NewScanner(os.Stdin)
	input.Buffer(make([]byte, 4096), MaxFrameBytes)
	out := json.NewEncoder(os.Stdout)
	for input.Scan() {
		var req fileRequest
		if json.Unmarshal(input.Bytes(), &req) != nil {
			return ErrInvalid
		}
		result, err := w.do(req)
		if err != nil {
			w.reset()
			var pathErr *os.PathError
			if errors.As(err, &pathErr) {
				err = pathErr.Err
			}
			result = fileResponse{Error: err.Error()}
		}
		if err := out.Encode(result); err != nil {
			return err
		}
	}
	return input.Err()
}

func (w *homeFiles) reset() {
	w.uploadBuffer = nil
	if w.stopArchive != nil {
		w.stopArchive()
		w.stopArchive = nil
	}
	if w.download != nil {
		w.download.Close()
		w.download = nil
	}
	if w.stream != nil {
		w.stream.Close()
		w.stream = nil
	}
	if w.directory != nil {
		w.directory.Close()
		w.directory = nil
	}
	if w.uploadParent != nil {
		if w.temporary != "" {
			_ = w.uploadParent.Remove(w.temporary)
		}
		w.uploadParent.Close()
		w.uploadParent = nil
	}
	w.listing = ""
}

// An absolute symlink may leave the home only through this owner's protected
// share view. All subsequent lookups are anchored in the selected directory.
func (w *homeFiles) share(name string) string {
	target, err := w.home.Readlink(name)
	if err != nil {
		return ""
	}
	if target == w.view && name == "Shared" {
		return target
	}
	if filepath.Dir(target) == w.view && domain.ValidInteractiveID(filepath.Base(target)) {
		return target
	}
	return ""
}

func (w *homeFiles) resolve(path string) (*os.Root, string, error) {
	if path == "" {
		r, e := w.home.OpenRoot(".")
		return r, ".", e
	}
	if !fs.ValidPath(path) || path == "." || len(path) > 4096 || strings.ContainsRune(path, 0) {
		return nil, "", ErrInvalid
	}
	first, rest, _ := strings.Cut(path, "/")
	if target := w.share(first); target != "" {
		if target == w.view && rest != "" {
			var id string
			id, rest, _ = strings.Cut(rest, "/")
			if !domain.ValidInteractiveID(id) {
				return nil, "", ErrInvalid
			}
			target = filepath.Join(target, id)
		}
		r, e := os.OpenRoot(target)
		if rest == "" {
			rest = "."
		}
		return r, rest, e
	}
	r, e := w.home.OpenRoot(".")
	return r, path, e
}

func (w *homeFiles) parent(path string) (*os.Root, string, error) {
	r, n, e := w.resolve(path)
	if e != nil {
		return nil, "", e
	}
	defer r.Close()
	if n == "." {
		return nil, "", fs.ErrPermission
	}
	parent, e := r.OpenRoot(filepath.Dir(n))
	return parent, filepath.Base(n), e
}

func renameNew(src *os.Root, old string, dst *os.Root, name string) error {
	a, e := src.Open(".")
	if e != nil {
		return e
	}
	defer a.Close()
	b, e := dst.Open(".")
	if e != nil {
		return e
	}
	defer b.Close()
	return safefile.RenameNewAt(int(a.Fd()), old, int(b.Fd()), name)
}

func (w *homeFiles) do(q fileRequest) (fileResponse, error) {
	var result fileResponse
	switch q.Op {
	case "list":
		w.reset()
		r, n, e := w.resolve(q.Path)
		if e != nil {
			return result, e
		}
		defer r.Close()
		w.directory, e = r.OpenRoot(n)
		if e != nil {
			return result, e
		}
		w.stream, e = w.directory.Open(".")
		if e != nil {
			return result, e
		}
		w.listing = q.Path
		fallthrough
	case "next":
		if w.directory == nil || w.stream == nil {
			return result, ErrInvalid
		}
		return w.listPage()
	case "open", "archive":
		w.reset()
		r, n, e := w.resolve(q.Path)
		if e != nil {
			return result, e
		}
		defer r.Close()
		if q.Op == "archive" {
			if q.Path == "" {
				return result, ErrInvalid
			}
			dir, err := r.OpenRoot(n)
			if err != nil {
				return result, err
			}
			reader, writer := io.Pipe()
			ctx, cancel := context.WithCancel(context.Background())
			w.stopArchive = cancel
			w.download = reader
			go func() {
				defer dir.Close()
				buf := bufio.NewWriterSize(writer, MaxDownloadChunk)
				err := filearchive.WriteRoot(ctx, buf, dir, nil)
				if err == nil {
					err = buf.Flush()
				}
				writer.CloseWithError(err)
			}()
		} else {
			f, _, err := safefile.OpenSharedRegular(r, n)
			if err != nil {
				return result, err
			}
			w.download = f
		}
		fallthrough
	case "read":
		if w.download == nil {
			return result, ErrInvalid
		}
		size := q.Size
		if size == 0 {
			size = fileChunk
		}
		if size < 1 || size > MaxDownloadChunk {
			return result, ErrInvalid
		}
		buf := make([]byte, size)
		n, e := w.download.Read(buf)
		if e != nil && e != io.EOF {
			return result, e
		}
		result.Data = buf[:n]
		result.Done = e == io.EOF
		if result.Done {
			w.reset()
		}
	case "upload":
		w.reset()
		if q.Size < 0 {
			return result, ErrInvalid
		}
		p, n, e := w.parent(q.Path)
		if e != nil {
			return result, e
		}
		w.uploadParent, w.final, w.temporary, w.remaining = p, n, ".xirang-upload-"+rand.Text(), q.Size
		w.stream, e = p.OpenFile(w.temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
		if e == nil {
			result.MaxWriteBytes = maxWriteChunk
			if q.Size > maxWriteChunk {
				w.uploadBuffer = bufio.NewWriterSize(w.stream, int(min(q.Size, 256<<10)))
			}
		}
		if e != nil {
			w.temporary = ""
			w.reset()
		}
		return result, e
	case "write":
		if w.uploadParent == nil || w.stream == nil || len(q.Data) > maxWriteChunk || int64(len(q.Data)) > w.remaining {
			return result, ErrInvalid
		}
		var out io.Writer = w.stream
		if w.uploadBuffer != nil {
			out = w.uploadBuffer
		}
		n, e := out.Write(q.Data)
		w.remaining -= int64(n)
		return result, e
	case "commit":
		if w.uploadParent == nil || w.stream == nil || w.remaining != 0 {
			return result, ErrInvalid
		}
		if w.uploadBuffer != nil {
			if err := w.uploadBuffer.Flush(); err != nil {
				return result, err
			}
			w.uploadBuffer = nil
		}
		if e := w.stream.Close(); e != nil {
			return result, e
		}
		w.stream = nil
		e := renameNew(w.uploadParent, w.temporary, w.uploadParent, w.final)
		if e == nil {
			w.temporary = ""
		}
		w.reset()
		return result, e
	case "abort":
		w.reset()
	case "mkdir", "delete", "move", "copy":
		w.reset()
		p, n, e := w.parent(q.Path)
		if e != nil {
			return result, e
		}
		defer p.Close()
		if q.Op == "mkdir" {
			return result, p.Mkdir(n, 0777)
		}
		if q.Op == "delete" {
			return result, p.RemoveAll(n)
		}
		dst, name, e := w.parent(q.To)
		if e != nil {
			return result, e
		}
		defer dst.Close()
		if q.Op == "move" {
			e = renameNew(p, n, dst, name)
			if errors.Is(e, unix.EXDEV) {
				return result, errors.New("cross_device_move")
			}
			return result, e
		}
		return result, copyHomeEntry(p, n, dst, name)
	default:
		return result, ErrInvalid
	}
	return result, nil
}

func copyHomeEntry(src *os.Root, name string, dst *os.Root, target string) error {
	// Stage the entire copy; a conflict or a full filesystem never publishes
	// partial data or overwrites the destination.
	tmp := ".xirang-copy-" + rand.Text()
	if err := dst.Mkdir(tmp, 0700); err != nil {
		return err
	}
	defer dst.RemoveAll(tmp)
	stage, err := dst.OpenRoot(tmp)
	if err != nil {
		return err
	}
	defer stage.Close()
	guard, err := stage.Stat(".")
	if err != nil {
		return err
	}
	if err = copyTree(src, name, stage, "item", guard, 0); err != nil {
		return err
	}
	return renameNew(stage, "item", dst, target)
}

func copyTree(src *os.Root, name string, dst *os.Root, target string, guard fs.FileInfo, depth int) error {
	info, err := src.Lstat(name)
	if err != nil {
		return err
	}
	if os.SameFile(info, guard) || depth > 128 {
		return fmt.Errorf("cannot copy a folder into itself or exceed the filesystem depth limit")
	}
	if info.Mode().IsRegular() {
		f, _, e := safefile.OpenSharedRegular(src, name)
		if e != nil {
			return e
		}
		defer f.Close()
		// New entries inherit the destination ACL, including public reads in
		// Build. Keep the executable bits of programs and scripts.
		out, e := dst.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666|info.Mode().Perm()&0111)
		if e != nil {
			return e
		}
		_, e = io.Copy(out, f)
		return errors.Join(e, out.Close())
	}
	if !info.IsDir() {
		return errors.New("copy supports regular files and directories")
	}
	sub, err := src.OpenRoot(name)
	if err != nil {
		return err
	}
	defer sub.Close()
	if err = dst.Mkdir(target, 0777); err != nil {
		return err
	}
	to, err := dst.OpenRoot(target)
	if err != nil {
		return err
	}
	defer to.Close()
	f, err := sub.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		entries, e := f.ReadDir(64)
		for _, entry := range entries {
			if err := copyTree(sub, entry.Name(), to, entry.Name(), guard, depth+1); err != nil {
				return err
			}
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
	}
	return nil
}

// Read several batches per browser round trip. A filename byte can consume six
// JSON bytes. Even the final eight NAME_MAX entries fit inside a 64 KiB frame.
func (w *homeFiles) listPage() (fileResponse, error) {
	result := fileResponse{Writable: unix.Faccessat(int(w.stream.Fd()), ".", unix.W_OK, unix.AT_EACCESS) == nil}
	budget := MaxFrameBytes / 2
	for read := 0; read < 128 && budget > 0; read += 8 {
		entries, e := w.stream.ReadDir(8)
		if e != nil && !errors.Is(e, io.EOF) {
			return result, e
		}
		for _, entry := range entries {
			budget -= 160 + 6*len(entry.Name())
			info, e := entry.Info()
			if errors.Is(e, fs.ErrNotExist) {
				continue
			}
			if e != nil {
				return result, e
			}
			protected := false
			dir := info.IsDir()
			if info.Mode()&os.ModeSymlink != 0 {
				if w.listing == "" && w.share(entry.Name()) != "" || w.listing == "Shared" && w.share("Shared") == w.view {
					protected = true
					root, n, e := w.resolve(filepath.Join(w.listing, entry.Name()))
					if e == nil {
						stat, e := root.Stat(n)
						root.Close()
						dir = e == nil && stat.IsDir()
					}
				} else if stat, e := w.directory.Stat(entry.Name()); e == nil {
					dir = stat.IsDir()
				}
			}
			result.Entries = append(result.Entries, homeEntry{entry.Name(), dir, info.Size(), info.ModTime(), protected})
		}
		if len(entries) < 8 {
			result.Done = true
			w.reset()
			break
		}
	}
	return result, nil
}
