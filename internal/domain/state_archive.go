package domain

import (
	"io/fs"
	"strings"
	"time"
	"unicode"
)

const DefaultStateLimit int64 = 30 << 30
const StateArchiveDays = 30

type StateArchivePolicy struct {
	LimitBytes int64  `json:"limitBytes"`
	SpaceID    string `json:"spaceId"`
	Directory  string `json:"directory"`
}

func (p StateArchivePolicy) Valid() bool {
	if p.LimitBytes < 1<<30 || p.SpaceID != "" && !ValidInteractiveID(p.SpaceID) {
		return false
	}
	if p.Directory == "" {
		return true
	}
	if len(p.Directory) > 512 || !fs.ValidPath(p.Directory) || strings.Contains(p.Directory, "\\") || strings.IndexFunc(p.Directory, unicode.IsControl) >= 0 {
		return false
	}
	for _, part := range strings.Split(p.Directory, "/") {
		if part == "." || strings.HasPrefix(part, ".") || len(part) > 128 {
			return false
		}
	}
	return true
}

type StateArchiveSpace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type StateArchiveStatus struct {
	StateArchivePolicy
	RetentionDays    int                 `json:"retentionDays"`
	UsedBytes        int64               `json:"usedBytes"`
	FileBytes        int64               `json:"fileBytes"`
	Status           string              `json:"status"`
	Message          string              `json:"message,omitempty"`
	EffectiveSpaceID string              `json:"effectiveSpaceId,omitempty"`
	Spaces           []StateArchiveSpace `json:"spaces"`
	LastRunAt        *time.Time          `json:"lastRunAt,omitempty"`
	LastArchivedAt   *time.Time          `json:"lastArchivedAt,omitempty"`
	LastBatchRecords int                 `json:"lastBatchRecords,omitempty"`
}
