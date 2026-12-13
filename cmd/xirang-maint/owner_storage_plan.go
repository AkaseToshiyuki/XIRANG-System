package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
	"go.etcd.io/bbolt"
)

// Read an already verified controller backup and a separately supplied volume
// snapshot. Never infer panel ownership from the anonymous NFS UID. A plan is
// an inventory; generating one performs no filesystem or database mutation.
func inventoryOwnerStorage(backupDir, spaceID, snapshot string) (ownerstorage.LegacyPlan, error) {
	plan := ownerstorage.LegacyPlan{SpaceID: spaceID}
	db, err := bbolt.Open(filepath.Join(backupDir, "xirang.db"), 0400, &bbolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return plan, err
	}
	defer db.Close()
	var space domain.SharedSpace
	users := map[string]domain.User{}
	err = db.View(func(tx *bbolt.Tx) error {
		spaces, accounts := tx.Bucket([]byte("shared_spaces")), tx.Bucket([]byte("users"))
		if spaces == nil || accounts == nil {
			return fmt.Errorf("backup has no shared space or user index")
		}
		raw := spaces.Get([]byte(spaceID))
		if raw == nil {
			return fmt.Errorf("shared space does not exist")
		}
		if err := json.Unmarshal(raw, &space); err != nil {
			return err
		}
		return accounts.ForEach(func(_, raw []byte) error {
			var record struct {
				User domain.User `json:"user"`
			}
			if err := json.Unmarshal(raw, &record); err != nil {
				return err
			}
			users[record.User.ID] = record.User
			return nil
		})
	})
	if err != nil {
		return plan, err
	}
	plan.SourcePath = space.SourcePath
	plan.LegacyOwners = space.FileOwners
	root, err := os.OpenRoot(snapshot)
	if err != nil {
		return plan, err
	}
	defer root.Close()
	rootInfo, err := root.Stat(".")
	if err != nil {
		return plan, err
	}
	dev := rootInfo.Sys().(*syscall.Stat_t).Dev
	seen := map[string]bool{}
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		stat := info.Sys().(*syscall.Stat_t)
		item := ownerstorage.LegacyEntry{Path: path, Directory: info.IsDir(), Bytes: info.Size()}
		owner, tracked := space.FileOwners[path]
		user, known := users[owner.ID]
		item.OwnerID = owner.ID
		item.UID = user.ComputeUID
		seen[path] = true
		switch {
		case path == ".xirang" || strings.HasPrefix(path, ".xirang/"):
			item.Review = "cluster managed data"
		case stat.Dev != dev:
			item.Review = "nested filesystem"
		case !info.IsDir() && !info.Mode().IsRegular():
			item.Review = "link or special file"
		case info.Mode().IsRegular() && stat.Nlink != 1:
			item.Review = "hard links"
		case !tracked:
			item.Review = "no panel owner"
		case !known || !domain.ValidInteractiveID(owner.ID):
			item.Review = "unknown panel owner"
		case info.IsDir() != owner.Directory:
			item.Review = "file type differs from ownership index"
		case user.ComputeUID <= domain.ComputeGID || user.ComputeUID > domain.MaxComputeUID:
			item.Review = "compute UID assignment pending"
		case user.Status == domain.UserStatusRetired:
			item.Review = "retired owner; retain offline"
		}
		if item.Review == "" && !item.Directory {
			file, err := root.Open(path)
			if err != nil {
				return err
			}
			digest := sha256.New()
			_, readErr := io.Copy(digest, file)
			after, statErr := file.Stat()
			file.Close()
			if readErr != nil || statErr != nil {
				return fmt.Errorf("verify source file %q: %v %v", path, readErr, statErr)
			}
			if !os.SameFile(info, after) || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
				return fmt.Errorf("snapshot file changed while hashing: %q", path)
			}
			item.SHA256 = hex.EncodeToString(digest.Sum(nil))
		}
		plan.Entries = append(plan.Entries, item)
		if entry.IsDir() && (stat.Dev != dev || path == ".xirang") {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return plan, err
	}
	for path, owner := range space.FileOwners {
		if !seen[path] {
			plan.Entries = append(plan.Entries, ownerstorage.LegacyEntry{Path: path, OwnerID: owner.ID, Review: "indexed path absent or excluded from snapshot"})
		}
	}
	// A tracked directory is never authority to move its entire subtree.
	// Mark it for individual handling when descendants have another owner.
	directories := make(map[string]*ownerstorage.LegacyEntry)
	for i := range plan.Entries {
		item := &plan.Entries[i]
		if item.Directory {
			directories[item.Path] = item
		}
	}
	for _, item := range plan.Entries {
		for parent := filepath.Dir(item.Path); parent != "." && parent != "/"; parent = filepath.Dir(parent) {
			if dir := directories[parent]; dir != nil && dir.Review == "" && dir.OwnerID != item.OwnerID {
				dir.Review = "mixed or untracked descendants; inspect entries separately"
			}
		}
	}
	sort.Slice(plan.Entries, func(i, j int) bool { return plan.Entries[i].Path < plan.Entries[j].Path })
	return plan, nil
}
