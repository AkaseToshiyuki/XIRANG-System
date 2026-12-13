// Package nodepower manages explicit administrator requests for graceful host power actions.
package nodepower

import (
	"regexp"
	"strings"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
)

const Capability = "node-power-v1"
const Lifetime = 45 * time.Second
const UnknownOutcome = "power_outcome_unknown"

var requestIDPattern = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

func CommandID(requestID string) string { return "power_" + requestID }

func RequestID(commandID string) string {
	id, ok := strings.CutPrefix(commandID, "power_")
	if !ok || !requestIDPattern.MatchString(id) {
		return ""
	}
	return id
}

func ValidCommand(nodeID string, msg *xirangv1.ControlMessage, now time.Time) bool {
	cmd := msg.GetNodePower()
	if cmd == nil || nodeID == "" || cmd.NodeId != nodeID || RequestID(msg.MessageId) == "" || cmd.ExpiresAt == nil || cmd.ExpiresAt.CheckValid() != nil {
		return false
	}
	left := cmd.ExpiresAt.AsTime().Sub(now)
	return left > 0 && left <= Lifetime+5*time.Second && (cmd.Action == xirangv1.NodePowerCommand_ACTION_REBOOT || cmd.Action == xirangv1.NodePowerCommand_ACTION_POWEROFF)
}
