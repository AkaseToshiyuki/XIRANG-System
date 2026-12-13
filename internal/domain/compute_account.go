package domain

import (
	"fmt"
	"strings"
)

const ComputeGroup = "XIRANG"
const ComputeGID uint32 = 1_000_000_000
const MaxComputeUID uint32 = 1_099_999_999
const BuildWriterGroup = "XIRANG-Build"
const BuildWriterGID uint32 = MaxComputeUID + 1

// ComputeUsername fits the portable 32-byte login-name limit. The UID suffix
// makes a shortened or transformed panel name distinct from another account.
func (user User) ComputeUsername() string {
	base := "XIRANG-" + user.Username
	if len(base) <= 32 && !strings.Contains(base, ".") && !strings.Contains(base, "-U") {
		return base
	}
	suffix := fmt.Sprintf("-U%d", user.ComputeUID)
	base = strings.ReplaceAll(base, ".", "_")
	if len(base)+len(suffix) > 32 {
		base = base[:32-len(suffix)]
	}
	return base + suffix
}

// A node receives actions keyed by immutable owner, together with the exact
// Unix identity it must verify before acknowledging provisioning.
type ComputeAccount struct {
	BuildAdmin        bool                `json:"buildAdmin,omitempty"`
	PurgeRetiredData  bool                `json:"purgeRetiredData,omitempty"`
	Identity          InteractiveIdentity `json:"identity"`
	Status            UserStatus          `json:"status"`
	StorageLimitBytes int64               `json:"storageLimitBytes,omitempty"`
	NeedsBinding      bool                `json:"needsBinding,omitempty"`
	CanRemove         bool                `json:"canRemove,omitempty"`
}

// BuildVolume is the shared software tree. It is never a personal quota volume.
type BuildVolume struct {
	SpaceID          string `json:"spaceId"`
	SourcePath       string `json:"sourcePath"`
	MountPath        string `json:"mountPath"`
	Source           bool   `json:"source,omitempty"`
	Ready            bool   `json:"ready,omitempty"`
	LegacyOwnerID    string `json:"legacyOwnerId,omitempty"`
	LegacyGeneration string `json:"legacyGeneration,omitempty"`
}

func (v BuildVolume) LocalPath() string {
	if v.Source {
		return v.SourcePath
	}
	return v.MountPath
}

type ComputeAccountPlan struct {
	BuildVolume  *BuildVolume     `json:"buildVolume,omitempty"`
	NodeID       string           `json:"nodeId"`
	LegacyPaths  []string         `json:"legacyPaths,omitempty"`
	OwnerVolumes []OwnerVolume    `json:"ownerVolumes,omitempty"`
	Accounts     []ComputeAccount `json:"accounts"`
}

func (user User) ComputeIdentity(nodeID string) InteractiveIdentity {
	return InteractiveIdentity{Automatic: true, Enabled: true, OwnerID: user.ID, NodeID: nodeID,
		Username: user.ComputeUsername(), UID: user.ComputeUID, GID: ComputeGID, Revision: 1}
}
