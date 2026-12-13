package bolt

import (
	"context"
	"encoding/json"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"go.etcd.io/bbolt"
)

// Snapshot jobs, user state and binding state together. A retired owner can
// never be reactivated and the admission transaction refuses any new jobs.
func (store *Store) ComputeAccountPlan(ctx context.Context, nodeID string) (domain.ComputeAccountPlan, error) {
	plan := domain.ComputeAccountPlan{NodeID: nodeID}
	if err := ctx.Err(); err != nil {
		return plan, err
	}
	err := store.database.View(func(tx *bbolt.Tx) error {
		spaceCount := int64(0)
		nativeCount := int64(0)
		computeOwnerVolume := false
		legacyUsed := map[string]uint64{}
		if err := tx.Bucket(sharedSpacesBucket).ForEach(func(_, raw []byte) error {
			var space domain.SharedSpace
			if err := json.Unmarshal(raw, &space); err != nil {
				return err
			}
			if space.Purpose == domain.SharedSpacePurposeBuild {
				if space.ID != domain.BuildSpaceID {
					return identity.ErrInvalid
				}
				build := domain.BuildVolume{SpaceID: space.ID, SourcePath: space.SourcePath, MountPath: space.MountPath, Source: space.SourceNodeID == nodeID}
				var parent domain.SharedSpace
				if err := json.Unmarshal(tx.Bucket(sharedSpacesBucket).Get([]byte(space.BuildParentID)), &parent); err != nil {
					return err
				}
				if parent.OwnerGeneration != "" && parent.SourceNodeID == space.SourceNodeID {
					build.LegacyOwnerID, build.LegacyGeneration = parent.ID, parent.OwnerGeneration
				}
				for _, r := range space.Results {
					if r.NodeID == nodeID && (r.Status == "mounted" || r.Status == "available") {
						build.Ready = true
					}
				}
				if build.Source || build.Ready {
					plan.BuildVolume = &build
				}
				return nil
			}
			spaceCount++
			plan.LegacyPaths = append(plan.LegacyPaths, space.MountPath)
			if space.SourceNodeID == nodeID && space.MountPath != space.SourcePath {
				plan.LegacyPaths = append(plan.LegacyPaths, space.SourcePath)
			}
			if space.OwnerGeneration == "" {
				for _, o := range space.FileOwners {
					if !o.Directory {
						sum := legacyUsed[o.ID] + o.SizeBytes
						if sum < legacyUsed[o.ID] {
							return identity.ErrInvalid
						}
						legacyUsed[o.ID] = sum
					}
				}
				return nil
			}
			nativeCount++
			vol := domain.OwnerVolume{Name: space.Name, SpaceID: space.ID, Generation: space.OwnerGeneration, Source: nodeID == space.SourceNodeID, LegacySourcePath: space.SourcePath}
			available := false
			for _, r := range space.Results {
				if r.NodeID == nodeID && r.OwnerGeneration == vol.Generation && (r.Status == "available" || r.Status == "mounted") {
					available = true
				}
			}
			computeOwnerVolume = computeOwnerVolume || available
			if available || vol.Source {
				vol.ProvisionOnly = !available
				plan.OwnerVolumes = append(plan.OwnerVolumes, vol)
			}
			return nil
		}); err != nil {
			return err
		}
		if plan.BuildVolume == nil && spaceCount == 1 && len(plan.OwnerVolumes) == 1 {
			plan.OwnerVolumes[0].Build = true
		}
		busy := map[string]bool{}
		if err := eachActiveJob(tx, func(job domain.Job) error {
			busy[job.OwnerID] = true
			return nil
		}); err != nil {
			return err
		}
		return tx.Bucket(usersBucket).ForEach(func(_, data []byte) error {
			var record storedUser
			if err := json.Unmarshal(data, &record); err != nil {
				return err
			}
			u := record.User
			var policy identity.EffectiveGroupPolicy
			if len(plan.OwnerVolumes) > 0 {
				for _, id := range u.GroupIDs {
					var group domain.UserGroup
					if err := json.Unmarshal(tx.Bucket(userGroupsBucket).Get([]byte(id)), &group); err != nil {
						return err
					}
					policy.IncludeGroup(group)
				}
			}
			budget := policy.StorageQuotaBytes
			if budget > 0 {
				if legacyUsed[u.ID] >= uint64(budget) {
					budget = -1
				} else {
					budget = min(budget/spaceCount, (budget-int64(legacyUsed[u.ID]))/nativeCount)
					if budget < 1024 {
						budget = -1
					}
				}
			}
			if policy.Disabled {
				budget = -1
			}
			raw := tx.Bucket(interactiveIdentitiesBucket).Get(interactiveIdentityKey(u.ID, nodeID))
			desired := u.ComputeIdentity(nodeID)
			needsBinding := raw == nil
			if raw != nil {
				var binding domain.InteractiveIdentity
				if err := json.Unmarshal(raw, &binding); err != nil {
					return err
				}
				switch {
				case binding.Automatic:
					desired.Revision = binding.Revision
				case binding.Enabled && computeOwnerVolume && !busy[u.ID]:
					// Personal storage is charged to the cluster UID on every node.
					// The acknowledgement transaction also checks active allocations.
					if binding.Revision == ^uint64(0) {
						return identity.ErrConflict
					}
					desired.Revision = binding.Revision + 1
					needsBinding = true
				}
			}
			plan.Accounts = append(plan.Accounts, domain.ComputeAccount{BuildAdmin: u.Role == "admin" && u.Status == domain.UserStatusActive, Identity: desired, Status: u.Status,
				PurgeRetiredData: u.PurgeRetiredData && u.Status == domain.UserStatusRetired && !busy[u.ID], StorageLimitBytes: budget, NeedsBinding: u.Status == domain.UserStatusActive && needsBinding, CanRemove: u.Status == domain.UserStatusRetired && !busy[u.ID]})
			return nil
		})
	})
	return plan, err
}
