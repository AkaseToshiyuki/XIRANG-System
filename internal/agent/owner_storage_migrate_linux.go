package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
	"github.com/xirang-grid/xirang/internal/safefile"
	"golang.org/x/sys/unix"
)

const ownerPreparedMarker = ".xirang-owner-prepared"

type ownerPreparationReceipt struct {
	SpaceID         string `json:"spaceId"`
	Generation      string `json:"generation"`
	LegacySource    string `json:"legacySourcePath"`
	BackingMount    string `json:"backingMount"`
	IndexDigest     string `json:"legacyOwnersSha256"`
	TreeDigest      string `json:"legacyTreeSha256"`
	OwnerTreeDigest string `json:"ownerTreeSha256"`
	Entries         int    `json:"entries"`
}

func (receipt ownerPreparationReceipt) matches(request ownerPreparationReceipt) bool {
	return receipt.OwnerTreeDigest != "" && receipt.SpaceID == request.SpaceID && receipt.Generation == request.Generation &&
		receipt.LegacySource == request.LegacySource && receipt.BackingMount == request.BackingMount &&
		receipt.IndexDigest == request.IndexDigest && receipt.TreeDigest == request.TreeDigest && receipt.Entries == request.Entries
}

func writePreparedOwnerReceipt(target string, receipt ownerPreparationReceipt) error {
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	return writeMountConfiguration(filepath.Join(target, ownerPreparedMarker), raw)
}

func readPreparedOwnerReceipt(target string) (*ownerPreparationReceipt, error) {
	raw, err := protectedOwnerFile(filepath.Join(target, ownerPreparedMarker))
	if err != nil {
		return nil, err
	}
	var receipt ownerPreparationReceipt
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		return nil, err
	}
	return &receipt, nil
}

func verifyPreparedOwnerAttachment(root *os.File, volume domain.OwnerVolume, expectedDigest string) error {
	target := ownerstorage.MountPath(volume.SpaceID)
	receipt, err := readPreparedOwnerReceipt(procDirectoryPath(int(root.Fd())))
	if err != nil {
		return fmt.Errorf("owner volume preparation receipt: %w", err)
	}
	if receipt.SpaceID != volume.SpaceID || receipt.Generation != volume.Generation ||
		receipt.LegacySource != volume.LegacySourcePath || receipt.IndexDigest != expectedDigest {
		return errors.New("live legacy ownership differs from the verified owner volume preparation")
	}
	legacy, err := openSharedDirectory("/", strings.TrimPrefix(volume.LegacySourcePath, "/"))
	if err != nil {
		return err
	}
	defer legacy.Close()
	current, err := snapshotOwnerLegacy(volume.LegacySourcePath, legacy)
	if err != nil {
		return err
	}
	if current.digest != receipt.TreeDigest || len(current.entries) != receipt.Entries {
		return errors.New("legacy data changed after owner volume preparation")
	}
	staged, err := snapshotStagedOwnerTree(target, root)
	if err != nil || staged.digest != receipt.OwnerTreeDigest {
		return errors.New("owner data changed after volume preparation")
	}
	info, err := legacy.Stat()
	if err != nil {
		return err
	}
	optionsPath := filepath.Join("/etc/exports.d", "xirang-native-"+volume.SpaceID+".exports")
	options, err := isolatedLegacyExport(volume.SpaceID, volume.LegacySourcePath, receipt.BackingMount,
		filepath.Join(receipt.BackingMount, ".xirang-native-"+volume.SpaceID), target, optionsPath, info)
	if err != nil {
		return err
	}
	active, err := ownerLegacyExportActive(volume.LegacySourcePath)
	if err != nil || !legacyExportHardened(active, strings.Split(options, ",")) {
		return errors.New("legacy export subtree isolation was lost after preparation")
	}
	if _, err := os.Lstat(optionsPath); err != nil {
		return err
	}
	want := ownerPreparationExportOptions(volume.SpaceID, volume.Generation)
	return inspectPreparedExport(optionsPath, target, volume.Generation, want)
}

type ownerLegacySnapshot struct {
	entries map[string]unix.Stat_t
	digest  string
}

func snapshotOwnerLegacy(source string, legacy *os.File) (ownerLegacySnapshot, error) {
	return snapshotOwnerMigrationTree(source, legacy, false)
}

func snapshotStagedOwnerTree(source string, root *os.File) (ownerLegacySnapshot, error) {
	return snapshotOwnerMigrationTree(source, root, true)
}

