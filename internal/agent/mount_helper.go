package agent

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
	"github.com/xirang-grid/xirang/internal/safefile"
	"golang.org/x/sys/unix"
)

// RunMountHelper performs the narrow root operations used by the controller's
// shared-space manager. It accepts only absolute, shell-free paths.
func RunMountHelper(arguments []string) error {
	if os.Geteuid() != 0 {
		return errors.New("mount-helper must run as root")
	}
	if len(arguments) < 3 || !safeMountID(arguments[1]) {
		return errors.New("usage: mount-helper <action> <id> [arguments]")
	}
	action, id := arguments[0], arguments[1]
	if id == domain.BuildSpaceID && strings.HasPrefix(action, "file-") {
		if len(arguments) < 8 {
			return errors.New("shared Build files require an attributed file worker")
		}
		mode := arguments[len(arguments)-4]
		if mode != "build-read" && mode != "build-write" {
			return errors.New("invalid worker for the shared Build volume")
		}
		return launchOwnerFile(arguments)
	}
	if action == "stats" || action == "quota-set" || strings.HasPrefix(action, "file-") {
		if err := requireExportedSharedRoot(id, arguments[2]); err != nil {
			return err
		}
	}
	if action == "file-list" && len(arguments) == 6 && arguments[3] == "visible" {
		return listOwnerGuards(id, arguments[4], arguments[5], os.Stdout)
	}
	if action == "file-list" && len(arguments) == 5 && arguments[3] == "owners" {
		return listOwnerGuards(id, arguments[4], "", os.Stdout)
	}
	if strings.HasPrefix(action, "file-") && len(arguments) >= 8 {
		switch arguments[len(arguments)-4] {
		case "owner", "build-read", "build-write", "public-read", "public-write":
			return launchOwnerFile(arguments)
		}
	}
	if strings.HasPrefix(action, "file-") {
		// ext4 exempts CAP_SYS_RESOURCE holders from hard limits. Keep file
		// access privileges but remove this exemption on the executing thread.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := dropFileQuotaBypass(); err != nil {
			return err
		}
	}
	switch action {
	case "build-export-clients":
		return syncBuildExportClients(id, arguments[2], arguments[3:])
	case "owner-export-clients":
		if id == domain.BuildSpaceID {
			return errors.New("shared Build requires a managed Build export")
		}
		return syncOwnerExportClients(id, arguments[2], arguments[3:])
	case "repath", "recover-mount":
		return repathSharedMount(arguments)
	case "quota-set":
		if len(arguments) != 4 && (len(arguments) != 6 || arguments[4] != "owner-local" || id == domain.BuildSpaceID) {
			return errors.New("quota-set requires id, source path, and capacity in bytes")
		}
		limit, err := strconv.ParseUint(arguments[3], 10, 64)
		if err != nil {
			return err
		}
		var ownerRoot *os.File
		if len(arguments) == 6 {
			ownerRoot, err = openSharedOwnerQuotaRoot(id, arguments[2], arguments[5])
			if err != nil {
				return err
			}
			defer ownerRoot.Close()
		}
		return applySharedQuota(id, arguments[2], limit, ownerRoot)
	case "policy-authorize":
		if len(arguments) != 3 || !safeMountPath(arguments[2]) {
			return errors.New("policy-authorize requires id and a safe absolute path")
		}
		return updateSystemdSharedPathPolicy(id, arguments[2], true)
	case "policy-revoke":
		if len(arguments) != 3 || !safeMountPath(arguments[2]) {
			return errors.New("policy-revoke requires id and a safe absolute path")
		}
		return updateSystemdSharedPathPolicy(id, arguments[2], false)
	case "stats":
		if id == domain.BuildSpaceID && len(arguments) != 3 {
			return errors.New("shared Build statistics require its registered source path")
		}
		if len(arguments) == 5 && arguments[3] == "personal-usage" {
			root, err := openSharedOwnerQuotaRoot(id, arguments[2], arguments[4])
			if err != nil {
				return err
			}
			defer root.Close()
			return writePersonalUsage(root, os.Stdout)
		}
		if len(arguments) == 5 && arguments[3] == "directory-usage" {
			root, err := openSharedOwnerQuotaRoot(id, arguments[2], arguments[4])
			if err != nil {
				return err
			}
			defer root.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			used, err := ownerDirectoryBytes(ctx, id, root)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]uint64{"usedBytes": used})
		}
		attach := len(arguments) == 6 && arguments[3] == "owner-attach"
		native := attach || len(arguments) == 5 && (arguments[3] == "owner" || arguments[3] == "owner-local")
		var ownerRoot *os.File
		if native {
			root, err := openSharedOwnerQuotaRoot(id, arguments[2], arguments[4])
			if err != nil {
				return err
			}
			defer root.Close()
			if attach {
				volume := domain.OwnerVolume{SpaceID: id, Generation: arguments[4], Source: true, LegacySourcePath: arguments[2]}
				if err := verifyPreparedOwnerAttachment(root, volume, arguments[5]); err != nil {
					return err
				}
			}
			if err := verifyOwnerExport(ownerstorage.MountPath(id)); err != nil && !(arguments[3] != "owner" && errors.Is(err, os.ErrNotExist)) {
				return err
			}
			ownerRoot = root
		}
		if !native && len(arguments) != 3 || !safeMountPath(arguments[2]) {
			return errors.New("stats requires a safe absolute source path")
		}
		return writeSharedCapacity(os.Stdout, id, arguments[2], ownerRoot)
	case "prepare", "export":
		if id == domain.BuildSpaceID {
			return errors.New("shared Build cannot use a legacy all-squash export")
		}
		if len(arguments) != 3 || !safeMountPath(arguments[2]) {
			return errors.New("prepare/export requires a safe absolute source path")
		}
		if action == "export" {
			if err := CheckSharedExportTools(); err != nil {
				return err
			}
			if err := checkNFSServerThreads("/proc/fs/nfsd/threads"); err != nil {
				return err
			}
		}
		mountRequired := false
		subtreeCheck := false
		if contents, err := readManagedSharedExport(id, arguments[2]); err == nil {
			mountRequired = sharedExportRequiresMount(contents)
			subtreeCheck = strings.Contains(contents, ",subtree_check)") || strings.Contains(contents, ",subtree_check,") ||
				strings.Contains(contents, "*(subtree_check,")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		mounted, err := checkSharedBackingMount(arguments[2], mountRequired)
		if err != nil {
			return err
		}
		uid, gid, err := taskIdentityIDs()
		if err != nil {
			return err
		}
		if err := prepareSharedDirectory(arguments[2], uid, gid); err != nil {
			return err
		}
		if action == "prepare" {
			return nil
		}
		var filesystem unix.Statfs_t
		if err := unix.Statfs(arguments[2], &filesystem); err != nil {
			return err
		}
		nfsSource := filesystem.Type == unix.NFS_SUPER_MAGIC
		if nfsSource {
			// A missing NAS must never expose the empty local mountpoint.
			// Require an exact mount rather than inferring a nested NFS path.
			if err := requireSharedSourceMount(arguments[2]); err != nil {
				return err
			}
		}
		path := filepath.Join("/etc/exports.d", "xirang-"+id+".exports")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		options := sharedExportOptions(id, uid, gid, mounted, nfsSource)
		selector := ""
		if subtreeCheck {
			options = strings.Replace(options, ",no_subtree_check,", ",subtree_check,", 1)
			selector = "*"
		}
		exportLine := fmt.Sprintf("%s *(%s)\n", arguments[2], options)
		if err := writeMountConfiguration(path, []byte(exportLine)); err != nil {
			return err
		}
		return runMountCommand("exportfs", "-i", "-o", options, selector+":"+arguments[2])
	case "unexport":
		if id == domain.BuildSpaceID {
			return errors.New("shared Build requires a managed Build export")
		}
		if len(arguments) != 3 || !safeMountPath(arguments[2]) {
			return errors.New("unexport requires a safe absolute source path")
		}
		if _, err := fixedMountTool("exportfs"); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join("/etc/exports.d", "xirang-"+id+".exports")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return runMountCommand("exportfs", "-ra")
	case "mount":
		if len(arguments) != 5 || !safeMountHost(arguments[2]) || !safeMountPath(arguments[3]) || !safeMountPath(arguments[4]) {
			return errors.New("mount requires id, source host, source path, and mount path")
		}
		source, target := nfsSource(arguments[2], arguments[3]), arguments[4]
		options := managedNFSOptions(target)
		mounted, err := matchingSharedMount(target, source)
		if err != nil {
			return err
		}
		if err := updateSystemdSharedPathPolicy(id+"-mount", target, true); err != nil {
			return err
		}
		// Create missing mount directories, preserving host-owned parents.
		directory, err := openOrCreateSharedDirectory(target)
		if err != nil {
			return err
		}
		if !mounted {
			err = requireEmptyMountDirectory(directory)
		}
		directory.Close()
		if err != nil {
			return err
		}
		if !mounted {
			if err := runMountCommand("mount", "-t", "nfs", "-o", options, source, target); err != nil {
				return err
			}
		}
		if mounted, err := matchingSharedMount(target, source); err != nil {
			return err
		} else if !mounted {
			return errors.New("requested NFS mount was not observed")
		}
		return putFSTab(id, source, target, options)
	case "unmount":
		if len(arguments) != 3 || !safeMountPath(arguments[2]) {
			return errors.New("unmount requires id and mount path")
		}
		mount, mounted, err := readHostMount(arguments[2])
		if err != nil {
			return err
		}
		if mounted {
			fstab, err := os.ReadFile("/etc/fstab")
			if err != nil {
				return err
			}
			expected, err := ownedFSTabSource(fstab, id, arguments[2])
			if err != nil {
				return err
			}
			if (mount.kind != "nfs" && mount.kind != "nfs4") || mount.source != expected {
				return errors.New("refusing to unmount an unrelated filesystem")
			}
			if err := runMountCommand("umount", arguments[2]); err != nil {
				return err
			}
			if _, mounted, err := readHostMount(arguments[2]); err != nil {
				return err
			} else if mounted {
				return errors.New("unmount did not remove the requested mount")
			}
		}
		if err := removeFSTab(id); err != nil {
			return err
		}
		return updateSystemdSharedPathPolicy(id+"-mount", arguments[2], false)
	case "file-list":
		pages := len(arguments) == 5 && arguments[4] == "pages"
		if pages {
			arguments = arguments[:4]
		}
		root, relative, err := fileArguments(arguments, 4)
		if err != nil {
			return err
		}
		if pages {
			return readSharedDirectory(root, relative, 128, func(page []sharedFileEntry) error { return json.NewEncoder(os.Stdout).Encode(page) })
		}
		result, err := listSharedDirectory(root, relative)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	case "file-read":
		root, relative, err := fileArguments(arguments, 4)
		if err != nil || relative == "" {
			return errors.New("file-read requires a file path")
		}
		file, err := openSharedRegularFile(root, relative)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = io.Copy(os.Stdout, file)
		return err
	case "file-write":
		localCopy := len(arguments) == 7 && arguments[4] == "copy-from"
		artifact := len(arguments) == 7 && !localCopy && (arguments[6] == "artifact" || arguments[6] == "executable")
		if len(arguments) != 6 && !localCopy && !artifact {
			return errors.New("file-write requires a file path, write mode, and byte limit")
		}
		root, relative, err := fileArguments(arguments[:4], 4)
		mode := arguments[4]
		var input io.Reader = os.Stdin
		if localCopy && err == nil {
			source, e := decodeRelativePath(arguments[6])
			if e != nil || source == "" {
				return errors.New("invalid copy source")
			}
			file, e := openSharedRegularFile(root, source)
			if e != nil {
				return e
			}
			defer file.Close()
			input, mode = file, "create"
		}
		maximumBytes, limitErr := strconv.ParseInt(arguments[5], 10, 64)
		if err != nil || limitErr != nil || maximumBytes < 1 || maximumBytes > 64<<30 || relative == "" || (mode != "create" && mode != "replace" && mode != "upsert") {
			return errors.New("file-write requires a file path")
		}
		parentFD, leaf, err := openSharedParent(root, relative, true)
		if err != nil {
			return err
		}
		defer unix.Close(parentFD)
		var existing unix.Stat_t
		existingErr := unix.Fstatat(parentFD, leaf, &existing, unix.AT_SYMLINK_NOFOLLOW)
		switch mode {
		case "create":
			if existingErr == nil {
				return errors.New("destination already exists")
			}
			if !errors.Is(existingErr, unix.ENOENT) {
				return existingErr
			}
		case "replace":
			if existingErr != nil {
				return existingErr
			}
			if existing.Mode&unix.S_IFMT != unix.S_IFREG {
				return errors.New("file-write can only replace a regular file")
			}
		case "upsert":
			if existingErr == nil && existing.Mode&unix.S_IFMT != unix.S_IFREG {
				return errors.New("file-write can only replace a regular file")
			}
			if existingErr != nil && !errors.Is(existingErr, unix.ENOENT) {
				return existingErr
			}
		}
		temporary, err := os.CreateTemp(procDirectoryPath(parentFD), ".xirang-upload-*")
		if err != nil {
			return err
		}
		temporaryName := temporary.Name()
		defer os.Remove(temporaryName)
		written, copyErr := io.Copy(temporary, io.LimitReader(input, maximumBytes+1))
		if copyErr != nil {
			err = copyErr
		} else if written > maximumBytes {
			err = errors.New("file upload exceeds its storage quota or size limit")
		}
		if err == nil {
			permissions := os.FileMode(0o660)
			if artifact {
				permissions = 0o440
				if arguments[6] == "executable" {
					permissions = 0o550
				}
			}
			err = temporary.Chmod(permissions)
		}
		if err == nil {
			uid, gid, identityErr := taskIdentityIDs()
			if identityErr != nil {
				err = identityErr
			} else {
				err = temporary.Chown(uid, gid)
			}
		}
		if closeErr := temporary.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		temporaryLeaf := filepath.Base(temporaryName)
		if mode == "create" {
			if err := unix.Linkat(parentFD, temporaryLeaf, parentFD, leaf, 0); err != nil {
				return err
			}
			if localCopy {
				return json.NewEncoder(os.Stdout).Encode(written)
			}
			return nil
		}
		return unix.Renameat(parentFD, temporaryLeaf, parentFD, leaf)
	case "file-mkdir":
		root, relative, err := fileArguments(arguments, 4)
		if err != nil || relative == "" {
			return errors.New("file-mkdir requires a directory path")
		}
		parentFD, leaf, err := openSharedParent(root, relative, true)
		if err != nil {
			return err
		}
		defer unix.Close(parentFD)
		uid, gid, err := taskIdentityIDs()
		if err != nil {
			return err
		}
		fd, err := createSharedSubdirectory(parentFD, leaf, uid, gid, false)
		if err != nil {
			return err
		}
		return unix.Close(fd)
	case "file-rename":
		if len(arguments) != 5 || !safeMountPath(arguments[2]) {
			return errors.New("file-rename requires source and destination paths")
		}
		oldRelative, err := decodeRelativePath(arguments[3])
		if err != nil || oldRelative == "" {
			return errors.New("invalid source path")
		}
		newRelative, err := decodeRelativePath(arguments[4])
		if err != nil || newRelative == "" {
			return errors.New("invalid destination path")
		}
		oldParent, oldLeaf, err := openSharedParent(arguments[2], oldRelative, false)
		if err != nil {
			return err
		}
		defer unix.Close(oldParent)
		var sourceInfo unix.Stat_t
		if err := unix.Fstatat(oldParent, oldLeaf, &sourceInfo, unix.AT_SYMLINK_NOFOLLOW); err != nil || sourceInfo.Mode&unix.S_IFMT == unix.S_IFLNK {
			return errors.New("source path is unavailable or symbolic")
		}
		newParent, newLeaf, err := openSharedParent(arguments[2], newRelative, true)
		if err != nil {
			return err
		}
		defer unix.Close(newParent)
		return safefile.RenameNewAt(oldParent, oldLeaf, newParent, newLeaf)
	case "file-delete":
		if len(arguments) < 5 || len(arguments) > 6 {
			return errors.New("file-delete requires a path and delete mode")
		}
		root, relative, err := fileArguments(arguments[:4], 4)
		mode := arguments[4]
		if err != nil || relative == "" || (mode != "single" && mode != "recursive" && mode != "owned-recursive") ||
			(mode == "owned-recursive") != (len(arguments) == 6) {
			return errors.New("file-delete requires a valid path and delete mode")
		}
		parentFD, leaf, err := openSharedParent(root, relative, false)
		if err != nil {
			return err
		}
		defer unix.Close(parentFD)
		var targetInfo unix.Stat_t
		if err := unix.Fstatat(parentFD, leaf, &targetInfo, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if mode == "single" {
			flags := 0
			if targetInfo.Mode&unix.S_IFMT == unix.S_IFDIR {
				flags = unix.AT_REMOVEDIR
			}
			return unix.Unlinkat(parentFD, leaf, flags)
		}
		path := filepath.Join(procDirectoryPath(parentFD), leaf)
		if mode == "owned-recursive" {
			return removeOwnedTreeAt(parentFD, leaf, relative, arguments[5])
		}
		return os.RemoveAll(path)
	default:
		return errors.New("unsupported mount-helper action")
	}
}

