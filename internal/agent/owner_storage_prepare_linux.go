package agent

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
	"golang.org/x/sys/unix"
)

type OwnerStoragePreparation struct {
	SpaceID         string `json:"spaceId"`
	Generation      string `json:"generation"`
	LegacySource    string `json:"legacySourcePath"`
	BackingMount    string `json:"backingMount"`
	OwnerDirectory  string `json:"ownerDirectory"`
	OwnerMount      string `json:"ownerMount"`
	OwnerExport     string `json:"ownerExport"`
	ProjectID       uint32 `json:"projectId"`
	LegacyFileCount int    `json:"legacyFileCount"`
	ReadyToAttach   bool   `json:"readyToAttach"`
}

// PrepareOwnerStorage is a local root maintenance operation. Only the same
// already-registered ext4 project is eligible. The Controller owns client grants.
func PrepareOwnerStorage(id, source, backing, generation string, plan *ownerstorage.LegacyPlan) (OwnerStoragePreparation, error) {
	var result OwnerStoragePreparation
	if os.Geteuid() != 0 || !safeMountID(id) || id == domain.DefaultSpaceID || id == domain.BuildSpaceID ||
		!safeSharedPolicyPath(source) || !safeSharedPolicyPath(backing) || pathsOverlap(source, ownerstorage.MountDirectory) ||
		pathsOverlap(backing, ownerstorage.MountDirectory) || !ownerstorage.ValidGeneration(generation) {
		return result, errors.New("prepare-owner-storage requires root, a registered additional share and a valid generation")
	}
	backingMount, found, err := readHostMount(backing)
	if err != nil || !found || backingMount.kind != "ext4" || backingMount.root != "/" {
		return result, errors.New("backing path must be the exact mount of an ext4 filesystem root")
	}
	if err := checkOwnerPreparationPath(backing); err != nil {
		return result, err
	}
	if err := requireExportedSharedRoot(id, source); err != nil {
		return result, err
	}
	build, err := loadBuildClaim(buildRegistry)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	if build.LegacyOwnerID == id || build.SourcePath != "" && pathsOverlap(build.SourcePath, source) {
		return result, errors.New("the existing Build backing volume cannot be prepared as an additional share")
	}
	legacy, err := openSharedDirectory("/", strings.TrimPrefix(source, "/"))
	if err != nil {
		return result, err
	}
	defer legacy.Close()
	var legacyStat unix.Stat_t
	legacyFD := int(legacy.Fd())
	if err := unix.Fstat(legacyFD, &legacyStat); err != nil {
		return result, err
	}
	if legacyStat.Ino == 2 {
		return result, errors.New("registered source may not be the ext4 root")
	}
	legacyMount, bound, err := readHostMount(source)
	if err != nil {
		return result, err
	}
	relative, err := ownerLegacyRelative(source, backing, backingMount, legacyMount, bound)
	if err != nil {
		return result, err
	}
	physicalSource, err := os.Stat(filepath.Join(backing, relative))
	if err != nil {
		return result, err
	}
	legacyInfo, err := legacy.Stat()
	if err != nil || !os.SameFile(physicalSource, legacyInfo) {
		return result, errors.New("registered source does not match its ext4 backing directory")
	}
	record, err := readSharedQuotaRecord(quotaRegistry, id)
	if err != nil {
		return result, fmt.Errorf("read registered share quota project: %w", err)
	}
	fsID, err := quotaFilesystemID(legacyFD)
	if err != nil || !record.Complete || !recordMatchesRoot(record, source, legacyStat, fsID) {
		return result, errors.New("registered source does not match a completed quota project")
	}
	if err := requireOwnerQuotaState(legacyFD); err != nil {
		return result, err
	}
	var attr projectAttributes
	if err := projectAttributesAt(legacyFD, &attr, false); err != nil || attr.ProjectID != record.ProjectID || attr.Flags&projectInherit == 0 {
		return result, errors.New("registered source must inherit its recorded project")
	}
	physical := filepath.Join(backing, ".xirang-native-"+id)
	target := ownerstorage.MountPath(id)
	exportFile := filepath.Join("/etc/exports.d", "xirang-native-"+id+".exports")
	if pathsOverlap(filepath.Join(backing, relative), physical) {
		return result, errors.New("owner directory overlaps the registered legacy subtree")
	}
	store := domain.OwnerVolume{SpaceID: id, Generation: generation, LegacySourcePath: source, Source: true}
	exportDir, err := lockOwnerPreparation(filepath.Dir(exportFile))
	if err != nil {
		return result, err
	}
	defer exportDir.Close()
	legacyOptions, err := isolatedLegacyExport(id, source, backing, physical, target, exportFile, legacyInfo)
	if err != nil {
		return result, err
	}
	exportOptions := ownerPreparationExportOptions(id, generation)
	if err := inspectPreparedExport(exportFile, target, generation, exportOptions); err != nil {
		return result, err
	}
	indexDigest := ownerstorage.LegacyOwnersDigest(nil)
	if plan != nil {
		if plan.SpaceID != id || plan.SourcePath != source {
			return result, errors.New("ownership plan refers to a different registered volume")
		}
		indexDigest = ownerstorage.LegacyOwnersDigest(plan.LegacyOwners)
	}
	snapshot, err := snapshotOwnerLegacy(source, legacy)
	if err != nil {
		return result, err
	}
	ready, err := readPreparedOwnerReceipt(target)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	wanted := ownerPreparationReceipt{
		SpaceID: id, Generation: generation, LegacySource: source, BackingMount: backing,
		IndexDigest: indexDigest, TreeDigest: snapshot.digest, Entries: len(snapshot.entries),
	}
	if ready != nil && !ready.matches(wanted) {
		return result, errors.New("existing preparation receipt differs from the requested identity or legacy inventory")
	}
	if ready == nil {
		if err := validateOwnerLegacyPlan(snapshot, plan); err != nil {
			return result, err
		}
	}
	unit, err := ownerPreparationUnit(backing, physical, target)
	if err != nil {
		return result, err
	}
	root, err := makePreparedOwnerRoot(backing, physical, store, record.ProjectID)
	if err != nil {
		return result, err
	}
	defer root.Close()
	if err := hardenLegacyExport(id, source, legacyOptions); err != nil {
		return result, err
	}
	if err := installOwnerPreparationMount(physical, target, unit); err != nil {
		return result, err
	}
	if ready == nil {
		if err := validateOwnerMigrationTarget(root, plan); err != nil {
			return result, err
		}
		if err := migratePreparedOwnerData(legacy, target, snapshot, plan, legacyOptions, record.ProjectID); err != nil {
			return result, err
		}
		current, err := snapshotOwnerLegacy(source, legacy)
		if err != nil || current.digest != snapshot.digest {
			return result, errors.New("legacy source changed during preparation; review before retrying")
		}
		ownerTree, err := snapshotStagedOwnerTree(target, root)
		if err != nil {
			return result, err
		}
		wanted.OwnerTreeDigest = ownerTree.digest
		if err := writePreparedOwnerReceipt(target, wanted); err != nil {
			return result, err
		}
	}
	if _, err := os.Lstat(exportFile); errors.Is(err, os.ErrNotExist) {
		content := ownerExportHeader + target + " " + generation + " " + exportOptions + "\n"
		if err := writeMountConfiguration(exportFile, []byte(content)); err != nil {
			return result, err
		}
	} else if err != nil {
		return result, err
	}
	if err := publishPreparedOwnerMarker(root, target, id, generation); err != nil {
		return result, err
	}
	verified, err := openSharedOwnerQuotaRoot(id, source, generation)
	if err != nil {
		return result, err
	}
	verified.Close()
	return OwnerStoragePreparation{id, generation, source, backing, physical, target, exportFile, record.ProjectID, len(snapshot.entries), true}, nil
}

