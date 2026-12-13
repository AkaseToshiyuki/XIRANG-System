package ownerstorage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/xirang-grid/xirang/internal/domain"
)

// LegacyOwnersDigest binds a checked source preparation to the control plane's
// exact legacy ownership index at activation. JSON sorts map keys.
func LegacyOwnersDigest(index map[string]domain.SharedFileOwner) string {
	if index == nil {
		index = map[string]domain.SharedFileOwner{}
	}
	raw, _ := json.Marshal(index)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

type LegacyPlan struct {
	SpaceID      string                            `json:"spaceId"`
	SourcePath   string                            `json:"registeredSourcePath"`
	LegacyOwners map[string]domain.SharedFileOwner `json:"legacyOwners"`
	Entries      []LegacyEntry                     `json:"entries"`
}

type LegacyEntry struct {
	Path      string `json:"path"`
	OwnerID   string `json:"ownerId,omitempty"`
	UID       uint32 `json:"computeUid,omitempty"`
	Directory bool   `json:"directory,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Review    string `json:"review,omitempty"`
}