// CheckSharedExportTools verifies server-side dependencies without starting
// services. Client-only Agents require only the regular mount-check.
func CheckSharedExportTools() error {
	for _, name := range []string{"exportfs", "rpc.nfsd"} {
		if _, err := fixedMountTool(name); err != nil {
			return fmt.Errorf("NFS export source needs the host NFS server package: %w", err)
		}
	}
	return nil
}

// A configured disk may be absent even on the first export attempt. Check
// before creating directories or granting ACLs on the underlying filesystem.
func checkSharedBackingMount(path string, previouslyRequired bool) (bool, error) {
	_, present, err := readHostMount(path)
	if err != nil || present {
		return present, err
	}
	if previouslyRequired {
		return false, errors.New("shared source filesystem is not mounted")
	}
	table, err := os.ReadFile("/etc/fstab")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if sharedMountInFSTab(table, path) {
		return false, errors.New("configured shared source filesystem is not mounted")
	}
	return false, nil
}

func sharedMountInFSTab(table []byte, path string) bool {
	for _, line := range strings.Split(string(table), "\n") {
		entry, _, _ := strings.Cut(line, "#")
		fields := strings.Fields(entry)
		if len(fields) >= 3 && filepath.Clean(fields[1]) == path && fields[2] != "swap" {
			return true
		}
	}
	return false
}

