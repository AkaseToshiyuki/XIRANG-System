package nodepower

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type Repository interface {
	GetPowerBatch(context.Context, string) (domain.NodePowerBatch, error)
	PutPowerBatch(context.Context, domain.NodePowerBatch, []domain.AuditEvent, bool) error
}

type nodes interface {
	ListNodes(context.Context) ([]domain.Node, error)
}

type stream interface {
	EnqueueTransient(string, *xirangv1.ControlMessage) error
	ForgetTransient(string, string)
}

type Service struct {
	repo               Repository
	nodes              nodes
	stream             stream
	controllerHostname string
	mu                 sync.Mutex
	now                func() time.Time
}

func New(repo Repository, nodes nodes, stream stream, controllerHostname string) *Service {
	return &Service{repo: repo, nodes: nodes, stream: stream, controllerHostname: controllerHostname, now: time.Now}
}

type Request struct {
	RequestID string   `json:"requestId"`
	Action    string   `json:"action"`
	NodeIDs   []string `json:"nodeIds"`
	Confirmed bool     `json:"confirmed"`
}

func (s *Service) Get(ctx context.Context, id string) (domain.NodePowerBatch, error) {
	batch, err := s.repo.GetPowerBatch(ctx, id)
	if err == nil && !s.now().Before(batch.ExpiresAt) {
		for i := range batch.Targets {
			switch batch.Targets[i].Status {
			case "pending":
				batch.Targets[i].Status = "unknown"
			case "waiting":
				batch.Targets[i].Status = "skipped"
			}
		}
	}
	return batch, err
}

func (s *Service) Submit(ctx context.Context, req Request, actor domain.Principal) (domain.NodePowerBatch, error) {
	var batch domain.NodePowerBatch
	if actor.Role != "admin" || actor.Subject == "" {
		return batch, identity.ErrForbidden
	}
	if !req.Confirmed || !requestIDPattern.MatchString(req.RequestID) || (req.Action != "reboot" && req.Action != "poweroff") || len(req.NodeIDs) == 0 {
		return batch, fmt.Errorf("%w: confirm an action and its target nodes", identity.ErrInvalid)
	}
	ids := slices.Clone(req.NodeIDs)
	slices.Sort(ids)
	for i, id := range ids {
		if id == "" || len(id) > 256 || i > 0 && ids[i-1] == id {
			return batch, identity.ErrInvalid
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prior, err := s.Get(ctx, req.RequestID)
	if err == nil {
		if prior.Actor != actor.Subject || prior.Action != req.Action || len(prior.Targets) != len(ids) {
			return batch, identity.ErrConflict
		}
		for i, target := range prior.Targets {
			if target.NodeID != ids[i] {
				return batch, identity.ErrConflict
			}
		}
		return prior, nil
	}
	if !errors.Is(err, identity.ErrNotFound) {
		return batch, err
	}
	items, err := s.nodes.ListNodes(ctx)
	if err != nil {
		return batch, err
	}
	byID := make(map[string]domain.Node, len(items))
	for _, node := range items {
		byID[node.ID] = node
	}
	now := s.now().UTC()
	batch = domain.NodePowerBatch{ID: req.RequestID, Action: req.Action, Actor: actor.Subject, CreatedAt: now, ExpiresAt: now.Add(Lifetime)}
	for _, id := range ids {
		node, ok := byID[id]
		if !ok {
			return domain.NodePowerBatch{}, identity.ErrNotFound
		}
		controller := node.ControllerActive || node.ManagementPanelStatus == "controller" || node.Name != "" && node.Name == s.controllerHostname
		target := domain.NodePowerTarget{NodeID: id, Status: "pending", Controller: controller}
		switch {
		case node.CertificateRevokedAt != nil || (node.Status != domain.NodeStatusReady && node.Status != domain.NodeStatusCordoned && node.Status != domain.NodeStatusDraining):
			target.Status, target.Message = "failed", "unavailable"
		case !slices.Contains(node.Capabilities, Capability):
			target.Status, target.Message = "failed", "unsupported"
		case controller && len(ids) > 1:
			target.Status = "waiting"
		}
		batch.Targets = append(batch.Targets, target)
	}
	events := make([]domain.AuditEvent, 0, len(ids))
	for _, target := range batch.Targets {
		events = append(events, audit(batch, target, actor, now))
	}
	if err := s.repo.PutPowerBatch(ctx, batch, events, true); err != nil {
		return batch, err
	}
	// The accepted request survives closing the browser. A silent Agent may
	// keep heartbeating without acknowledging; release its queue slot at expiry.
	dispatchCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), batch.ExpiresAt)
	defer cancel()
	queue, commandID := s.stream, CommandID(batch.ID)
	time.AfterFunc(time.Until(batch.ExpiresAt), func() {
		for _, id := range ids {
			queue.ForgetTransient(id, commandID)
		}
	})
	var failures []domain.AuditEvent
	for i, target := range batch.Targets {
		if target.Status == "pending" && !s.enqueue(batch, i) {
			batch.Targets[i].Status, batch.Targets[i].Message = "failed", "stream_unavailable"
			failures = append(failures, audit(batch, batch.Targets[i], systemActor(), s.now()))
		}
	}
	if len(failures) > 0 {
		if err := s.repo.PutPowerBatch(dispatchCtx, batch, failures, false); err != nil {
			return batch, err
		}
	}
	err = s.releaseControllers(dispatchCtx, &batch)
	return batch, err
}