func snapshotOwnerMigrationTree(source string, legacy *os.File, ownerTree bool) (ownerLegacySnapshot, error) {
	snapshot := ownerLegacySnapshot{entries: make(map[string]unix.Stat_t)}
	fd := int(legacy.Fd())
	dir, err := os.OpenRoot(procDirectoryPath(fd))
	if err != nil {
		return snapshot, err
	}
	defer dir.Close()
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	err = fs.WalkDir(dir.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == "." || ownerTree && isOwnerMigrationControlFile(path) {
			return nil
		}
		if len(snapshot.entries) >= 100000 || strings.Count(path, "/") > 128 {
			return errors.New("legacy tree exceeds the bounded inventory size")
		}
		clean, err := cleanSharedRelativePath(path)
		if err != nil || clean != path {
			return fmt.Errorf("unsupported legacy file path %q", path)
		}
		file, err := openLegacyOwnerEntry(legacy, path, unix.O_PATH)
		if err != nil {
			return fmt.Errorf("legacy path %q: %w", path, err)
		}
		defer file.Close()
		var st unix.Stat_t
		if err := unix.Fstat(int(file.Fd()), &st); err != nil {
			return err
		}
		directory := st.Mode&unix.S_IFMT == unix.S_IFDIR
		if directory != entry.IsDir() || !directory && (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Mode&07000 != 0) {
			return fmt.Errorf("legacy path %q has an unsupported type, link, or permission", path)
		}
		snapshot.entries[path] = st
		// Ignore access time. Plan hashing and source reads can update it.
		st.Atim = unix.Timespec{}
		st.Dev = 0 // A persistent filesystem identity is checked by the quota registry.
		return encoder.Encode(struct {
			Path string
			Stat unix.Stat_t
		}{path, st})
	})
	if err != nil {
		return snapshot, fmt.Errorf("inventory %s: %w", source, err)
	}
	snapshot.digest = hex.EncodeToString(hash.Sum(nil))
	return snapshot, nil
}

func isOwnerMigrationControlFile(path string) bool {
	switch path {
	case ownerPreparationIdentity, ownerPreparedMarker, ownerstorage.Marker:
		return true
	}
	return false
}

func validateOwnerMigrationTarget(root *os.File, plan *ownerstorage.LegacyPlan) error {
	allowed := make(map[string]bool)
	if plan != nil {
		for _, entry := range plan.Entries {
			allowed[entry.OwnerID] = true
		}
	}
	entries, err := root.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if isOwnerMigrationControlFile(entry.Name()) {
			continue
		}
		if owner, ok := strings.CutPrefix(entry.Name(), ".xirang-import-"); ok && allowed[owner] {
			if err := safefile.RemoveOwnedDirectory(root.Name(), entry.Name(), 0); err != nil {
				return err
			}
			continue
		}
		if !allowed[entry.Name()] || !entry.IsDir() {
			return fmt.Errorf("unexpected entry in prepared owner root: %q", entry.Name())
		}
	}
	return nil
}