func ownerLegacyRelative(source, backing string, backingMount, legacyMount hostMount, bound bool) (string, error) {
	if bound {
		if legacyMount.kind == "ext4" && legacyMount.source == backingMount.source &&
			safeMountPath(legacyMount.root) && filepath.Base(legacyMount.root) != "lost+found" {
			return strings.TrimPrefix(legacyMount.root, "/"), nil
		}
	} else if strings.HasPrefix(source, backing+"/") {
		return strings.TrimPrefix(source, backing+"/"), nil
	}
	return "", errors.New("registered source is not a subtree of the supplied ext4 mount")
}

func pathsOverlap(first, second string) bool {
	return strings.HasPrefix(first+"/", strings.TrimRight(second, "/")+"/") ||
		strings.HasPrefix(second+"/", strings.TrimRight(first, "/")+"/")
}

func checkOwnerPreparationPath(path string) error {
	for ; ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("unsafe owner storage path component %s", path)
		}
		if path == "/" {
			return nil
		}
	}
}

func lockOwnerPreparation(path string) (*os.File, error) {
	if err := checkOwnerPreparationPath(path); err != nil {
		return nil, err
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		dir.Close()
		return nil, fmt.Errorf("lock owner storage preparation: %w", err)
	}
	return dir, nil
}