func checkNFSServerThreads(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("check NFS server on shared source (start the host NFS server service): %w", err)
	}
	threads, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || threads < 1 {
		return errors.New("NFS server has no active workers on shared source; start the host NFS server service")
	}
	return nil
}

func sharedExportOptions(id string, uid, gid int, mountRequired, nfsSource bool) string {
	options := fmt.Sprintf("rw,sync,no_subtree_check,all_squash,anonuid=%d,anongid=%d", uid, gid)
	if mountRequired || nfsSource {
		options += ",mountpoint"
	}
	if nfsSource {
		// Linux requires an explicit, stable fsid when reexporting NFS.
		// Bind it to the logical shared-space identity, not a transient device
		// number or network address, and keep the all_squash access policy.
		digest := sha256.Sum256([]byte("xirang-nfs-reexport:" + id))
		options += fmt.Sprintf(",fsid=%x-%x-%x-%x-%x", digest[:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16])
	}
	return options
}

const sharedPathPolicyDirectory = "/etc/xirang/shared-write-paths.d"

var sharedPathPolicyServices = []string{"xirangd.service", "xirangd-standby.service", "xirang-agent.service"}

func updateSystemdSharedPathPolicy(id, path string, authorize bool) error {
	if err := writeSystemdSharedPathPolicy(sharedPathPolicyDirectory, "/etc/systemd/system", id, path, authorize); err != nil {
		return err
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		return runMountCommand("systemctl", "daemon-reload")
	}
	return nil
}

