package bolt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"go.etcd.io/bbolt"
)

// checkTokenSource follows the one-use token that authorized a console session.
// Legacy sessions have the same timestamp as their token-login audit record.
func checkTokenSource(tx *bbolt.Tx, token *domain.APIToken) error {
	if !token.Interactive || token.AuthMethod != "api_token" {
		return nil
	}
	if token.SourceTokenID == "" {
		key := token.CreatedAt.UTC().Format(auditTimeLayout) + "_token_login_" + token.ID
		var event domain.AuditEvent
		if err := json.Unmarshal(tx.Bucket(auditBucket).Get([]byte(key)), &event); err != nil || event.TargetID != token.ID || event.Action != "access.token.logged_in" {
			return identity.ErrUnauthorized
		}
		token.SourceTokenID = event.Details["sourceTokenId"]
	}
	var source domain.APIToken
	data := tx.Bucket(apiTokensBucket).Get([]byte(token.SourceTokenID))
	if len(data) == 0 || json.Unmarshal(data, &source) != nil || source.Interactive || source.RevokedAt != nil || source.LastUsedAt == nil || source.UserID != token.UserID || source.Subject != token.Subject || token.ExpiresAt.After(source.ExpiresAt) {
		return identity.ErrUnauthorized
	}
	return nil
}

func (store *Store) GetAPIToken(ctx context.Context, id string) (domain.APIToken, error) {
	var token domain.APIToken
	if err := ctx.Err(); err != nil {
		return token, err
	}
	err := store.database.View(func(tx *bbolt.Tx) error {
		data := tx.Bucket(apiTokensBucket).Get([]byte(id))
		if data == nil {
			return identity.ErrNotFound
		}
		if err := json.Unmarshal(data, &token); err != nil {
			return err
		}
		return checkTokenSource(tx, &token)
	})
	return token, err
}

func (store *Store) CreateAPIToken(ctx context.Context, token domain.APIToken, digest [sha256.Size]byte, audit domain.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded, err := json.Marshal(token)
	if err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		if err := checkTokenSource(tx, &token); err != nil {
			return err
		}
		if token.UserID != "" {
			owner, err := storedAccount(tx, token.UserID)
			if err != nil {
				return err
			}
			if owner.User.Status != domain.UserStatusActive || owner.User.CredentialGeneration != token.CredentialGeneration {
				return identity.ErrUnauthorized
			}
		}
		if tx.Bucket(apiTokensBucket).Get([]byte(token.ID)) != nil {
			return identity.ErrConflict
		}
		digestKey := []byte(hex.EncodeToString(digest[:]))
		if tx.Bucket(apiTokenDigestsBucket).Get(digestKey) != nil {
			return identity.ErrConflict
		}
		if err := tx.Bucket(apiTokensBucket).Put([]byte(token.ID), encoded); err != nil {
			return err
		}
		if err := tx.Bucket(apiTokenDigestsBucket).Put(digestKey, []byte(token.ID)); err != nil {
			return err
		}
		return putAudit(tx, audit)
	})
}

func (store *Store) GetAPITokenByDigest(ctx context.Context, digest [sha256.Size]byte) (domain.APIToken, error) {
	if err := ctx.Err(); err != nil {
		return domain.APIToken{}, err
	}
	var token domain.APIToken
	err := store.database.View(func(tx *bbolt.Tx) error {
		id := tx.Bucket(apiTokenDigestsBucket).Get([]byte(hex.EncodeToString(digest[:])))
		if id == nil {
			return identity.ErrNotFound
		}
		encoded := tx.Bucket(apiTokensBucket).Get(id)
		if encoded == nil {
			return identity.ErrNotFound
		}
		return json.Unmarshal(encoded, &token)
	})
	return token, err
}

func (store *Store) ListAPITokens(ctx context.Context) ([]domain.APIToken, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tokens := make([]domain.APIToken, 0)
	err := store.database.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(apiTokensBucket).ForEach(func(_, encoded []byte) error {
			var token domain.APIToken
			if err := json.Unmarshal(encoded, &token); err != nil {
				return err
			}
			tokens = append(tokens, token)
			return nil
		})
	})
	sort.Slice(tokens, func(i, j int) bool { return tokens[i].CreatedAt.After(tokens[j].CreatedAt) })
	return tokens, err
}

func (store *Store) UpdateAPIToken(ctx context.Context, id string, update func(*domain.APIToken) error, audit *domain.AuditEvent) (domain.APIToken, error) {
	if err := ctx.Err(); err != nil {
		return domain.APIToken{}, err
	}
	var updated domain.APIToken
	err := store.database.Update(func(tx *bbolt.Tx) error {
		encoded := tx.Bucket(apiTokensBucket).Get([]byte(id))
		if encoded == nil {
			return identity.ErrNotFound
		}
		var token domain.APIToken
		if err := json.Unmarshal(encoded, &token); err != nil {
			return err
		}
		if err := update(&token); err != nil {
			return err
		}
		if token.RevokedAt == nil {
			if err := checkTokenSource(tx, &token); err != nil {
				return err
			}
		}
		encoded, err := json.Marshal(token)
		if err != nil {
			return err
		}
		if err := tx.Bucket(apiTokensBucket).Put([]byte(id), encoded); err != nil {
			return err
		}
		if audit != nil {
			if err := putAudit(tx, *audit); err != nil {
				return err
			}
		}
		updated = token
		return nil
	})
	return updated, err
}
