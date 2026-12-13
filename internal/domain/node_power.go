package domain

import "time"

type NodePowerBatch struct {
	ID        string            `json:"id"`
	Action    string            `json:"action"`
	Actor     string            `json:"actor"`
	CreatedAt time.Time         `json:"createdAt"`
	ExpiresAt time.Time         `json:"expiresAt"`
	Targets   []NodePowerTarget `json:"targets"`
}

type NodePowerTarget struct {
	NodeID     string `json:"nodeId"`
	Status     string `json:"status"`
	Message    string `json:"message,omitempty"`
	Controller bool   `json:"controller,omitempty"`
}