func writeSystemdSharedPathPolicy(policyDirectory, systemdDirectory, id, path string, authorize bool) error {
	if !safeMountID(id) || !safeSharedPolicyPath(path) {
		return errors.New("invalid shared path policy")
	}
	if authorize {
		if err := validateSharedPolicyDirectory(path); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(policyDirectory, 0o750); err != nil {
		return err
	}
	policyFile := filepath.Join(policyDirectory, id+".path")
	if authorize {
		cleaned := filepath.Clean(path)
		if err := os.WriteFile(policyFile, []byte(cleaned+"\n"), 0o640); err != nil {
			return err
		}
	} else if err := os.Remove(policyFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(policyDirectory)
	if err != nil {
		return err
	}
	paths := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".path" {
			continue
		}
		raw, readErr := os.ReadFile(filepath.Join(policyDirectory, entry.Name()))
		candidate := filepath.Clean(strings.TrimSpace(string(raw)))
		if readErr != nil || !safeSharedPolicyPath(candidate) {
			return errors.New("shared path policy contains an invalid path")
		}
		if _, exists := seen[candidate]; !exists {
			seen[candidate] = struct{}{}
			paths = append(paths, candidate)
		}
	}
	sort.Strings(paths)
	for _, service := range sharedPathPolicyServices {
		dropInDirectory := filepath.Join(systemdDirectory, service+".d")
		dropIn := filepath.Join(dropInDirectory, "30-xirang-shared-paths.conf")
		if len(paths) == 0 {
			if err := os.Remove(dropIn); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if err := os.MkdirAll(dropInDirectory, 0o755); err != nil {
			return err
		}
		content := "[Service]\nReadWritePaths=" + strings.Join(paths, " ") + "\n"
		if err := os.WriteFile(dropIn, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func safeSharedPolicyPath(value string) bool {
	if !safeMountPath(value) {
		return false
	}
	cleaned := filepath.Clean(value)
	for _, root := range []string{"/srv", "/shared", "/mnt", "/var/lib/xirang", "/var/lib/xirang-agent"} {
		if cleaned == root || strings.HasPrefix(cleaned, root+string(os.PathSeparator)) {
			return true
		}
	}
	// Administrators may select dedicated data roots
	// in the shared-space panel. Never authorize an operating-system hierarchy.
	root := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")[0]
	if strings.HasPrefix(root, ".") {
		return false
	}
	switch root {
	case "bin", "boot", "dev", "etc", "home", "lib", "lib32", "lib64", "libx32",
		"lost+found", "opt", "proc", "root", "run", "sbin", "snap", "sys", "tmp", "usr", "var":
		return false
	}
	return true
}

// Check existing components without following aliases into system directories.
// Missing components are created later by the descriptor-relative mount helper.
func validateSharedPolicyDirectory(path string) error {
	for current := path; current != "/"; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("shared path policy requires real directories without symlinks")
		}
	}
	return nil
}

func removeOwnedTree(target, targetRelative, encodedManifest string) error {
	parent, err := unix.Open(filepath.Dir(target), unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	return removeOwnedTreeAt(parent, filepath.Base(target), targetRelative, encodedManifest)
}

func removeOwnedTreeAt(parent int, name, targetRelative, encodedManifest string) error {
	targetRelative, err := cleanSharedRelativePath(targetRelative)
	if err != nil || targetRelative == "" {
		return errors.New("owned delete target is invalid")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encodedManifest)
	if err != nil || len(raw) == 0 || len(raw) > 1<<20 {
		return errors.New("owned delete manifest is invalid")
	}
	var declared []string
	if err := json.Unmarshal(raw, &declared); err != nil || len(declared) == 0 || len(declared) > 100_000 {
		return errors.New("owned delete manifest is invalid")
	}
	allowed := make(map[string]struct{}, len(declared))
	for _, relative := range declared {
		cleaned, err := cleanSharedRelativePath(relative)
		if err != nil || cleaned == "" {
			return errors.New("owned delete manifest contains an invalid path")
		}
		allowed[cleaned] = struct{}{}
	}
	entry, err := inspectOwnedDelete(parent, name, targetRelative, allowed)
	if err != nil {
		return err
	}
	return removeOwnedEntry(parent, entry)
}

type ownedDeleteEntry struct {
	name     string
	stat     unix.Stat_t
	children []*ownedDeleteEntry
}

func sameOwnedEntry(left, right *unix.Stat_t) bool {
	return left.Dev == right.Dev && left.Ino == right.Ino && left.Mode&unix.S_IFMT == right.Mode&unix.S_IFMT
}

// Validate the complete manifest before deleting anything. Only single path
// components are resolved relative to pinned directories, never a mutable
// multi-component path from an earlier walk.
func inspectOwnedDelete(parent int, name, relative string, allowed map[string]struct{}) (*ownedDeleteEntry, error) {
	if _, ok := allowed[relative]; !ok {
		return nil, fmt.Errorf("owned delete refused untracked path %q", relative)
	}
	entry := &ownedDeleteEntry{name: name}
	if err := unix.Fstatat(parent, name, &entry.stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if entry.stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return entry, nil
	}
	fd, err := openSharedAt(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	if err != nil {
		return nil, err
	}
	directory := os.NewFile(uintptr(fd), name)
	defer directory.Close()
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		return nil, err
	}
	if !sameOwnedEntry(&entry.stat, &opened) {
		return nil, errors.New("owned directory changed during validation")
	}
	names, err := directory.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	for _, child := range names {
		item, err := inspectOwnedDelete(fd, child, relative+"/"+child, allowed)
		if err != nil {
			return nil, err
		}
		entry.children = append(entry.children, item)
	}
	return entry, nil
}

func removeOwnedEntry(parent int, entry *ownedDeleteEntry) error {
	var current unix.Stat_t
	if err := unix.Fstatat(parent, entry.name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if !sameOwnedEntry(&entry.stat, &current) {
		return errors.New("owned entry changed before deletion")
	}
	if current.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unix.Unlinkat(parent, entry.name, 0)
	}
	fd, err := openSharedAt(parent, entry.name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		return err
	}
	if !sameOwnedEntry(&entry.stat, &opened) {
		return errors.New("owned directory changed before deletion")
	}
	for _, child := range entry.children {
		if err := removeOwnedEntry(fd, child); err != nil {
			return err
		}
	}
	// Any late arrival makes this fail with ENOTEMPTY instead of being removed.
	return unix.Unlinkat(parent, entry.name, unix.AT_REMOVEDIR)
}

func cleanSharedRelativePath(value string) (string, error) {
	if len(value) > 1024 || strings.ContainsRune(value, 0) {
		return "", errors.New("invalid relative path")
	}
	relative := filepath.ToSlash(filepath.Clean(value))
	if relative == "." || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, "../") {
		return "", errors.New("relative path escapes shared space")
	}
	return relative, nil
}

// directoryUsedBytes reports the apparent size of regular files below root.
// Filesystem capacity remains available from Statfs, but it must not be
// presented as the amount of data stored in one shared directory.
func directoryUsedBytes(root string) (uint64, error) {
	dir, err := openSharedDirectory(root, "")
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	return directoryFileBytes(context.Background(), dir, "")
}

type sharedFileEntry struct {
	Executable bool      `json:"executable,omitempty"`
	Path       string    `json:"path"`
	Name       string    `json:"name"`
	Directory  bool      `json:"directory"`
	SizeBytes  uint64    `json:"sizeBytes"`
	ModifiedAt time.Time `json:"modifiedAt"`
	Owner      string    `json:"owner"`
}

func fileArguments(arguments []string, length int) (string, string, error) {
	if len(arguments) != length || !safeMountPath(arguments[2]) {
		return "", "", errors.New("file action requires a safe shared-space path")
	}
	relative, err := decodeRelativePath(arguments[3])
	if err != nil {
		return "", "", err
	}
	return arguments[2], relative, nil
}

func decodeRelativePath(value string) (string, error) {
	if value == "_" {
		return "", nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) > 1024 {
		return "", errors.New("invalid encoded relative path")
	}
	relative := filepath.ToSlash(filepath.Clean(string(decoded)))
	if relative == "." {
		return "", nil
	}
	if filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, "../") || strings.ContainsRune(relative, 0) {
		return "", errors.New("relative path escapes shared space")
	}
	return relative, nil
}

func secureSharedPath(root, relative string, allowMissing bool) (string, error) {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(resolvedRoot, filepath.FromSlash(relative))
	check := candidate
	if allowMissing {
		for {
			if _, statErr := os.Lstat(check); statErr == nil {
				break
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return "", statErr
			}
			parent := filepath.Dir(check)
			if parent == check {
				return "", errors.New("shared path has no existing parent")
			}
			check = parent
		}
	}
	resolved, err := filepath.EvalSymlinks(check)
	if err != nil {
		return "", err
	}
	if resolved != resolvedRoot && !strings.HasPrefix(resolved, resolvedRoot+string(os.PathSeparator)) {
		return "", errors.New("shared path escapes shared space")
	}
	if !allowMissing {
		return resolved, nil
	}
	suffix, err := filepath.Rel(check, candidate)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, suffix), nil
}

const sharedPathResolveFlags = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_SYMLINKS

// openSharedParent pins every existing directory with a file descriptor and
// returns the descriptor for the final parent plus the last path component.
// Mutations performed relative to this descriptor cannot be redirected by
// replacing an already validated parent with a symlink.
func openSharedParent(root, relative string, createParents bool) (int, string, error) {
	cleaned, err := cleanSharedRelativePath(relative)
	if err != nil || cleaned == "" {
		return -1, "", errors.New("shared file path is invalid")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return -1, "", err
	}
	current, err := unix.Open(resolvedRoot, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, "", err
	}
	parts := strings.Split(filepath.FromSlash(cleaned), string(filepath.Separator))
	for _, part := range parts[:len(parts)-1] {
		next, openErr := openSharedAt(current, part, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC)
		if errors.Is(openErr, unix.ENOENT) && createParents {
			uid, gid, identityErr := taskIdentityIDs()
			if identityErr != nil {
				unix.Close(current)
				return -1, "", identityErr
			}
			next, openErr = createSharedSubdirectory(current, part, uid, gid, true)
		}
		if openErr != nil {
			unix.Close(current)
			return -1, "", openErr
		}
		unix.Close(current)
		current = next
	}
	return current, parts[len(parts)-1], nil
}

func openSharedDirectory(root, relative string) (*os.File, error) {
	if relative == "" {
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			return nil, err
		}
		fd, err := unix.Open(resolvedRoot, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(fd), resolvedRoot), nil
	}
	parent, leaf, err := openSharedParent(root, relative, false)
	if err != nil {
		return nil, err
	}
	defer unix.Close(parent)
	fd, err := openSharedAt(parent, leaf, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), relative), nil
}

