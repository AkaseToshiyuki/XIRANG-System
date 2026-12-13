package interactive

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type Repository interface {
	GetJob(context.Context, string) (domain.Job, error)
	GetNode(context.Context, string) (domain.Node, error)
	ListActiveJobs(context.Context) ([]domain.Job, error)
	ListJobsForOwner(context.Context, string, int) ([]domain.Job, error)
	ListActiveJobsForOwner(context.Context, string) ([]domain.Job, error)
	ListInteractiveIdentities(context.Context, string) ([]domain.InteractiveIdentity, error)
	PutInteractiveIdentity(context.Context, domain.InteractiveIdentity, uint64, domain.AuditEvent) error
	ReserveInteractive(context.Context, domain.Job, time.Time) (domain.Job, error)
	ApplyInteractiveUsage(context.Context, domain.InteractiveUsageRecord, time.Time) (domain.Job, bool, error)
	NoteInteractiveFailure(context.Context, string, string, string, time.Time) error
	RequestInteractiveEnd(context.Context, string, domain.InteractiveEndSource, time.Time) (domain.Job, bool, error)
	RequestJobCancellation(context.Context, string, string, time.Duration, time.Time) (domain.Job, bool, error)
}

type CommandQueue interface {
	Enqueue(string, *xirangv1.ControlMessage) error
	EnqueueTransient(string, *xirangv1.ControlMessage) error
	ForgetTransient(string, string)
	NodeActive(string) bool
}

type ResizeRequest struct {
	PreviousRevision uint64                `json:"previousRevision"`
	Resources        domain.ResourceVector `json:"resources"`
	ExclusiveCores   uint32                `json:"exclusiveCores,omitempty"`
}

type CreateRequest struct {
	NodeID         string                `json:"nodeId"`
	ExclusiveCores uint32                `json:"exclusiveCores,omitempty"`
	Resources      domain.ResourceVector `json:"resources"`
	TimeoutSeconds int64                 `json:"timeoutSeconds"`
	Queue          string                `json:"queue,omitempty"`
	ProjectID      string                `json:"projectId,omitempty"`
}

type AttachAuthorization struct {
	Signer       ssh.Signer `json:"-"`
	JobID        string
	AllocationID string
	Username     string
	Token        string
}

type pendingGrant struct {
	nodeID string
	result chan error
}

type Controller struct {
	repository Repository
	commands   CommandQueue
	mu         sync.Mutex
	grants     map[string]pendingGrant
	now        func() time.Time
}

func NewController(repository Repository, commands CommandQueue) *Controller {
	return &Controller{repository: repository, commands: commands, grants: map[string]pendingGrant{}, now: time.Now}
}

func (controller *Controller) Identities(ctx context.Context, actor domain.Principal, all bool) ([]domain.InteractiveIdentity, error) {
	if all {
		if actor.Role != "admin" {
			return nil, identity.ErrForbidden
		}
		return controller.repository.ListInteractiveIdentities(ctx, "")
	}
	if actor.UserID == "" {
		return []domain.InteractiveIdentity{}, nil
	}
	return controller.repository.ListInteractiveIdentities(ctx, actor.UserID)
}

func (controller *Controller) SetIdentity(ctx context.Context, actor domain.Principal, binding domain.InteractiveIdentity, previous uint64) error {
	if actor.Role != "admin" {
		return identity.ErrForbidden
	}
	if binding.Automatic || binding.Validate() != nil {
		return ErrInvalid
	}
	id, err := randomID(12)
	if err != nil {
		return err
	}
	return controller.repository.PutInteractiveIdentity(ctx, binding, previous, domain.AuditEvent{ID: "interactive_identity_" + id, ActorType: actor.AuthMethod,
		ActorID: actor.Subject, Action: "interactive.identity.updated", TargetKind: "node", TargetID: binding.NodeID, Outcome: "succeeded", OccurredAt: controller.now().UTC(),
		Details: map[string]string{"ownerId": binding.OwnerID, "username": binding.Username}})
}