func ownerPreparationExportOptions(id, generation string) string {
	digest := sha256.Sum256([]byte("xirang-owner-storage:" + id + ":" + generation))
	return fmt.Sprintf("rw,sync,secure,root_squash,subtree_check,mountpoint,fsid=%x-%x-%x-%x-%x",
		digest[:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16])
}

func inspectPreparedExport(path, root, generation, options string) error {
	raw, err := protectedOwnerFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	cfg, err := parseOwnerConfig(raw, root, generation)
	if err != nil || cfg.options != options {
		return errors.New("owner export configuration conflicts with the requested preparation")
	}
	return nil
}

func protectedOwnerFile(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 || info.Size() > 1<<20 {
		return "", fmt.Errorf("unsafe owner preparation file %s", path)
	}
	raw, err := os.ReadFile(path)
	return string(raw), err
}

func ownerPreparationUnit(backing, physical, target string) (string, error) {
	escape, err := fixedMountTool("systemd-escape")
	if err != nil {
		return "", err
	}
	unitName := func(path string) (string, error) {
		raw, err := exec.Command(escape, "--path", "--suffix=mount", path).Output()
		return strings.TrimSpace(string(raw)), err
	}
	dependency, err := unitName(backing)
	if err != nil {
		return "", err
	}
	name, err := unitName(target)
	if err != nil {
		return "", err
	}
	path := filepath.Join("/etc/systemd/system", name)
	content := fmt.Sprintf("[Unit]\nDescription=XIRANG owner storage mount\nBindsTo=%s\nAfter=%s\nBefore=nfs-server.service\n\n[Mount]\nWhat=%s\nWhere=%s\nType=none\nOptions=bind\nTimeoutSec=30\n\n[Install]\nWantedBy=local-fs.target\n",
		dependency, dependency, physical, target)
	existing, err := protectedOwnerFile(path)
	if err == nil && existing != content {
		return "", errors.New("owner mount unit conflicts with an existing unit")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	fstab, err := os.ReadFile("/etc/fstab")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(fstab), "\n") {
		entry, _, _ := strings.Cut(line, "#")
		fields := strings.Fields(entry)
		if len(fields) >= 2 && fields[1] == target {
			return "", errors.New("owner mount already has a conflicting fstab entry")
		}
	}
	if existing == "" {
		if err := writeMountConfiguration(path, []byte(content)); err != nil {
			return "", err
		}
	}
	return name, nil
}

const ownerPreparationIdentity = ".xirang-owner-preparation"