func listSharedDirectory(root, relative string) ([]sharedFileEntry, error) {
	var files []sharedFileEntry
	err := readSharedDirectory(root, relative, -1, func(page []sharedFileEntry) error { files = page; return nil })
	return files, err
}

func readSharedDirectory(root, relative string, size int, emit func([]sharedFileEntry) error) error {
	directory, err := openSharedDirectory(root, relative)
	if err != nil {
		return err
	}
	defer directory.Close()
	for {
		entries, err := directory.ReadDir(size)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		result := make([]sharedFileEntry, 0, len(entries))
		for _, entry := range entries {
			// The directory's display name can be relative to the share, not the
			// process cwd. Resolve metadata against its pinned descriptor instead.
			info, err := os.Lstat(filepath.Join(procDirectoryPath(int(directory.Fd())), entry.Name()))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				continue
			}
			result = append(result, sharedFileEntry{
				Path: filepath.ToSlash(filepath.Join(relative, entry.Name())), Name: entry.Name(), Directory: info.IsDir(),
				Executable: info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0, SizeBytes: uint64(maxInt64(info.Size(), 0)), ModifiedAt: info.ModTime().UTC(), Owner: fileOwner(info),
			})
		}
		if err := emit(result); err != nil {
			return err
		}
		if size < 0 {
			return nil
		}
	}
}