func (s *Service) enqueue(batch domain.NodePowerBatch, i int) bool {
	now := s.now()
	if !now.Before(batch.ExpiresAt) {
		return false
	}
	id := batch.Targets[i].NodeID
	action := xirangv1.NodePowerCommand_ACTION_REBOOT
	if batch.Action == "poweroff" {
		action = xirangv1.NodePowerCommand_ACTION_POWEROFF
	}
	message := &xirangv1.ControlMessage{MessageId: CommandID(batch.ID), SentAt: timestamppb.New(now), Payload: &xirangv1.ControlMessage_NodePower{NodePower: &xirangv1.NodePowerCommand{NodeId: id, Action: action, ExpiresAt: timestamppb.New(batch.ExpiresAt)}}}
	return s.stream.EnqueueTransient(id, message) == nil
}

func (s *Service) Confirm(ctx context.Context, nodeID, commandID string, accepted bool, reason string) error {
	id := RequestID(commandID)
	if id == "" {
		return identity.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	batch, err := s.repo.GetPowerBatch(ctx, id)
	if err != nil {
		return err
	}
	for i := range batch.Targets {
		target := &batch.Targets[i]
		if target.NodeID != nodeID {
			continue
		}
		if target.Status != "pending" {
			return nil
		}
		switch {
		case accepted:
			target.Status = "scheduled"
		case reason == UnknownOutcome:
			target.Status, target.Message = "unknown", ""
		default:
			target.Status = "failed"
			if reason == "unsupported" || reason == "expired" || reason == "journal_unavailable" || reason == "systemd_rejected" {
				target.Message = reason
			} else {
				target.Message = "rejected"
			}
		}
		actor := domain.Principal{Subject: nodeID, AuthMethod: "agent"}
		if err := s.repo.PutPowerBatch(ctx, batch, []domain.AuditEvent{audit(batch, *target, actor, s.now())}, false); err != nil {
			return err
		}
		return s.releaseControllers(ctx, &batch)
	}
	return identity.ErrForbidden
}

// Persist the dispatch decision before publishing to the current stream. Reads and
// controller restart never redeliver a power request, including an ambiguous one.
func (s *Service) releaseControllers(ctx context.Context, batch *domain.NodePowerBatch) error {
	blocked := !s.now().Before(batch.ExpiresAt)
	pending := false
	for _, target := range batch.Targets {
		if target.Controller {
			continue
		}
		switch target.Status {
		case "scheduled":
		case "pending":
			pending = true
		default:
			blocked = true
		}
	}
	if pending && !blocked {
		return nil
	}
	for i := range batch.Targets {
		target := &batch.Targets[i]
		if target.Status != "waiting" {
			continue
		}
		target.Status = "pending"
		if blocked {
			target.Status, target.Message = "skipped", "peer_unconfirmed"
		}
		if err := s.repo.PutPowerBatch(ctx, *batch, []domain.AuditEvent{audit(*batch, *target, systemActor(), s.now())}, false); err != nil {
			return err
		}
		if !blocked && !s.enqueue(*batch, i) {
			target.Status, target.Message = "failed", "stream_unavailable"
			if err := s.repo.PutPowerBatch(ctx, *batch, []domain.AuditEvent{audit(*batch, *target, systemActor(), s.now())}, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func systemActor() domain.Principal {
	return domain.Principal{Subject: "controller", AuthMethod: "system"}
}
func audit(batch domain.NodePowerBatch, target domain.NodePowerTarget, actor domain.Principal, now time.Time) domain.AuditEvent {
	return domain.AuditEvent{ID: "audit_power_" + batch.ID + "_" + target.NodeID + "_" + target.Status, ActorType: actor.AuthMethod, ActorID: actor.Subject, Action: "node.power." + batch.Action, TargetKind: "node", TargetID: target.NodeID, Outcome: target.Status, OccurredAt: now.UTC(), Details: map[string]string{"requestId": batch.ID, "requestedBy": batch.Actor, "reason": target.Message}}
}
