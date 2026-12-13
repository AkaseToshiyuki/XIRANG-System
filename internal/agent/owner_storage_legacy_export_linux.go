package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

func isolatedLegacyExport(id, source, backing, physical, target, nativeConfig string, legacy os.FileInfo) (string, error) {
	legacyConfig := filepath.Join("/etc/exports.d", "xirang-"+id+".exports")
	config, err := readManagedSharedExport(id, source)
	if err != nil {
		return "", err
	}
	entries, err := filepath.Glob("/etc/exports.d/*.exports")
	if err != nil {
		return "", err
	}
	for _, path := range append(entries, "/etc/exports", ownerExportTable) {
		if path == legacyConfig || path == nativeConfig {
			continue
		}
		raw, err := protectedOwnerFile(path)
		if path == "/etc/exports" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		for line := range strings.SplitSeq(raw, "\n") {
			entry, _, _ := strings.Cut(line, "#")
			fields := strings.Fields(entry)
			if len(fields) == 0 {
				continue
			}
			pathField := fields[0]
			if path == ownerExportTable && (pathField == source || pathField == target) {
				continue
			}
			if err := rejectOverlappingOwnerExport(pathField, backing, physical, target, legacy); err != nil {
				return "", fmt.Errorf("%s: %w", path, err)
			}
		}
	}
	field := strings.Fields(config)[1]
	options := strings.Split(strings.TrimSuffix(strings.TrimPrefix(field, "*("), ")"), ",")
	for _, option := range options {
		if option == "crossmnt" || option == "nohide" {
			return "", errors.New("legacy export has cross-mount access enabled")
		}
	}
	options = slices.DeleteFunc(options, func(option string) bool {
		return option == "no_subtree_check" || option == "subtree_check"
	})
	return strings.Join(append(options, "subtree_check"), ","), nil
}

func rejectOverlappingOwnerExport(path, backing, physical, target string, legacy os.FileInfo) error {
	if path == "/" || !safeMountPath(path) {
		return fmt.Errorf("cannot verify isolation from NFS export %q", path)
	}
	check := func(candidate string) error {
		if pathsOverlap(candidate, backing) || pathsOverlap(candidate, physical) || pathsOverlap(candidate, target) {
			return fmt.Errorf("another NFS export overlaps the owner filesystem: %s", path)
		}
		return nil
	}
	if err := check(path); err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := check(resolved); err != nil {
		return err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	if info.Sys().(*syscall.Stat_t).Dev == legacy.Sys().(*syscall.Stat_t).Dev {
		return fmt.Errorf("another NFS export aliases the owner filesystem: %s", path)
	}
	return nil
}

func hardenLegacyExport(id, source, options string) error {
	active, err := ownerLegacyExportActive(source)
	if err != nil {
		return err
	}
	path := filepath.Join("/etc/exports.d", "xirang-"+id+".exports")
	raw, err := readManagedSharedExport(id, source)
	if err != nil {
		return err
	}
	line := fmt.Sprintf("%s *(%s)\n", source, options)
	if raw != line {
		if err := writeMountConfiguration(path, []byte(line)); err != nil {
			return err
		}
	}
	required := strings.Split(options, ",")
	if !legacyExportHardened(active, required) {
		// nfs-utils re-reads a stored empty wildcard as "*". Using the
		// canonical spelling here updates it without keeping a second entry.
		if err := runMountCommand("exportfs", "-i", "-o", options, "*:"+source); err != nil {
			return err
		}
		active, err = ownerLegacyExportActive(source)
		if err != nil {
			return err
		}
	}
	if !legacyExportHardened(active, required) {
		return errors.New("effective legacy export did not confirm subtree isolation")
	}
	return nil
}

func ownerLegacyExportActive(source string) ([]string, error) {
	raw, err := protectedOwnerFile(ownerExportTable)
	if err != nil {
		return nil, err
	}
	return parseLegacyExportEntries(raw, source)
}

func parseLegacyExportEntries(raw, source string) ([]string, error) {
	var active []string
	for line := range strings.SplitSeq(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != source {
			continue
		}
		if len(fields) != 2 || active != nil {
			return nil, errors.New("effective legacy export has conflicting client or option entries")
		}
		selector, options, opened := strings.Cut(fields[1], "(")
		options, closed := strings.CutSuffix(options, ")")
		// nfs-utils writes an empty selector for a wildcard configured by
		// exportfs :/path and '*' for the wildcard from /etc/exports.
		if !opened || !closed || selector != "" && selector != "*" || options == "" || strings.ContainsAny(options, "()") {
			return nil, errors.New("effective legacy export has conflicting client or option entries")
		}
		active = strings.Split(options, ",")
	}
	return active, nil
}

func legacyExportHardened(active, required []string) bool {
	for _, unsafe := range []string{"no_subtree_check", "crossmnt", "nohide", "no_all_squash", "no_root_squash"} {
		if slices.Contains(active, unsafe) {
			return false
		}
	}
	for _, option := range required {
		if !slices.Contains(active, option) {
			return false
		}
	}
	return true
}