func openSharedRegularFile(root, relative string) (*os.File, error) {
	parent, leaf, err := openSharedParent(root, relative, false)
	if err != nil {
		return nil, err
	}
	defer unix.Close(parent)
	fd, err := openSharedAt(parent, leaf, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), relative)
	info, statErr := file.Stat()
	if statErr != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, errors.New("file-read requires a regular file")
	}
	return file, nil
}

func procDirectoryPath(fd int) string {
	return filepath.Join("/proc/self/fd", strconv.Itoa(fd))
}

func openSharedAt(parent int, name string, flags int) (int, error) {
	fd, err := unix.Openat2(parent, name, &unix.OpenHow{Flags: uint64(flags), Resolve: sharedPathResolveFlags})
	if !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EINVAL) {
		return fd, err
	}
	// Every caller supplies exactly one validated path component, so the
	// descriptor-relative O_NOFOLLOW fallback preserves the same no-symlink
	// property on kernels predating openat2.
	return unix.Openat(parent, name, flags|unix.O_NOFOLLOW, 0)
}

func taskIdentityIDs() (int, int, error) {
	taskIdentity, err := user.Lookup("xirang-task")
	if err != nil {
		return 0, 0, errors.New("xirang-task identity is required")
	}
	uid, uidErr := strconv.Atoi(taskIdentity.Uid)
	gid, gidErr := strconv.Atoi(taskIdentity.Gid)
	if uidErr != nil || gidErr != nil {
		return 0, 0, errors.New("xirang-task identity has invalid numeric IDs")
	}
	return uid, gid, nil
}

