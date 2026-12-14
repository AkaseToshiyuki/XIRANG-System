package interactive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
	"golang.org/x/sys/unix"
)

type computeStoragePolicy struct {
	Build   *domain.BuildVolume  `json:"buildVolume,omitempty"`
	Admins  map[string]uint32    `json:"buildAdmins,omitempty"`
	Legacy  []string             `json:"legacy"`
	Volumes []domain.OwnerVolume `json:"volumes"`
}

func RecordComputeStorage(plan domain.ComputeAccountPlan) error {
	for _, p := range plan.LegacyPaths {
		if !safeManagedPath(p) {
			return ErrInvalid
		}
	}
	for _, v := range plan.OwnerVolumes {
		if !domain.ValidInteractiveID(v.SpaceID) || !ownerstorage.ValidGeneration(v.Generation) {
			return ErrInvalid
		}
	}
	if v := plan.BuildVolume; v != nil && (v.SpaceID != domain.BuildSpaceID || !safeManagedPath(v.LocalPath()) || filepath.Base(v.LocalPath()) != "Build") {
		return ErrInvalid
	}
	policy := computeStoragePolicy{Build: plan.BuildVolume, Legacy: plan.LegacyPaths, Volumes: plan.OwnerVolumes, Admins: map[string]uint32{}}
	for _, a := range plan.Accounts {
		if a.BuildAdmin && a.Status == domain.UserStatusActive && a.Identity.Automatic && a.Identity.Validate() == nil {
			policy.Admins[a.Identity.OwnerID] = a.Identity.UID
		}
	}
	return writeJSONAtomic(filepath.Join(DefaultStateDirectory, "accounts", "storage-policy.json"), policy, 0600)
}

// OwnerVolumeLinker shares a small retry budget across a single, sequential
// account sync. Mount and generation checks are never cached between users.
type OwnerVolumeLinker struct {
	retries int
}

func (l *OwnerVolumeLinker) verify(ctx context.Context, v domain.OwnerVolume, check func(domain.OwnerVolume) error) error {
	// An NFS client grant may still be propagating when a new node receives
	// its roster. Retry before treating a missing target as a stale link.
	delays := [...]time.Duration{250 * time.Millisecond, 750 * time.Millisecond, 2 * time.Second, 3 * time.Second}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := check(v)
		var p *os.PathError
		if err == nil || v.Source || l.retries >= len(delays) ||
			!errors.As(err, &p) || p.Op != "lstat" || p.Path != ownerstorage.MountPath(v.SpaceID) ||
			(!errors.Is(p.Err, syscall.EACCES) && !errors.Is(p.Err, syscall.ESTALE)) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delays[l.retries]):
			l.retries++
		}
	}
}

// The user can replace the shortcut in their home but cannot change another
// owner's targets or cause a privileged write through the shortcut.
func (l *OwnerVolumeLinker) Link(ctx context.Context, account domain.ComputeAccount, volumes []domain.OwnerVolume, build *domain.BuildVolume) error {
	if account.Status != domain.UserStatusActive {
		return nil
	}
	a, err := automaticAccount(DefaultStateDirectory, account.Identity)
	if err != nil {
		return err
	}
	viewRoot := filepath.Join(DefaultStateDirectory, "shares")
	if err := ensureRootDirectory(viewRoot, 0711); err != nil {
		return err
	}
	view := filepath.Join(viewRoot, account.Identity.OwnerID)
	if err := ensureRootDirectory(view, 0755); err != nil {
		return err
	}
	want := map[string]bool{}
	names := map[string]string{}
	var failures []error
	if build != nil && build.Ready {
		if err := ownerstorage.VerifyBuildRoot(*build); err != nil {
			failures = append(failures, err)
		} else if err := updateBuildLink(view, build.LocalPath()); err != nil {
			return err
		} else {
			want["Build"], names["Build"] = true, "Build"
		}
	}
	for _, v := range volumes {
		if v.ProvisionOnly {
			continue
		}
		if err := l.verify(ctx, v, ownerstorage.VerifyMount); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failures = append(failures, fmt.Errorf("verify %s: %w", v.SpaceID, err))
			continue
		}
		if v.Build && !want["Build"] {
			target := filepath.Join(ownerstorage.MountPath(v.SpaceID), "Build")
			info, err := os.Lstat(target)
			if err != nil {
				return err
			}
			if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Sys().(*syscall.Stat_t).Gid != domain.BuildWriterGID {
				return errors.New("unmanaged shared Build directory")
			}
			if err := updateBuildLink(view, target); err != nil {
				return err
			}
			want["Build"] = true
			names["Build"] = "Build"
		}
		if account.StorageLimitBytes < 0 {
			continue
		}
		target := ownerstorage.DataPath(v.SpaceID, account.Identity.OwnerID)
		probe := exec.CommandContext(ctx, "/usr/bin/test", "-d", target)
		probe.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: account.Identity.UID, Gid: domain.ComputeGID}}
		if err := probe.Run(); err != nil {
			failures = append(failures, fmt.Errorf("owner directory unavailable for %s: %w", v.SpaceID, err))
			continue
		}
		if err := ensureVolumeLink(filepath.Join(view, v.SpaceID), target); err != nil {
			return err
		}
		want[v.SpaceID] = true
		if v.Name != "Build" && domain.ValidHomeShareName(v.Name) {
			if _, exists := names[v.Name]; exists {
				names[v.Name] = "" // ambiguous on an older installation
			} else {
				names[v.Name] = v.SpaceID
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(view)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if want[e.Name()] {
			continue
		}
		if e.Type()&os.ModeSymlink == 0 || !domain.ValidInteractiveID(e.Name()) {
			return errors.New("unexpected entry in managed shared directory")
		}
		if err := os.Remove(filepath.Join(view, e.Name())); err != nil {
			return err
		}
	}
	addUnnamedHomeShares(names, want)
	failures = append(failures, syncNamedVolumeLinks(a.WorkDirectory, view, names))
	return errors.Join(failures...)
}

