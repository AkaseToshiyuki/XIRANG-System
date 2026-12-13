// Package ownerstorage verifies the independently mounted per-owner data tree.
package ownerstorage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

const MountDirectory = "/srv/xirang/owner-spaces"

// PublicDirectory contains only explicitly published administrator-managed folders.
const PublicDirectory = ".xirang-public"

func ValidPublicFolder(name string) bool {
	return name != "" && name == strings.TrimSpace(name) && len(name) <= 255 &&
		!strings.HasPrefix(name, ".") && !strings.EqualFold(name, "Build") &&
		!strings.ContainsAny(name, "/\\") && strings.IndexFunc(name, unicode.IsControl) < 0
}

const Marker = ".xirang-owner-volume"

func ValidGeneration(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 16 && strings.ToLower(value) == value
}

func MountPath(id string) string { return filepath.Join(MountDirectory, id) }

// Use a separate fstab ownership key even when both mounts share a server.
func MountID(id string) string {
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("owners-%x", sum[:12])
}

func DataPath(id, owner string) string { return filepath.Join(MountPath(id), owner, "data") }

func VerifyMount(volume domain.OwnerVolume) error {
	if !domain.ValidInteractiveID(volume.SpaceID) || !ValidGeneration(volume.Generation) {
		return errors.New("invalid owner volume identity")
	}
	path := MountPath(volume.SpaceID)
	for p := path; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
			return errors.New("untrusted owner volume path")
		}
		if p == path && info.Mode().Perm()&0044 != 0 {
			return errors.New("owner volume root permits directory listing")
		}
		if p == "/" {
			break
		}
	}
	var mount, parent unix.Statx_t
	for p, result := range map[string]*unix.Statx_t{path: &mount, filepath.Dir(path): &parent} {
		if err := unix.Statx(unix.AT_FDCWD, p, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, result); err != nil {
			return err
		}
		if result.Mask&unix.STATX_MNT_ID == 0 {
			return errors.New("mount identity unavailable")
		}
	}
	if mount.Mnt_id == parent.Mnt_id {
		return errors.New("owner volume mount is absent")
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return err
	}
	if fs.Type != unix.EXT4_SUPER_MAGIC && fs.Type != unix.XFS_SUPER_MAGIC && (volume.Source || fs.Type != unix.NFS_SUPER_MAGIC) {
		return errors.New("unsupported owner volume filesystem")
	}
	marker := filepath.Join(path, Marker)
	info, err := os.Lstat(marker)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 || info.Size() > 256 {
		return errors.New("unsafe owner volume marker")
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		return err
	}
	if string(data) != volume.SpaceID+" "+volume.Generation+"\n" {
		return errors.New("wrong owner volume generation")
	}
	return nil
}
