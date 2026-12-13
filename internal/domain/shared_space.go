package domain

import (
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type SharedSpaceTarget string

const (
	DefaultSpaceID                            = "share_default"
	BuildSpaceID                              = "share_build"
	SharedSpacePurposeBuild                   = "build"
	SharedSpaceAll          SharedSpaceTarget = "all"
	SharedSpaceGroup        SharedSpaceTarget = "group"
	SharedSpaceNodes        SharedSpaceTarget = "nodes"
)

type SharedSpaceNodeResult struct {
	MountCheckedAt     int64  `json:"mountCheckedAt,omitempty"`
	NodeID             string `json:"nodeId"`
	Status             string `json:"status"`
	Message            string `json:"message,omitempty"`
	OwnerGeneration    string `json:"ownerGeneration,omitempty"`
	SourceAddress      string `json:"sourceAddress,omitempty"`
	ClientAddress      string `json:"clientAddress,omitempty"`
	NetworkInterface   string `json:"networkInterface,omitempty"`
	OwnerClientAddress string `json:"ownerClientAddress,omitempty"`
}

type SharedFileOwner struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	SizeBytes uint64 `json:"sizeBytes,omitempty"`
	Directory bool   `json:"directory,omitempty"`
}

type SharedFile struct {
	Executable  bool      `json:"executable,omitempty"`
	Path        string    `json:"path"`
	Name        string    `json:"name"`
	Directory   bool      `json:"directory"`
	SizeBytes   uint64    `json:"sizeBytes"`
	ModifiedAt  time.Time `json:"modifiedAt"`
	Owner       string    `json:"owner"`
	OwnedByUser bool      `json:"ownedByUser"`
}

type SharedSpace struct {
	Primary                  bool                       `json:"primary,omitempty"`
	Purpose                  string                     `json:"purpose,omitempty"`
	BuildParentID            string                     `json:"buildParentId,omitempty"`
	ID                       string                     `json:"id"`
	Name                     string                     `json:"name"`
	SourceNodeID             string                     `json:"sourceNodeId"`
	SourcePath               string                     `json:"sourcePath"`
	MountPath                string                     `json:"mountPath"`
	Target                   SharedSpaceTarget          `json:"target"`
	TargetGroup              string                     `json:"targetGroup,omitempty"`
	TargetNodeIDs            []string                   `json:"targetNodeIds,omitempty"`
	Status                   string                     `json:"status"`
	Results                  []SharedSpaceNodeResult    `json:"results,omitempty"`
	UsedBytes                uint64                     `json:"usedBytes"`
	AvailableBytes           uint64                     `json:"availableBytes,omitempty"`
	TotalBytes               uint64                     `json:"totalBytes,omitempty"`
	CapacityObservedAt       *time.Time                 `json:"capacityObservedAt,omitempty"`
	CapacityError            string                     `json:"capacityError,omitempty"`
	QuotaBytes               uint64                     `json:"quotaBytes"`
	QuotaStatus              string                     `json:"quotaStatus,omitempty"`
	QuotaEnforcedBytes       uint64                     `json:"quotaEnforcedBytes"`
	QuotaAllocatedBytes      uint64                     `json:"quotaAllocatedBytes"`
	QuotaSharedWith          string                     `json:"quotaSharedWith,omitempty"`
	QuotaError               string                     `json:"quotaError,omitempty"`
	DirectoryUsageObservedAt *time.Time                 `json:"directoryUsageObservedAt,omitempty"`
	BackingFilesystem        *SharedBackingFilesystem   `json:"-"`
	OwnerGeneration          string                     `json:"ownerGeneration,omitempty"`
	FileOwners               map[string]SharedFileOwner `json:"fileOwners,omitempty"`
	CreatedAt                time.Time                  `json:"createdAt"`
	UpdatedAt                time.Time                  `json:"updatedAt"`
}

type SharedBackingFilesystem struct {
	ID             string `json:"id"`
	AvailableBytes uint64 `json:"availableBytes"`
	TotalBytes     uint64 `json:"totalBytes"`
}

type SharedStorageSummary struct {
	UsedBytes              *uint64  `json:"usedBytes,omitempty"`
	AvailableBytes         *uint64  `json:"availableBytes,omitempty"`
	TotalBytes             *uint64  `json:"totalBytes,omitempty"`
	MissingUsageSpaceIDs   []string `json:"missingUsageSpaceIds,omitempty"`
	MissingBackingSpaceIDs []string `json:"missingBackingSpaceIds,omitempty"`
}

// PrimarySharedSpaceID also handles databases from before the primary role
// was recorded. Their Build parent, built-in default, or sole owner-managed
// volume identifies the primary. For older plain volumes use creation order.
func PrimarySharedSpaceID(spaces []SharedSpace) string {
	var first *SharedSpace
	var recorded, native string
	hasDefault, nativeCount := false, 0
	for i := range spaces {
		s := &spaces[i]
		if s.ID == BuildSpaceID {
			if s.BuildParentID != "" {
				return s.BuildParentID
			}
			continue
		}
		if s.Primary {
			recorded = s.ID
		}
		if s.ID == DefaultSpaceID {
			hasDefault = true
		}
		if s.OwnerGeneration != "" {
			native, nativeCount = s.ID, nativeCount+1
		}
		if first == nil || s.CreatedAt.Before(first.CreatedAt) || (s.CreatedAt.Equal(first.CreatedAt) && s.ID < first.ID) {
			first = s
		}
	}
	switch {
	case recorded != "":
		return recorded
	case hasDefault:
		return DefaultSpaceID
	case nativeCount == 1:
		return native
	case first != nil:
		return first.ID
	default:
		return ""
	}
}

func ProtectedSharedSpace(id, primaryID string) bool {
	return id != "" && (id == DefaultSpaceID || id == BuildSpaceID || id == primaryID)
}

// OwnerVolume identifies the separate UID-preserving mount and its root-owned
// generation marker. A provisioning-only source maintains the data directories
// and quotas until a compute mount on that node has been confirmed.
type OwnerVolume struct {
	Build            bool   `json:"build,omitempty"`
	Name             string `json:"name,omitempty"`
	SpaceID          string `json:"spaceId"`
	Generation       string `json:"generation"`
	Source           bool   `json:"source,omitempty"`
	ProvisionOnly    bool   `json:"provisionOnly,omitempty"`
	LegacySourcePath string `json:"legacySourcePath,omitempty"`
}

// ValidHomeShareName identifies visible, single-component personal home entries.
func ValidHomeShareName(name string) bool {
	return name != "" && name != "Shared" && !strings.HasPrefix(name, ".") &&
		filepath.Base(name) == name && !strings.ContainsRune(name, '/') &&
		utf8.ValidString(name) && len(name) <= 255 && strings.IndexFunc(name, unicode.IsControl) == -1
}
