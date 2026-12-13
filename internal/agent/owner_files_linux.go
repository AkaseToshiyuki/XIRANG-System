package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/filearchive"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
	"github.com/xirang-grid/xirang/internal/safefile"
	"golang.org/x/sys/unix"
)

// The admin browser lists provisioned directories, including retained data for
// retired owners. The protected volume root supplies the immutable owner IDs.
func listOwnerGuards(space, generation, onlyOwner string, output io.Writer) error {
	if err := ownerstorage.VerifyMount(domain.OwnerVolume{SpaceID: space, Generation: generation, Source: true}); err != nil {
		return err
	}
	base := ownerstorage.MountPath(space)
	ids := []string{}
	if onlyOwner == "" {
		entries, err := os.ReadDir(base)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() && domain.ValidInteractiveID(entry.Name()) {
				ids = append(ids, entry.Name())
			}
		}
	} else {
		if !domain.ValidInteractiveID(onlyOwner) {
			return errors.New("invalid owner")
		}
		for _, name := range []string{onlyOwner, "Build"} {
			info, err := os.Lstat(filepath.Join(base, name))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if info.IsDir() {
				ids = append(ids, name)
			}
		}
	}
	public := filepath.Join(base, ownerstorage.PublicDirectory)
	info, err := os.Lstat(public)
	if err == nil {
		if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Sys().(*syscall.Stat_t).Gid != domain.BuildWriterGID {
			return errors.New("unmanaged public directory")
		}
		entries, err := os.ReadDir(public)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() && ownerstorage.ValidPublicFolder(entry.Name()) {
				ids = append(ids, "/+"+entry.Name())
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return json.NewEncoder(output).Encode(ids)
}

// All native file operations execute with the authenticated owner's real UID,
// including creation of temporary uploads. The kernel charges the same quota
// for these writes as for the owner's terminal.
func launchOwnerFile(arguments []string) error {
	if len(arguments) == 13 && arguments[0] == "file-write" && arguments[4] == "copy-owner" {
		src := []string{"file-read", arguments[1], arguments[2], arguments[5], "descriptor", arguments[6], arguments[10], arguments[7], arguments[8]}
		dst := append([]string{"file-write", arguments[1], arguments[2], arguments[3], strconv.FormatUint(64<<30, 10), "create"}, arguments[9:]...)
		return copyOwnerDescriptor(src, dst)
	}
	cmd, err := ownerCommand(arguments)
	if err != nil {
		return err
	}
	return cmd.Run()
}

func ownerCommand(arguments []string) (*exec.Cmd, error) {
	if len(arguments) < 8 {
		return nil, errors.New("incomplete owner file request")
	}
	tail := arguments[len(arguments)-4:]
	generation, owner := tail[1], tail[2]
	uid64, err := strconv.ParseUint(tail[3], 10, 32)
	uid := uint32(uid64)
	if err != nil || uid <= domain.ComputeGID || uid > domain.MaxComputeUID || !domain.ValidInteractiveID(owner) {
		return nil, errors.New("invalid owner file identity")
	}
	public := tail[0] == "public-read" || tail[0] == "public-write"
	common := public || tail[0] == "build-read" || tail[0] == "build-write"
	volume := domain.OwnerVolume{SpaceID: arguments[1], Generation: generation, Source: true}
	buildVolume := volume.SpaceID == domain.BuildSpaceID
	if buildVolume {
		if generation != "_" || !common || public {
			return nil, errors.New("invalid shared Build file request")
		}
		if err := verifyBuildSource(volume.SpaceID, arguments[2]); err != nil {
			return nil, err
		}
	} else if err := ownerstorage.VerifyMount(volume); err != nil {
		return nil, err
	}
	dir := ownerstorage.DataPath(volume.SpaceID, owner)
	groups := []uint32{}
	if common {
		dir = filepath.Join(ownerstorage.MountPath(volume.SpaceID), "Build")
		if buildVolume {
			dir = arguments[2]
		} else if public {
			dir = filepath.Join(ownerstorage.MountPath(volume.SpaceID), ownerstorage.PublicDirectory)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Sys().(*syscall.Stat_t).Gid != domain.BuildWriterGID {
			return nil, errors.New("unmanaged Build directory")
		}
		if strings.HasSuffix(tail[0], "-write") {
			groups = append(groups, domain.BuildWriterGID)
		} else if arguments[0] != "file-list" && arguments[0] != "file-read" {
			return nil, errors.New("the Build directory is read-only for this identity")
		}
	} else if err := verifyOwnerGuard(dir, uid); err != nil {
		return nil, err
	}
	// A fresh executable drops capabilities and supplementary groups before
	// opening the data tree. The verified guard is controlled by root.
	args := append([]string{"__owner-file", arguments[0]}, arguments[3:len(arguments)-4]...)
	if common {
		args = append(args[:1:1], append([]string{"build"}, args[1:]...)...)
	}
	cmd := exec.Command("/proc/self/exe", args...)
	cmd.Dir = dir
	cmd.Env = []string{"LANG=C"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: domain.ComputeGID, Groups: groups}}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd, nil
}

// Open the source as its actual reader, then give the destination writer only
// the opened read-only descriptor. Both workers retain their normal quota and ACL checks.
func copyOwnerDescriptor(source, destination []string) error {
	switch source[5] {
	case "owner", "build-read", "build-write", "public-read", "public-write":
	// The authenticated reader keeps its groups. Its operation is always file-read.
	default:
		return os.ErrPermission
	}
	reader, err := ownerCommand(source)
	if err != nil {
		return err
	}
	writer, err := ownerCommand(destination)
	if err != nil {
		return err
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(pair[0])
	sender := os.NewFile(uintptr(pair[1]), "source-descriptor")
	reader.Stdout = sender
	err = reader.Run()
	sender.Close()
	if err != nil {
		return err
	}
	var payload [1]byte
	control := make([]byte, unix.CmsgSpace(4))
	n, oob, _, _, err := unix.Recvmsg(pair[0], payload[:], control, unix.MSG_CMSG_CLOEXEC)
	if err != nil {
		return err
	}
	messages, err := unix.ParseSocketControlMessage(control[:oob])
	if err != nil || n != 1 || len(messages) != 1 {
		return errors.New("missing copy source descriptor")
	}
	fds, err := unix.ParseUnixRights(&messages[0])
	if err != nil {
		return err
	}
	if len(fds) != 1 {
		for _, fd := range fds {
			unix.Close(fd)
		}
		return errors.New("invalid copy source descriptor")
	}
	file := os.NewFile(uintptr(fds[0]), "copy-source")
	defer file.Close()
	writer.Stdin = file
	return writer.Run()
}

func verifyOwnerGuard(data string, uid uint32) error {
	parent, err := os.Open(filepath.Dir(data))
	if err != nil {
		return err
	}
	defer parent.Close()
	info, err := parent.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 {
		return errors.New("unexpected owner guard")
	}
	acl, err := readSharedACL(int(parent.Fd()))
	if err != nil {
		return err
	}
	if string(acl) != string(ownerGuardACL(uid)) {
		return errors.New("owner guard permissions differ")
	}
	info, err = os.Lstat(data)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uid || info.Sys().(*syscall.Stat_t).Gid != domain.ComputeGID {
		return errors.New("incorrect owner data directory identity")
	}
	return nil
}

func ownerGuardACL(uid uint32) []byte {
	return encodeSharedACL([]sharedACLEntry{{aclUserObject, 7, aclNoID}, {aclUser, 1, uid}, {aclGroupObject, 0, aclNoID}, {aclMask, 1, aclNoID}, {aclOther, 0, aclNoID}})
}

func RunOwnerFile(args []string) error {
	uid := uint32(os.Geteuid())
	if uid <= domain.ComputeGID || uid > domain.MaxComputeUID || os.Getuid() != os.Geteuid() || os.Getgid() != int(domain.ComputeGID) || os.Getegid() != os.Getgid() || len(args) < 2 {
		return errors.New("owner file worker requires its assigned Unix identity")
	}
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var caps [2]unix.CapUserData
	if err := unix.Capget(&header, &caps[0]); err != nil {
		return err
	}
	if caps != [2]unix.CapUserData{} {
		return errors.New("owner file worker retained capabilities")
	}
	return ownerFile(args, os.Stdin, os.Stdout)
}

func ownerFile(args []string, input io.Reader, output io.Writer) error {
	common := len(args) >= 3 && args[0] == "build"
	dirMode, fileMode := os.FileMode(0700), os.FileMode(0600)
	if common {
		args = args[1:]
		dirMode, fileMode = 0775, 0664
	}
	if len(args) == 4 && args[0] == "file-write" && args[2] == "copy-from" {
		args = []string{"file-copy", args[3], args[1]}
	}
	name, err := decodeRelativePath(args[1])
	if err != nil {
		return err
	}
	archive := len(args) == 3 && args[0] == "file-read" && (args[2] == "zip" || args[2] == "build-zip")
	if name == "" && args[0] != "file-list" && !archive {
		return errors.New("operation requires a path inside the owner directory")
	}
	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer root.Close()
	switch args[0] {
	case "file-list":
		pages := len(args) == 3 && args[2] == "pages"
		if len(args) != 2 && !pages {
			return errors.New("invalid list")
		}
		f, err := openSharedDirectory(".", name)
		if err != nil {
			return err
		}
		defer f.Close()
		encoder := json.NewEncoder(output)
		size := -1
		if pages {
			size = 128
		}
		for {
			items, err := f.ReadDir(size)
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			files := make([]domain.SharedFile, 0, len(items))
			for _, e := range items {
				info, err := e.Info()
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				if (!info.IsDir() && !info.Mode().IsRegular()) || !common && info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
					continue
				}
				files = append(files, domain.SharedFile{Path: filepath.Join(name, e.Name()), Name: e.Name(), Directory: info.IsDir(), SizeBytes: uint64(info.Size()), ModifiedAt: info.ModTime().UTC()})
			}
			if err := encoder.Encode(files); err != nil {
				return err
			}
			if !pages {
				return nil
			}
		}
	case "file-read":
		if archive {
			if name == "" {
				name = "."
			}
			dir, err := root.OpenRoot(name)
			if err != nil {
				return err
			}
			defer dir.Close()
			writeArchive := filearchive.WriteRoot
			if args[2] == "build-zip" {
				writeArchive = filearchive.WriteBuildRoot
			}
			return writeArchive(context.Background(), output, dir, func(info os.FileInfo) bool {
				return common || info.Sys().(*syscall.Stat_t).Uid == uint32(os.Getuid())
			})
		}
		descriptor := len(args) == 3 && args[2] == "descriptor"
		if len(args) != 2 && !descriptor {
			return errors.New("invalid read")
		}
		f, info, err := safefile.OpenSharedRegular(root, name)
		if err != nil {
			return err
		}
		defer f.Close()
		if !common && info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			return errors.New("file has unexpected type or owner")
		}
		if descriptor {
			before, err := root.Lstat(name)
			if err != nil {
				return err
			}
			if !os.SameFile(info, before) {
				return errors.New("copy source changed")
			}
			return unix.Sendmsg(1, []byte{1}, unix.UnixRights(int(f.Fd())), nil, 0)
		}
		_, err = io.Copy(output, f)
		return err
	case "file-copy":
		if len(args) != 3 {
			return errors.New("invalid copy")
		}
		dest, err := decodeRelativePath(args[2])
		if err != nil || dest == "" {
			return errors.New("invalid copy destination")
		}
		entry, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if !entry.Mode().IsRegular() {
			return errors.New("copy requires a regular file")
		}
		f, info, err := safefile.OpenSharedRegular(root, name)
		if err != nil {
			return err
		}
		defer f.Close()
		if !os.SameFile(entry, info) {
			return errors.New("copy source changed")
		}
		if !common && info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			return os.ErrPermission
		}
		write := []string{"file-write", args[2], strconv.FormatInt(64<<30, 10), "create"}
		if common {
			write = append([]string{"build"}, write...)
		}
		return ownerFile(write, f, io.Discard)
	case "file-mkdir":
		if len(args) == 3 && args[2] == "exclusive" {
			parent, leaf, err := openSharedParent(".", name, false)
			if err != nil {
				return err
			}
			defer unix.Close(parent)
			return unix.Mkdirat(parent, leaf, uint32(dirMode.Perm()))
		}
		if len(args) != 2 {
			return errors.New("invalid directory request")
		}
		return root.MkdirAll(name, dirMode)
	case "file-delete":
		if len(args) != 2 {
			return errors.New("invalid delete")
		}
		return root.RemoveAll(name)
	case "file-rename":
		if len(args) != 3 {
			return errors.New("invalid rename")
		}
		dest, err := decodeRelativePath(args[2])
		if err != nil || dest == "" {
			return errors.New("invalid destination")
		}
		oldFD, oldLeaf, err := openSharedParent(".", name, false)
		if err != nil {
			return err
		}
		defer unix.Close(oldFD)
		newFD, newLeaf, err := openSharedParent(".", dest, false)
		if err != nil {
			return err
		}
		defer unix.Close(newFD)
		return safefile.RenameNewAt(oldFD, oldLeaf, newFD, newLeaf)
	case "file-write":
		exclusive := len(args) == 4 && args[3] == "create"
		executable := len(args) == 4 && args[3] == "executable"
		if executable {
			fileMode |= (fileMode & 0444) >> 2
		}
		if len(args) != 3 && !exclusive && !executable {
			return errors.New("invalid upload")
		}
		maximum, err := strconv.ParseInt(args[2], 10, 64)
		if err != nil || maximum < 1 || maximum > 64<<30 {
			return errors.New("invalid upload limit")
		}
		dir := filepath.Dir(name)
		parent, err := root.OpenRoot(dir)
		if errors.Is(err, os.ErrNotExist) {
			if err := root.MkdirAll(dir, dirMode); err != nil {
				return err
			}
			parent, err = root.OpenRoot(dir)
		}
		if err != nil {
			return err
		}
		defer parent.Close()
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		tmp := ".xirang-upload-" + hex.EncodeToString(nonce[:])
		f, err := parent.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
		if err != nil {
			return err
		}
		defer func() {
			if tmp != "" {
				_ = parent.Remove(tmp)
			}
		}()
		written, err := io.Copy(f, io.LimitReader(input, maximum+1))
		if err == nil && executable {
			err = f.Chmod(fileMode)
		}
		if err == nil && written > maximum {
			err = errors.New("upload exceeds its size limit")
		}
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if exclusive {
			dir, err := parent.Open(".")
			if err != nil {
				return err
			}
			defer dir.Close()
			if err := safefile.RenameNewAt(int(dir.Fd()), tmp, int(dir.Fd()), filepath.Base(name)); err != nil {
				return err
			}
		} else if err := parent.Rename(tmp, filepath.Base(name)); err != nil {
			return err
		}
		tmp = ""
		return nil
	default:
		return errors.New("unsupported owner file operation")
	}
}