func (controller *Controller) Create(ctx context.Context, actor domain.Principal, request CreateRequest) (domain.Job, error) {
	if actor.UserID == "" {
		return domain.Job{}, identity.ErrForbidden
	}
	if request.TimeoutSeconds < 0 {
		return domain.Job{}, ErrInvalid
	}
	if request.TimeoutSeconds == 0 {
		request.TimeoutSeconds = 3600
	}
	if request.TimeoutSeconds > int64(MaximumDuration/time.Second) {
		return domain.Job{}, ErrInvalid
	}
	if request.Queue == "" {
		request.Queue = "default"
	}
	if request.ProjectID == "" {
		request.ProjectID = "interactive"
	}
	if !domain.ValidInteractiveID(request.Queue) || !domain.ValidInteractiveID(request.ProjectID) {
		return domain.Job{}, ErrInvalid
	}
	bindings, err := controller.repository.ListInteractiveIdentities(ctx, actor.UserID)
	if err != nil {
		return domain.Job{}, err
	}
	var binding domain.InteractiveIdentity
	for _, candidate := range bindings {
		if candidate.NodeID == request.NodeID && candidate.Enabled {
			binding = candidate
			break
		}
	}
	if binding.OwnerID == "" {
		return domain.Job{}, identity.ErrForbidden
	}
	id, err := randomID(16)
	if err != nil {
		return domain.Job{}, err
	}
	now := controller.now().UTC()
	job := domain.Job{ID: "interactive_" + id, Kind: domain.JobKindInteractive, AssignmentID: "ia_" + id, NodeID: request.NodeID, OwnerID: actor.UserID,
		Queue: request.Queue, ProjectID: request.ProjectID, Task: domain.TaskSpec{Resources: request.Resources, Timeout: time.Duration(request.TimeoutSeconds) * time.Second},
		Interactive: &domain.InteractiveAllocation{Identity: binding, Revision: 1, ExclusiveCores: request.ExclusiveCores, ExpiresAt: now.Add(time.Duration(request.TimeoutSeconds) * time.Second)}}
	if request.Resources.Validate() != nil || request.Resources.MilliCPU <= 0 || request.Resources.MilliCPU > 1_000_000 || request.Resources.MemoryBytes < 16<<20 || request.Resources.EphemeralStorageBytes%1024 != 0 || request.ExclusiveCores > 4096 {
		return domain.Job{}, ErrInvalid
	}
	if !controller.commands.NodeActive(job.NodeID) {
		return domain.Job{}, ErrUnavailable
	}
	job, err = controller.repository.ReserveInteractive(ctx, job, now)
	if err != nil {
		return domain.Job{}, err
	}
	// The persistent reservation is the outbox. A full/failed command queue is
	// retried by Reconcile and never causes an unsafe optimistic release.
	if err := controller.enqueueStart(job); err != nil {
		_ = controller.repository.NoteInteractiveFailure(ctx, job.ID, job.NodeID, "waiting for the node control channel", now)
	}
	return controller.repository.GetJob(ctx, job.ID)
}

func (controller *Controller) List(ctx context.Context, actor domain.Principal) ([]domain.Job, error) {
	if actor.UserID == "" {
		return []domain.Job{}, nil
	}
	jobs, err := controller.repository.ListActiveJobsForOwner(ctx, actor.UserID)
	if err != nil {
		return nil, err
	}
	result := []domain.Job{}
	for _, job := range jobs {
		if job.IsInteractive() && !job.Status.Terminal() {
			result = append(result, job)
		}
	}
	return result, nil
}

func (controller *Controller) Owned(ctx context.Context, actor domain.Principal, id string) (domain.Job, error) {
	job, err := controller.repository.GetJob(ctx, id)
	if err != nil {
		return domain.Job{}, err
	}
	if actor.UserID == "" || job.OwnerID != actor.UserID || job.Interactive == nil {
		return domain.Job{}, identity.ErrForbidden
	}
	return job, nil
}