// Older volumes can lack a usable, unique display name. Keep them accessible
// by ID when retiring the legacy aggregate shortcut.
func addUnnamedHomeShares(names map[string]string, volumes map[string]bool) {
	named := make(map[string]bool, len(names))
	for _, id := range names {
		named[id] = true
	}
	var missing []string
	for id := range volumes {
		if !named[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	for _, id := range missing {
		name := id
		for suffix := 2; ; suffix++ {
			if _, used := names[name]; !used && domain.ValidHomeShareName(name) {
				names[name] = id
				break
			}
			name = fmt.Sprintf("%s-%d", id, suffix)
		}
	}
}

// A home entry points through the protected per-account view so dropping a
// volume from the plan revokes the target even for a retained user shortcut.
func syncNamedVolumeLinks(home, view string, names map[string]string) error {
	// Inspect only symlinks created by this service and targeting this exact
	// owner's protected view. Existing user files and shortcuts take precedence.
	entries, err := os.ReadDir(home)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 || (e.Name() != "Shared" && !domain.ValidHomeShareName(e.Name())) {
			continue
		}
		path := filepath.Join(home, e.Name())
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink == 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			continue
		}
		target, err := os.Readlink(path)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.EINVAL) {
			continue
		}
		if err != nil {
			return err
		}
		id := filepath.Base(target)
		legacy := e.Name() == "Shared" && target == view
		stale := domain.ValidInteractiveID(id) && target == filepath.Join(view, id) && names[e.Name()] != id && e.Name() != "Shared"
		if !legacy && !stale {
			continue
		}
		if err := retireHomeLink(path, filepath.Dir(view), info); err != nil {
			return err
		}
	}
	for name, id := range names {
		if id == "" {
			continue
		}
		if err := os.Symlink(filepath.Join(view, id), filepath.Join(home, name)); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

// Move the entry under a protected parent before checking its inode again.
// If the owner replaced it concurrently, put the replacement back intact.
func retireHomeLink(path, parent string, expected os.FileInfo) error {
	tmp, err := os.MkdirTemp(parent, ".home-link-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	saved := filepath.Join(tmp, "entry")
	if err := os.Rename(path, saved); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	actual, err := os.Lstat(saved)
	if err != nil {
		return err
	}
	if os.SameFile(actual, expected) {
		return os.Remove(saved)
	}
	if err := unix.Renameat2(unix.AT_FDCWD, saved, unix.AT_FDCWD, path, unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("concurrently moved home entry preserved at %s: %w", saved, err)
	}
	return nil
}

// The view is root-owned. Replace only a link to the previous managed Build directory.
func updateBuildLink(view, target string) error {
	link := filepath.Join(view, "Build")
	old, err := os.Readlink(link)
	if err == nil && old != target {
		if filepath.Base(old) != "Build" || filepath.Dir(filepath.Dir(old)) != ownerstorage.MountDirectory {
			return errors.New("unexpected managed Build link")
		}
		// Publish the new target without a window where existing shells lose
		// ~/Build. The staging directory is on the same protected filesystem.
		tmp, err := os.MkdirTemp(filepath.Dir(view), ".build-link-")
		if err != nil {
			return err
		}
		defer os.Remove(tmp)
		next := filepath.Join(tmp, "next")
		if err := os.Symlink(target, next); err != nil {
			return err
		}
		defer os.Remove(next)
		return os.Rename(next, link)
	}
	return ensureVolumeLink(link, target)
}

func ensureVolumeLink(link, target string) error {
	if err := os.Symlink(target, link); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	current, err := os.Readlink(link)
	if err != nil || current != target {
		return fmt.Errorf("shared link destination is occupied: %s", link)
	}
	return nil
}

type computeMount struct{ device, root, path, kind string }

func parseComputeMounts(raw string) ([]computeMount, error) {
	var mounts []computeMount
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		fields := strings.Fields(left)
		fs := strings.Fields(right)
		if !ok || len(fields) < 6 || len(fs) < 3 {
			return nil, errors.New("invalid kernel mount table")
		}
		mounts = append(mounts, computeMount{fields[2], unescape.Replace(fields[3]), unescape.Replace(fields[4]), fs[0]})
	}
	return mounts, nil
}

func beneath(base, path string) bool {
	return base == "/" || path == base || strings.HasPrefix(path, base+"/")
}

// Map registered paths back through bind mounts to every visible alias. Hide
// all other NFS mounts from automatic accounts, including older all_squash
// mounts that identify every caller as the same task user.
func computeHiddenPaths(legacy []string, native map[string]bool, mounts []computeMount) ([]string, error) {
	hide := map[string]bool{}
	for _, p := range legacy {
		hide[p] = true
		var best computeMount
		for _, m := range mounts {
			if beneath(m.path, p) && len(m.path) >= len(best.path) {
				best = m
			}
		}
		if best.path == "" {
			return nil, errors.New("shared path mount unavailable")
		}
		rel, err := filepath.Rel(best.path, p)
		if err != nil {
			return nil, err
		}
		backing := filepath.Join(best.root, rel)
		for _, m := range mounts {
			if m.device != best.device {
				continue
			}
			if beneath(m.root, backing) {
				rel, err := filepath.Rel(m.root, backing)
				if err != nil {
					return nil, err
				}
				hide[filepath.Join(m.path, rel)] = true
			} else if beneath(backing, m.root) {
				hide[m.path] = true
			}
		}
	}
	for _, m := range mounts {
		if (m.kind == "nfs" || m.kind == "nfs4") && !native[m.path] {
			hide[m.path] = true
		}
	}
	var paths []string
	for p := range hide {
		if !safeManagedPath(p) {
			return nil, fmt.Errorf("cannot mask shared path %q", p)
		}
		for n := range native {
			if beneath(p, n) {
				return nil, errors.New("native volume overlaps a legacy shared path")
			}
		}
		paths = append(paths, "-"+p)
	}
	sort.Strings(paths)
	return paths, nil
}

func (manager *NodeManager) computeVolumePaths(identity domain.InteractiveIdentity) (writable, hidden, readOnly []string, err error) {
	var policy computeStoragePolicy
	if err := readJSON(filepath.Join(manager.directory, "accounts", "storage-policy.json"), &policy); err != nil {
		return nil, nil, nil, err
	}
	native := map[string]bool{}
	masked := slices.Clone(policy.Legacy)
	for _, v := range policy.Volumes {
		p := ownerstorage.MountPath(v.SpaceID)
		if v.ProvisionOnly || ownerstorage.VerifyMount(v) != nil {
			masked = append(masked, p)
			continue
		}
		native[p] = true
		writable = append(writable, p)
		if !v.Build || policy.Admins[identity.OwnerID] != identity.UID {
			readOnly = append(readOnly, "-"+filepath.Join(p, "Build"))
		}
	}
	if v := policy.Build; v != nil && v.Ready {
		if err := ownerstorage.VerifyBuildRoot(*v); err != nil {
			return nil, nil, nil, err
		}
		p := v.LocalPath()
		native[p] = true
		if policy.Admins[identity.OwnerID] == identity.UID {
			writable = append(writable, p)
			if v.Source && v.LegacyOwnerID != "" {
				// Both paths refer to the same files. systemd must agree on
				// their access when it builds this account's mount namespace.
				readOnly = slices.DeleteFunc(readOnly, func(s string) bool { return s == "-"+filepath.Join(ownerstorage.MountPath(v.LegacyOwnerID), "Build") })
			}
		} else {
			readOnly = append(readOnly, p)
		}
	}
	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, nil, nil, err
	}
	mounts, err := parseComputeMounts(string(raw))
	if err != nil {
		return nil, nil, nil, err
	}
	hidden, err = computeHiddenPaths(masked, native, mounts)
	return writable, hidden, readOnly, err
}