func fileOwner(info os.FileInfo) string {
	statistics, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	identity, err := user.LookupId(strconv.FormatUint(uint64(statistics.Uid), 10))
	if err == nil {
		return identity.Username
	}
	return strconv.FormatUint(uint64(statistics.Uid), 10)
}

func maxInt64(value, minimum int64) int64 {
	if value < minimum {
		return minimum
	}
	return value
}

const defaultNFSOptions = "rw,hard,timeo=60,retrans=2"

// The optional node policy pairs exact mountpoints with a tested transport count.
func managedNFSOptions(target string) string {
	policy, err := os.ReadFile("/etc/xirang/nfs-parallel-mounts")
	if err != nil {
		return defaultNFSOptions
	}
	for _, line := range strings.Split(string(policy), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == target && (fields[1] == "4" || fields[1] == "8") {
			return defaultNFSOptions + ",nconnect=" + fields[1]
		}
	}
	return defaultNFSOptions
}

// Restore the transport count actually observed on the old mount if a path switch fails.
func (mount hostMount) restoreNFSOptions() string {
	for _, opt := range strings.Split(mount.options, ",") {
		if value, found := strings.CutPrefix(opt, "nconnect="); found {
			if n, err := strconv.Atoi(value); err == nil && n >= 1 && n <= 16 {
				return fmt.Sprintf("%s,nconnect=%d", defaultNFSOptions, n)
			}
		}
	}
	return defaultNFSOptions
}

func putFSTab(id, source, target, options string) error {
	encoded, err := os.ReadFile("/etc/fstab")
	if err != nil {
		return err
	}
	line := fmt.Sprintf("%s %s nfs %s,_netdev,nofail 0 0 # xirang:%s\n", source, target, options, id)
	owned, err := ownedFSTabSource(encoded, id, target)
	if err != nil && !errors.Is(err, errMissingManagedFSTab) {
		return err
	}
	if owned == source && strings.Contains("\n"+string(encoded), "\n"+line) {
		return nil
	}
	kept := withoutFSTabID(encoded, id)
	if len(kept) > 0 && kept[len(kept)-1] != '\n' {
		kept = append(kept, '\n')
	}
	return writeMountConfiguration("/etc/fstab", append(kept, line...))
}

func removeFSTab(id string) error {
	encoded, err := os.ReadFile("/etc/fstab")
	if err != nil {
		return err
	}
	return writeMountConfiguration("/etc/fstab", withoutFSTabID(encoded, id))
}

