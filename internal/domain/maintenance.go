package domain

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

var ErrMaintenance = errors.New("cluster is in maintenance mode")

const MaintenanceDrainCapability = "maintenance-drain-v1"
const MaintenanceRestorePrefix = "maintenance_restore_"

// The revision ties the Agent's idle acknowledgement to this maintenance period.
func MaintenanceCommandPrefix(revision uint64) string {
	return "maintenance_" + strconv.FormatUint(revision, 10) + "_"
}
func MaintenanceCommandRevision(commandID string) uint64 {
	value, ok := strings.CutPrefix(commandID, "maintenance_")
	if !ok {
		return 0
	}
	value, _, ok = strings.Cut(value, "_")
	if !ok {
		return 0
	}
	rev, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0
	}
	return rev
}

// Maintenance retains the mode to restore for each node changed by the controller.
type Maintenance struct {
	Active       bool                  `json:"active"`
	Revision     uint64                `json:"revision"`
	ChangedAt    time.Time             `json:"changedAt,omitzero"`
	Actor        string                `json:"actor,omitempty"`
	RestoreModes map[string]NodeStatus `json:"restoreModes,omitempty"`
}