func (controller *Controller) Stop(ctx context.Context, actor domain.Principal, id string, schedulerAction bool) (domain.Job, error) {
	job, err := controller.repository.GetJob(ctx, id)
	if err != nil {
		return domain.Job{}, err
	}
	if job.Interactive == nil || (actor.Role != "admin" && (actor.UserID == "" || job.OwnerID != actor.UserID)) {
		return domain.Job{}, identity.ErrForbidden
	}
	if job.Status.Terminal() {
		return job, nil
	}
	source := domain.InteractiveEndOwner
	if actor.Role == "admin" && (schedulerAction || actor.UserID != job.OwnerID) {
		source = domain.InteractiveEndAdmin
	}
	job, _, err = controller.repository.RequestInteractiveEnd(ctx, id, source, controller.now())
	if err != nil {
		return domain.Job{}, err
	}
	if !job.Status.Terminal() {
		_ = controller.enqueueStop(job)
	}
	return job, nil
}

func (controller *Controller) PrepareAttach(ctx context.Context, actor domain.Principal, jobID string) (AttachAuthorization, error) {
	job, err := controller.Owned(ctx, actor, jobID)
	if err != nil {
		return AttachAuthorization{}, err
	}
	if job.Status.Terminal() || job.Status == domain.JobStatusCanceling || job.Interactive.Resize != nil || !job.Interactive.ExpiresAt.After(controller.now()) ||
		!controller.commands.NodeActive(job.NodeID) {
		return AttachAuthorization{}, ErrUnavailable
	}
	token, err := randomID(32)
	if err != nil {
		return AttachAuthorization{}, err
	}
	hash := sha256.Sum256([]byte(token))
	digest := hex.EncodeToString(hash[:])
	id := "interactive_grant_" + digest
	request := &xirangv1.GrantInteractive{JobId: job.ID, AllocationId: job.AssignmentID, Revision: job.Interactive.Revision, Uid: job.Interactive.Identity.UID, TokenSha256: digest,
		ExpiresAt: timestamppb.New(controller.now().Add(30 * time.Second))}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return AttachAuthorization{}, err
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		return AttachAuthorization{}, err
	}
	request.SshPublicKey = signer.PublicKey().Marshal()
	result := make(chan error, 1)
	controller.mu.Lock()
	if len(controller.grants) >= 256 {
		controller.mu.Unlock()
		return AttachAuthorization{}, ErrUnavailable
	}
	controller.grants[id] = pendingGrant{nodeID: job.NodeID, result: result}
	controller.mu.Unlock()
	defer func() {
		controller.mu.Lock()
		delete(controller.grants, id)
		controller.mu.Unlock()
		controller.commands.ForgetTransient(job.NodeID, id)
	}()
	if err := controller.enqueueStart(job); err != nil {
		return AttachAuthorization{}, err
	}
	if err := controller.commands.EnqueueTransient(job.NodeID, &xirangv1.ControlMessage{MessageId: id, SentAt: timestamppb.Now(), Payload: &xirangv1.ControlMessage_GrantInteractive{GrantInteractive: request}}); err != nil {
		return AttachAuthorization{}, err
	}
	timer := time.NewTimer(12 * time.Second)
	defer timer.Stop()
	select {
	case err := <-result:
		if err != nil {
			return AttachAuthorization{}, err
		}
	case <-ctx.Done():
		return AttachAuthorization{}, ctx.Err()
	case <-timer.C:
		return AttachAuthorization{}, ErrUnavailable
	}
	return AttachAuthorization{JobID: job.ID, AllocationID: job.AssignmentID, Username: job.Interactive.Identity.Username, Token: token, Signer: signer}, nil
}