func writeMountConfiguration(path string, contents []byte) error {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return errors.New("mount configuration must be a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".xirang-mount-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := file.Chmod(0o644); err != nil {
		return err
	}
	if _, err := file.Write(contents); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func withoutFSTabID(encoded []byte, id string) []byte {
	var kept strings.Builder
	for _, line := range strings.SplitAfter(string(encoded), "\n") {
		_, comment, hasComment := strings.Cut(line, "#")
		if !hasComment || strings.TrimSpace(comment) != "xirang:"+id {
			kept.WriteString(line)
		}
	}
	return []byte(kept.String())
}

var errMissingManagedFSTab = errors.New("refusing to unmount without a matching XIRANG fstab entry")

func ownedFSTabSource(encoded []byte, id, target string) (string, error) {
	var source string
	for _, line := range strings.Split(string(encoded), "\n") {
		entry, comment, ok := strings.Cut(line, "#")
		fields := strings.Fields(entry)
		if !ok || strings.TrimSpace(comment) != "xirang:"+id {
			if len(fields) > 1 && fields[1] == target {
				return "", errors.New("shared mount target is also configured by another fstab entry")
			}
			continue
		}
		if len(fields) != 6 || fields[1] != target || (fields[2] != "nfs" && fields[2] != "nfs4") || source != "" {
			return "", errors.New("shared mount fstab ownership is ambiguous or invalid")
		}
		source = fields[0]
	}
	if source == "" {
		return "", errMissingManagedFSTab
	}
	return source, nil
}

type hostMount struct{ source, kind, options, root string }

func readHostMount(target string) (hostMount, bool, error) {
	return readNamespaceMount("/proc/self/mountinfo", target)
}

func readNamespaceMount(table, target string) (hostMount, bool, error) {
	file, err := os.Open(table)
	if err != nil {
		return hostMount{}, false, err
	}
	defer file.Close()
	return parseHostMount(file, target)
}

// Kernel mountinfo fields 5, 9 and 10 identify the mountpoint, filesystem and
// source; optional fields before the separator cannot shift that interpretation.
// Request paths exclude whitespace and backslashes, hence need no proc unescape.
func parseHostMount(reader io.Reader, target string) (hostMount, bool, error) {
	return parseMountInfo(reader, target, "")
}

// A systemd ReadWritePaths bind can be hidden by an NFS mount that arrived
// after the Agent started. Select the mount Linux actually resolves for I/O.
// Privileged mount mutations continue to require an unambiguous host table.
func readAgentMount(target string) (hostMount, bool, error) {
	fd, err := unix.Open(target, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return hostMount{}, false, nil
	}
	if err != nil {
		return hostMount{}, false, err
	}
	defer unix.Close(fd)
	var stat unix.Statx_t
	err = unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_STATX_DONT_SYNC, unix.STATX_MNT_ID, &stat)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || err == nil && stat.Mask&unix.STATX_MNT_ID == 0 {
		return readHostMount(target)
	}
	if err != nil {
		return hostMount{}, false, err
	}
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return hostMount{}, false, err
	}
	defer file.Close()
	visible, found, err := parseMountInfo(file, target, strconv.FormatUint(stat.Mnt_id, 10))
	if err != nil || !found || visible.kind != "nfs" && visible.kind != "nfs4" {
		return visible, found, err
	}
	host, present, err := readSystemMount(target)
	if err != nil {
		return hostMount{}, false, err
	}
	if present && host.source == visible.source && host.root != visible.root {
		return hostMount{}, false, errors.New("visible NFS root differs from the host mount")
	}
	return visible, true, nil
}

func parseMountInfo(reader io.Reader, target, mountID string) (hostMount, bool, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	var result hostMount
	found := false
	for scanner.Scan() {
		left, right, ok := strings.Cut(scanner.Text(), " - ")
		before, after := strings.Fields(left), strings.Fields(right)
		if !ok || len(before) < 6 || len(after) < 3 {
			return hostMount{}, false, errors.New("invalid kernel mountinfo")
		}
		if before[4] != target || mountID != "" && before[0] != mountID {
			continue
		}
		if found {
			return hostMount{}, false, errors.New("multiple mounts obscure the requested mountpoint")
		}
		result = hostMount{source: after[1], kind: after[0], options: after[2], root: before[3]}
		found = true
	}
	return result, found, scanner.Err()
}

func matchingSharedMount(target, source string) (bool, error) {
	mount, found, err := readHostMount(target)
	if err != nil {
		return false, err
	}
	if found && ((mount.kind != "nfs" && mount.kind != "nfs4") || mount.source != source) {
		return false, errors.New("mountpoint already contains a different filesystem or NFS source")
	}
	return found, nil
}

func runMountCommand(name string, arguments ...string) error {
	path, err := fixedMountTool(name)
	if err != nil {
		return err
	}
	command := exec.Command(path, arguments...)
	command.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"}
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %s", name, strings.TrimSpace(string(output)))
	}
	return nil
}

func safeMountID(value string) bool {
	if value == "" || len(value) > 96 {
		return false
	}
	for _, character := range value {
		if !((character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '_' || character == '-') {
			return false
		}
	}
	return true
}

func safeMountHost(value string) bool {
	if value == "" || len(value) > 255 {
		return false
	}
	for _, character := range value {
		if !((character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || strings.ContainsRune(".:-", character)) {
			return false
		}
	}
	return true
}

func safeMountPath(value string) bool {
	if !filepath.IsAbs(value) || value == "/" || len(value) > 512 {
		return false
	}
	// The character set permits dots, so a traversal has to be rejected
	// explicitly. The controller cleans these paths before sending them, but
	// this helper is the last check standing between a malformed request and
	// root creating, chowning, exporting or unmounting the directory it names.
	if value != filepath.Clean(value) {
		return false
	}
	for _, character := range value {
		if !((character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || strings.ContainsRune("/._-", character)) {
			return false
		}
	}
	return true
}