func makePreparedOwnerRoot(backing, physical string, volume domain.OwnerVolume, project uint32) (*os.File, error) {
	claim := fmt.Sprintf("%s %s %s %d\n", volume.SpaceID, volume.Generation, volume.LegacySourcePath, project)
	root, err := openSharedDirectory("/", strings.TrimPrefix(physical, "/"))
	if errors.Is(err, unix.ENOENT) {
		temp, makeErr := os.MkdirTemp(backing, ".xirang-owner-stage-")
		if makeErr != nil {
			return nil, makeErr
		}
		defer os.RemoveAll(temp)
		dir, openErr := os.Open(temp)
		if openErr != nil {
			return nil, openErr
		}
		var attr projectAttributes
		if err := projectAttributesAt(int(dir.Fd()), &attr, false); err != nil {
			dir.Close()
			return nil, err
		}
		attr.ProjectID = project
		attr.Flags |= projectInherit
		err = projectAttributesAt(int(dir.Fd()), &attr, true)
		dir.Close()
		if err != nil {
			return nil, err
		}
		// A root-private file identifies the directory before the public marker
		// enables controller discovery.
		if err := os.WriteFile(filepath.Join(temp, ownerPreparationIdentity), []byte(claim), 0600); err != nil {
			return nil, err
		}
		if err := unix.Renameat2(unix.AT_FDCWD, temp, unix.AT_FDCWD, physical, unix.RENAME_NOREPLACE); err != nil {
			return nil, err
		}
		root, err = openSharedDirectory("/", strings.TrimPrefix(physical, "/"))
	}
	if err != nil {
		return nil, err
	}
	raw, err := protectedOwnerFile(filepath.Join(physical, ownerPreparationIdentity))
	var attr projectAttributes
	if err != nil || raw != claim || projectAttributesAt(int(root.Fd()), &attr, false) != nil ||
		attr.ProjectID != project || attr.Flags&projectInherit == 0 || checkOwnerPreparationPath(physical) != nil {
		root.Close()
		return nil, errors.New("owner backing directory identity conflicts")
	}
	if _, mounted, err := readHostMount(physical); err != nil || mounted {
		root.Close()
		return nil, errors.New("owner backing directory has an unexpected nested mount")
	}
	return root, nil
}

func installOwnerPreparationMount(physical, target, unit string) error {
	verify := func() (bool, error) {
		mounted, found, err := readHostMount(target)
		if err != nil || !found {
			return false, err
		}
		source, srcErr := os.Stat(physical)
		dest, dstErr := os.Stat(target)
		if mounted.kind != "ext4" || srcErr != nil || dstErr != nil || !os.SameFile(source, dest) {
			return false, errors.New("owner mount target has an unexpected filesystem or source")
		}
		return true, nil
	}
	found, err := verify()
	if err != nil {
		return err
	}
	if !found {
		dir, err := openOrCreateSharedDirectory(target)
		if err != nil {
			return err
		}
		info, statErr := dir.Stat()
		names, readErr := dir.Readdirnames(1)
		dir.Close()
		if statErr != nil || (readErr != nil && !errors.Is(readErr, io.EOF)) || len(names) != 0 ||
			info.Sys().(*syscall.Stat_t).Uid != 0 || checkOwnerPreparationPath(target) != nil {
			return errors.New("owner mount target is not an empty protected directory")
		}
	}
	if err := runMountCommand("systemctl", "daemon-reload"); err != nil {
		return err
	}
	if !found {
		if err := runMountCommand("systemctl", "start", unit); err != nil {
			return err
		}
	}
	if ok, err := verify(); err != nil || !ok {
		return errors.New("persistent owner mount did not resolve to its prepared directory")
	}
	return runMountCommand("systemctl", "enable", unit)
}

func publishPreparedOwnerMarker(root *os.File, target, id, generation string) error {
	path := filepath.Join(target, ownerstorage.Marker)
	wanted := id + " " + generation + "\n"
	raw, err := protectedOwnerFile(path)
	if err == nil {
		if raw != wanted {
			return errors.New("owner storage marker conflicts")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := unix.Fchmod(int(root.Fd()), 0711); err != nil {
		return err
	}
	return writeMountConfiguration(path, []byte(wanted))
}
