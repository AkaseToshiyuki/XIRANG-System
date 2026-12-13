package interactive

import (
	"context"
	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"time"
)

type QuotaRequest struct {
	NodeID         string                `json:"nodeId"`
	JobID          string                `json:"jobId,omitempty"`
	Resources      domain.ResourceVector `json:"resources"`
	ExclusiveCores uint32                `json:"exclusiveCores,omitempty"`
	TimeoutSeconds int64                 `json:"timeoutSeconds,omitempty"`
}

func (controller *Controller) CheckQuota(ctx context.Context, actor domain.Principal, request QuotaRequest) error {
	if actor.UserID == "" {
		return identity.ErrForbidden
	}
	if !domain.ValidInteractiveID(request.NodeID) || request.Resources.Validate() != nil || request.Resources.MilliCPU <= 0 || request.Resources.MemoryBytes <= 0 || request.TimeoutSeconds < 0 || request.TimeoutSeconds > domain.MaxSupportedJobTimeoutSeconds || request.ExclusiveCores > 4096 {
		return ErrInvalid
	}
	repo, ok := controller.repository.(interface {
		CheckInteractiveQuota(context.Context, string, QuotaRequest, time.Time) error
	})
	if !ok {
		return ErrUnavailable
	}
	return repo.CheckInteractiveQuota(ctx, actor.UserID, request, controller.now())
}