func openLegacyOwnerEntry(root *os.File, path string, flags uint64) (*os.File, error) {
	if flags&unix.O_PATH == 0 {
		flags |= unix.O_NONBLOCK
	}
	fd, err := unix.Openat2(int(root.Fd()), path, &unix.OpenHow{
		Flags:   flags | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func validateOwnerLegacyPlan(snapshot ownerLegacySnapshot, plan *ownerstorage.LegacyPlan) error {
	if plan == nil {
		if len(snapshot.entries) != 0 {
			return errors.New("legacy data remain; supply a verified ownership plan before preparing this volume")
		}
		return nil
	}
	for _, entry := range plan.Entries {
		if entry.Review != "" {
			return fmt.Errorf("legacy entry %q requires review: %s", entry.Path, entry.Review)
		}
	}
	if len(plan.Entries) != len(snapshot.entries) || len(plan.LegacyOwners) != len(snapshot.entries) {
		return errors.New("ownership plan does not describe the complete live legacy tree")
	}
	byPath := make(map[string]ownerstorage.LegacyEntry, len(plan.Entries))
	byUID := make(map[uint32]string)
	byOwner := make(map[string]uint32)
	for _, entry := range plan.Entries {
		index, indexed := plan.LegacyOwners[entry.Path]
		stat, exists := snapshot.entries[entry.Path]
		directory := stat.Mode&unix.S_IFMT == unix.S_IFDIR
		if !exists || !indexed || index.ID != entry.OwnerID || index.Directory != entry.Directory || directory != entry.Directory ||
			!domain.ValidInteractiveID(entry.OwnerID) || entry.UID <= domain.ComputeGID || entry.UID > domain.MaxComputeUID {
			return fmt.Errorf("ownership plan conflicts with live entry %q", entry.Path)
		}
		if !directory {
			digest, err := hex.DecodeString(entry.SHA256)
			if err != nil || len(digest) != sha256.Size || entry.Bytes != stat.Size ||
				index.SizeBytes != 0 && index.SizeBytes != uint64(stat.Size) {
				return fmt.Errorf("legacy file size or checksum conflicts at %q", entry.Path)
			}
		}
		if _, duplicate := byPath[entry.Path]; duplicate ||
			byUID[entry.UID] != "" && byUID[entry.UID] != entry.OwnerID ||
			byOwner[entry.OwnerID] != 0 && byOwner[entry.OwnerID] != entry.UID {
			return fmt.Errorf("ambiguous owner or duplicate entry at %q", entry.Path)
		}
		byPath[entry.Path], byUID[entry.UID], byOwner[entry.OwnerID] = entry, entry.OwnerID, entry.UID
	}
	for path, entry := range byPath {
		parent := filepath.Dir(path)
		if parent != "." && (!byPath[parent].Directory || byPath[parent].OwnerID != entry.OwnerID) {
			return fmt.Errorf("legacy tree changes owner at %q", path)
		}
	}
	return nil
}

func migratePreparedOwnerData(legacy *os.File, target string, snapshot ownerLegacySnapshot, plan *ownerstorage.LegacyPlan, options string, project uint32) error {
	if plan == nil || len(plan.Entries) == 0 {
		return nil
	}
	var anonUID, anonGID uint64
	for opt := range strings.SplitSeq(options, ",") {
		name, value, _ := strings.Cut(opt, "=")
		switch name {
		case "anonuid":
			anonUID, _ = strconv.ParseUint(value, 10, 32)
		case "anongid":
			anonGID, _ = strconv.ParseUint(value, 10, 32)
		}
	}
	if anonUID == 0 || anonGID == 0 || anonUID > uint64(domain.ComputeGID) {
		return errors.New("prepare requires an explicit distinct legacy anonymous identity")
	}
	owners := make(map[string][]ownerstorage.LegacyEntry)
	for _, item := range plan.Entries {
		stat := snapshot.entries[item.Path]
		if (stat.Uid != uint32(anonUID) && stat.Uid != item.UID) ||
			(stat.Gid != uint32(anonGID) && stat.Gid != domain.ComputeGID) {
			return fmt.Errorf("existing Unix owner conflicts with the reviewed legacy ownership at %q", item.Path)
		}
		owners[item.OwnerID] = append(owners[item.OwnerID], item)
	}
	for id, entries := range owners {
		if err := stageMigratedOwner(legacy, target, id, entries, snapshot, project); err != nil {
			return err
		}
	}
	return nil
}

func stageMigratedOwner(legacy *os.File, target, id string, entries []ownerstorage.LegacyEntry, snapshot ownerLegacySnapshot, project uint32) error {
	uid := entries[0].UID
	identity := fmt.Sprintf("%s %d\n", id, uid)
	destination := filepath.Join(target, id)
	if _, err := os.Lstat(destination); err == nil {
		return inspectMigratedOwner(destination, identity, uid, entries, snapshot, project)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	stage := filepath.Join(target, ".xirang-import-"+id)
	if err := os.Mkdir(stage, 0700); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := os.WriteFile(filepath.Join(stage, "identity"), []byte(identity), 0600); err != nil {
		return err
	}
	data := filepath.Join(stage, "data")
	if err := os.Mkdir(data, 0700); err != nil {
		return err
	}
	if err := os.Chown(data, int(uid), int(domain.ComputeGID)); err != nil {
		return err
	}
	slices.SortFunc(entries, func(a, b ownerstorage.LegacyEntry) int { return strings.Compare(a.Path, b.Path) })
	for _, entry := range entries {
		path := filepath.Join(data, entry.Path)
		if entry.Directory {
			if err := os.Mkdir(path, 0700); err != nil {
				return err
			}
		} else if err := copyPreparedOwnerFile(legacy, path, entry, snapshot.entries[entry.Path]); err != nil {
			return err
		}
	}
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		if !entry.Directory {
			continue
		}
		st := snapshot.entries[entry.Path]
		path := filepath.Join(data, entry.Path)
		if err := os.Chown(path, int(uid), int(domain.ComputeGID)); err != nil {
			return err
		}
		if err := unix.Chmod(path, st.Mode&07777); err != nil {
			return err
		}
		if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{st.Atim, st.Mtim}, 0); err != nil {
			return err
		}
	}
	if err := unix.Setxattr(stage, sharedAccessACL, ownerGuardACL(uid), 0); err != nil {
		return err
	}
	if err := inspectMigratedOwner(stage, identity, uid, entries, snapshot, project); err != nil {
		return err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, destination, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	return syncOwnerDirectory(target)
}

func copyPreparedOwnerFile(legacy *os.File, path string, entry ownerstorage.LegacyEntry, expected unix.Stat_t) error {
	original, err := openLegacyOwnerEntry(legacy, entry.Path, unix.O_RDONLY)
	if err != nil {
		return err
	}
	defer original.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(original.Fd()), &st); err != nil || !sameLegacyOwnerEntry(st, expected) {
		return fmt.Errorf("legacy file changed since inventory: %q", entry.Path)
	}
	dest, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer dest.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dest, hash), original)
	if err != nil {
		return err
	}
	if n != entry.Bytes || hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
		return fmt.Errorf("legacy checksum differs from the reviewed plan: %q", entry.Path)
	}
	if err := unix.Fstat(int(original.Fd()), &st); err != nil || !sameLegacyOwnerEntry(st, expected) {
		return fmt.Errorf("legacy file changed while copying: %q", entry.Path)
	}
	if err := dest.Chown(int(entry.UID), int(domain.ComputeGID)); err != nil {
		return err
	}
	if err := dest.Chmod(os.FileMode(expected.Mode & 0777)); err != nil {
		return err
	}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{expected.Atim, expected.Mtim}, 0); err != nil {
		return err
	}
	return dest.Sync()
}