func (controller *Controller) ConfirmInteractiveCommand(ctx context.Context, nodeID string, command *xirangv1.ControlMessage, accepted bool, reason string) error {
	if command == nil {
		return ErrInvalid
	}
	if command.GetGrantInteractive() != nil {
		controller.mu.Lock()
		pending, ok := controller.grants[command.MessageId]
		controller.mu.Unlock()
		if ok && pending.nodeID == nodeID {
			var err error
			if !accepted {
				err = ErrUnavailable
			}
			select {
			case pending.result <- err:
			default:
			}
		}
		return nil
	}
	if accepted {
		return nil
	}
	var jobID string
	if start := command.GetStartInteractive(); start != nil {
		jobID = start.JobId
	} else if stop := command.GetStopInteractive(); stop != nil {
		jobID = stop.JobId
	} else if resize := command.GetResizeInteractive(); resize != nil && resize.Target != nil {
		jobID = resize.Target.JobId
	} else {
		return ErrInvalid
	}
	if len(reason) > 1024 {
		reason = reason[:1024]
	}
	return controller.repository.NoteInteractiveFailure(ctx, jobID, nodeID, strings.TrimSpace(reason), controller.now().UTC())
}

func (controller *Controller) ReportInteractiveUsage(ctx context.Context, nodeID string, message *xirangv1.InteractiveUsage) (uint64, error) {
	record, err := UsageFromProto(nodeID, message)
	if err != nil {
		return 0, err
	}
	job, _, err := controller.repository.ApplyInteractiveUsage(ctx, record, controller.now().UTC())
	if err != nil {
		return 0, err
	}
	return job.Interactive.Sequence, nil
}

func (controller *Controller) enqueueStart(job domain.Job) error {
	spec, err := SpecForJob(job)
	if err != nil {
		return err
	}
	return controller.commands.Enqueue(job.NodeID, &xirangv1.ControlMessage{MessageId: fmt.Sprintf("interactive_start_%s_%d", job.AssignmentID, job.Interactive.Revision), SentAt: timestamppb.Now(), Payload: &xirangv1.ControlMessage_StartInteractive{StartInteractive: spec.Proto()}})
}

func (controller *Controller) enqueueStop(job domain.Job) error {
	stop := &xirangv1.StopInteractive{JobId: job.ID, AllocationId: job.AssignmentID, Revision: job.Interactive.Revision}
	if job.Interactive.Sequence == 0 {
		spec, err := SpecForJob(job)
		if err != nil {
			return err
		}
		stop.UnstartedReservation = spec.Proto()
	}
	return controller.commands.Enqueue(job.NodeID, &xirangv1.ControlMessage{MessageId: "interactive_stop_" + job.AssignmentID, SentAt: timestamppb.Now(), Payload: &xirangv1.ControlMessage_StopInteractive{StopInteractive: stop}})
}

