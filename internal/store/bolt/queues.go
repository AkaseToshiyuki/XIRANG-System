package bolt

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/scheduler"
	"go.etcd.io/bbolt"
)

func (store *Store) PutQueuePolicy(ctx context.Context, policy domain.QueuePolicy) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(queuePoliciesBucket).Put([]byte(policy.Name), encoded)
	})
}

func (store *Store) ListQueuePolicies(ctx context.Context) ([]domain.QueuePolicy, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	policies := make([]domain.QueuePolicy, 0)
	err := store.database.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(queuePoliciesBucket).ForEach(func(_, encoded []byte) error {
			var policy domain.QueuePolicy
			if err := json.Unmarshal(encoded, &policy); err != nil {
				return err
			}
			policies = append(policies, policy)
			return nil
		})
	})
	sort.Slice(policies, func(i, j int) bool { return policies[i].Name < policies[j].Name })
	return policies, err
}

func queuePolicy(tx *bbolt.Tx, name string) (domain.QueuePolicy, error) {
	var policy domain.QueuePolicy
	raw := tx.Bucket(queuePoliciesBucket).Get([]byte(name))
	if raw == nil {
		return policy, nil
	}
	err := json.Unmarshal(raw, &policy)
	return policy, err
}

func authorizePreemptor(tx *bbolt.Tx, job domain.Job, policy domain.QueuePolicy, now time.Time) error {
	auth := job.QueueAuthority
	if auth == nil || (!auth.ExpiresAt.IsZero() && !now.Before(auth.ExpiresAt)) {
		return scheduler.ErrQueueForbidden
	}
	var token domain.APIToken
	if auth.TokenID != "" {
		raw := tx.Bucket(apiTokensBucket).Get([]byte(auth.TokenID))
		if raw == nil || json.Unmarshal(raw, &token) != nil || token.UserID != auth.AccountID || token.RevokedAt != nil || !now.Before(token.ExpiresAt) || checkTokenSource(tx, &token) != nil {
			return scheduler.ErrQueueForbidden
		}
	}
	if auth.AccountID == "" {
		if auth.Admin && (auth.AuthMethod == "bootstrap" || auth.TokenID != "" || (auth.AuthMethod == "oidc" && !auth.ExpiresAt.IsZero())) {
			return nil
		}
		return scheduler.ErrQueueForbidden
	}
	if auth.AccountID != job.OwnerID {
		return scheduler.ErrQueueForbidden
	}
	owner, err := storedAccount(tx, auth.AccountID)
	if errors.Is(err, identity.ErrNotFound) {
		return scheduler.ErrQueueForbidden
	}
	if err != nil {
		return err
	}
	if owner.User.Status != domain.UserStatusActive || (auth.TokenID != "" && token.CredentialGeneration != owner.User.CredentialGeneration) {
		return scheduler.ErrQueueForbidden
	}
	if auth.Admin && owner.User.Role == "admin" {
		return nil
	}
	if job.Priority > policy.MaxGroupPriority {
		return scheduler.ErrQueueForbidden
	}
	granted := false
	for _, id := range owner.User.GroupIDs {
		var group domain.UserGroup
		raw := tx.Bucket(userGroupsBucket).Get([]byte(id))
		if raw == nil {
			return scheduler.ErrQueueForbidden
		}
		if err := json.Unmarshal(raw, &group); err != nil {
			return err
		}
		if group.Disabled {
			return scheduler.ErrQueueForbidden
		}
		if slices.Contains(job.PolicyGroupIDs, id) && slices.Contains(policy.PreemptionGroupIDs, id) {
			granted = true
		}
	}
	if !granted {
		return scheduler.ErrQueueForbidden
	}
	return nil
}