func sameLegacyOwnerEntry(a, b unix.Stat_t) bool {
	return a.Ino == b.Ino && a.Dev == b.Dev && a.Size == b.Size && a.Ctim == b.Ctim && a.Mtim == b.Mtim
}

func inspectMigratedOwner(guard, claim string, uid uint32, entries []ownerstorage.LegacyEntry, snapshot ownerLegacySnapshot, project uint32) error {
	raw, err := protectedOwnerFile(filepath.Join(guard, "identity"))
	data := filepath.Join(guard, "data")
	if err != nil || raw != claim || verifyOwnerGuard(data, uid) != nil {
		return fmt.Errorf("migrated owner identity conflicts at %s", guard)
	}
	root, err := openSharedDirectory("/", strings.TrimPrefix(data, "/"))
	if err != nil {
		return err
	}
	defer root.Close()
	actual, err := snapshotOwnerLegacy(data, root)
	if err != nil || len(actual.entries) != len(entries) {
		return fmt.Errorf("migrated owner tree differs at %s", guard)
	}
	for _, entry := range entries {
		st, ok := actual.entries[entry.Path]
		expected := snapshot.entries[entry.Path]
		if !ok || st.Uid != uid || st.Gid != domain.ComputeGID || st.Mode != expected.Mode || st.Mtim != expected.Mtim ||
			!entry.Directory && st.Size != expected.Size {
			return fmt.Errorf("migrated metadata differs for %q", entry.Path)
		}
		file, err := openLegacyOwnerEntry(root, entry.Path, unix.O_RDONLY)
		if err != nil {
			return err
		}
		err = verifyMigratedOwnerEntry(file, entry, project)
		file.Close()
		if err != nil {
			return err
		}
	}
	return syncOwnerDirectory(guard)
}

func verifyMigratedOwnerEntry(file *os.File, entry ownerstorage.LegacyEntry, project uint32) error {
	var attrs projectAttributes
	if err := projectAttributesAt(int(file.Fd()), &attrs, false); err != nil || attrs.ProjectID != project ||
		entry.Directory && attrs.Flags&projectInherit == 0 {
		return fmt.Errorf("migrated project differs at %q", entry.Path)
	}
	if entry.Directory {
		return file.Sync()
	}
	hash := sha256.New()
	n, err := io.Copy(hash, file)
	if err != nil || n != entry.Bytes || hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
		return fmt.Errorf("migrated content conflicts at %q", entry.Path)
	}
	return nil
}

func syncOwnerDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