func (controller *Controller) Reconcile(ctx context.Context) error {
	jobs, err := controller.repository.ListActiveJobs(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, job := range jobs {
		if job.Interactive == nil {
			continue
		}
		if !job.Interactive.ExpiresAt.After(controller.now()) && job.Status != domain.JobStatusCanceling {
			job, _, err = controller.repository.RequestJobCancellation(ctx, job.ID, "interactive allocation time limit reached", 0, controller.now())
			if err != nil {
				failures = append(failures, err)
				continue
			}
		}
		if !controller.commands.NodeActive(job.NodeID) {
			continue
		}
		if job.Status == domain.JobStatusCanceling {
			if err := controller.enqueueStop(job); err != nil {
				failures = append(failures, err)
				continue
			}
			if job.Interactive.Sequence == 0 {
				continue
			}
			node, err := controller.repository.GetNode(ctx, job.NodeID)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			if slices.Contains(node.Capabilities, domain.InteractiveSettlementCapability) {
				continue
			}
			// Older Agents require start replay to settle previously metered work.
		}
		if err := controller.enqueueStart(job); err != nil {
			failures = append(failures, err)
			continue
		}
		if job.Interactive.Resize != nil && job.Status != domain.JobStatusCanceling {
			if err := controller.enqueueResize(job); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

func (controller *Controller) Run(ctx context.Context, onError func(error)) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := controller.Reconcile(ctx); err != nil && onError != nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (controller *Controller) Resize(ctx context.Context, actor domain.Principal, id string, request ResizeRequest) (domain.Job, error) {
	job, err := controller.Owned(ctx, actor, id)
	if err != nil {
		return domain.Job{}, err
	}
	if request.Resources.Validate() != nil || request.Resources.MilliCPU <= 0 || request.Resources.MilliCPU > 1_000_000 || request.Resources.MemoryBytes < 16<<20 || request.Resources.EphemeralStorageBytes%1024 != 0 || request.ExclusiveCores > 4096 {
		return domain.Job{}, ErrInvalid
	}
	if !controller.commands.NodeActive(job.NodeID) {
		return domain.Job{}, ErrUnavailable
	}
	repository, ok := controller.repository.(interface {
		RequestInteractiveResize(context.Context, string, uint64, string, domain.ResourceVector, uint32, time.Time) (domain.Job, error)
	})
	if !ok {
		return domain.Job{}, ErrUnavailable
	}
	token, err := randomID(16)
	if err != nil {
		return domain.Job{}, err
	}
	job, err = repository.RequestInteractiveResize(ctx, job.ID, request.PreviousRevision, "resize_"+token, request.Resources, request.ExclusiveCores, controller.now())
	if err != nil {
		return domain.Job{}, err
	}
	if job.Interactive.Resize != nil {
		if err := controller.enqueueResize(job); err != nil {
			_ = controller.repository.NoteInteractiveFailure(ctx, job.ID, job.NodeID, "resource change waiting for control channel", controller.now())
		}
	}
	return job, nil
}
func (controller *Controller) enqueueResize(job domain.Job) error {
	pending := job.Interactive.Resize
	if pending == nil {
		return nil
	}
	spec, err := SpecForJob(job)
	if err != nil {
		return err
	}
	spec.Resources, spec.CPUs, spec.GPUs, spec.Revision = pending.Target.Resources, pending.Target.CPUs, pending.Target.GPUs, pending.Revision
	message := &xirangv1.ResizeInteractive{Id: pending.ID, PreviousRevision: job.Interactive.Revision, Target: spec.Proto()}
	return controller.commands.Enqueue(job.NodeID, &xirangv1.ControlMessage{MessageId: pending.ID, SentAt: timestamppb.Now(), Payload: &xirangv1.ControlMessage_ResizeInteractive{ResizeInteractive: message}})
}

func (controller *Controller) ReportWorkspaceUsage(ctx context.Context, nodeID string, message *xirangv1.WorkspaceUsage) (uint64, error) {
	if message == nil || message.Identity == nil || message.Identity.NodeId != nodeID {
		return 0, ErrInvalid
	}
	i := message.Identity
	binding := domain.InteractiveIdentity{Automatic: i.Automatic, OwnerID: i.OwnerId, NodeID: i.NodeId, Username: i.Username, UID: i.Uid, GID: i.Gid, Revision: i.Revision, Enabled: true}
	record, err := UsageFromProto(nodeID, message.Usage)
	if err != nil {
		return 0, err
	}
	repository, ok := controller.repository.(interface {
		ApplyWorkspaceUsage(context.Context, domain.InteractiveIdentity, domain.InteractiveUsageRecord, time.Time) (uint64, error)
	})
	if !ok {
		return 0, ErrUnavailable
	}
	return repository.ApplyWorkspaceUsage(ctx, binding, record, controller.now())
}
func (controller *Controller) Workspaces(ctx context.Context, actor domain.Principal) ([]domain.InteractiveWorkspace, error) {
	if actor.UserID == "" {
		return []domain.InteractiveWorkspace{}, nil
	}
	repository, ok := controller.repository.(interface {
		ListInteractiveWorkspaces(context.Context, string) ([]domain.InteractiveWorkspace, error)
	})
	if !ok {
		return nil, ErrUnavailable
	}
	return repository.ListInteractiveWorkspaces(ctx, actor.UserID)
}
