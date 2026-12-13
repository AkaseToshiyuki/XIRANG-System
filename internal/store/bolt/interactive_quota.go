package bolt

import (
	"context"
	"encoding/json"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/interactive"

	"go.etcd.io/bbolt"
)

// Form validation runs in a read transaction. The create and resize writers
// repeat admission with the latest reservations before committing anything.
func (store *Store) CheckInteractiveQuota(ctx context.Context, owner string, request interactive.QuotaRequest, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.View(func(tx *bbolt.Tx) error {
		var binding domain.InteractiveIdentity
		raw := tx.Bucket(interactiveIdentitiesBucket).Get(interactiveIdentityKey(owner, request.NodeID))
		if raw == nil {
			return identity.ErrForbidden
		}
		if err := json.Unmarshal(raw, &binding); err != nil {
			return err
		}
		if !binding.Enabled {
			return identity.ErrForbidden
		}
		job := domain.Job{Kind: domain.JobKindInteractive, OwnerID: owner, NodeID: request.NodeID, Interactive: &domain.InteractiveAllocation{Identity: binding}, Task: domain.TaskSpec{Timeout: time.Duration(request.TimeoutSeconds) * time.Second}}
		if request.JobID != "" {
			existing, err := jobFromBucket(tx, request.JobID)
			if err != nil {
				return err
			}
			if existing.OwnerID != owner || existing.NodeID != request.NodeID || !existing.IsInteractive() || existing.Status.Terminal() {
				return identity.ErrForbidden
			}
			job = existing
		}
		node, err := nodeFromBucket(tx, job.NodeID)
		if err != nil {
			return err
		}
		target := domain.InteractiveResourceSet{Resources: request.Resources}
		selectDevices := request.ExclusiveCores > 0 || len(request.Resources.Devices) > 0
		if selectDevices {
			target, err = selectInteractiveResources(tx, job, node, request.Resources, request.ExclusiveCores, now)
			if err != nil {
				return err
			}
		}
		if request.JobID != "" {
			job.Task.Resources = domain.HeldInteractiveResources(job.Interactive.AppliedResources(job.Task.Resources), target)
		} else {
			job.Task.Resources = target.Resources
		}
		if err := enforceOwnerAdmission(tx, job); err != nil {
			return err
		}
		// Resource selection already verified the peer leases.
		if selectDevices {
			return nil
		}
		limit := target.Resources.EphemeralStorageBytes
		if limit == 0 {
			w, found, err := workspaceFromBucket(tx, domain.InteractiveWorkspaceID(binding))
			if err != nil {
				return err
			}
			if found {
				limit = w.LimitBytes
			}
		}
		return checkInteractivePeers(tx, node, job, limit)
	})
}
